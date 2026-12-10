package offline

import (
	"container/list"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
)

// The segmented layout.
//
// Every file of a torrent has its usual place on disk (File.Disk). The parts of a file that
// arrive far behind the current end of that file are kept in segment files of SegmentSize bytes
// instead: <root>/#segments/<file index>/<segment number>. Filesystems without sparse files
// (FAT32 and exFAT, i.e. most memory cards) fill everything between the end of a file and a
// write behind it with zeros, synchronously. A playback that started in the middle of a new
// episode made the card write gigabytes of zeros while every peer connection waited.
//
// The rules:
//
//   - a segment that has a segment file is stored there, completely; everything else is stored
//     in the file itself. The existence of the segment file is the whole state, there is no
//     journal to keep consistent with it;
//   - a write goes to the file itself when the file already holds data of its segment, or, in
//     ModeFiles, when the segment starts at most SegmentSize after the end of the file (so a
//     write never extends a file by more than two segments); otherwise a segment file is made;
//   - a verified segment is moved into the file once the file reaches its start (MergeNext): it
//     is copied, the file is fsynced, and only then the segment file is removed. A crash leaves
//     either the segment file, which is still authoritative, or the fsynced copy. A note names the
//     segment being moved, so the pieces of an interrupted move can be verified by hashing in
//     case the filesystem did not keep what fsync promised.
//
// Downloads made before segments existed are plain files without a #segments directory, which
// is exactly the "everything is in the file itself" state: they need no conversion.

// SegmentSize is the size of a segment. It bounds the zeros a filesystem without sparse files
// writes for one out-of-order write. A variable only for the tests.
var SegmentSize int64 = 16 << 20

const (
	segmentsDirName = "#segments" // '#' never starts a sanitized component without a suffix
	mergeNoteName   = "merging"
	maxOpenFiles    = 64
)

var errClosed = errors.New("offline storage closed")

// Mode selects what happens to the data that does not arrive in file order.
type Mode int

const (
	// ModeFiles writes close to the end of a file directly into it and moves the segments into
	// the files once they are verified: a finished download consists of ordinary files.
	ModeFiles Mode = iota
	// ModeSegments keeps every segment that is not in a file yet as a segment file: each byte is
	// written once, which spares memory cards, and the data is readable through the server only.
	ModeSegments
)

// ModeFunc returns the current mode; the server binds it to its settings.
var ModeFunc = func() Mode { return ModeFiles }

func segmentsRoot(root string) string { return filepath.Join(root, segmentsDirName) }

func segmentDir(root string, file int) string {
	return filepath.Join(root, segmentsDirName, strconv.Itoa(file))
}

func segmentPath(root string, file, seg int) string {
	return filepath.Join(segmentDir(root, file), strconv.Itoa(seg))
}

func numSegments(length int64) int {
	if length <= 0 {
		return 0
	}
	return int((length + SegmentSize - 1) / SegmentSize)
}

// diskFile is one torrent file with the location of its segments.
type diskFile struct {
	File
	index int
	segs  map[int]bool // segments stored as segment files
	// end is the end of the data in the file itself: its size when the layout was opened,
	// raised by every write placed in the file (before the write runs, so concurrent writers
	// see it). It only decides where new writes go.
	end int64
}

func (f *diskFile) segBounds(seg int) (start, end int64) {
	start = int64(seg) * SegmentSize
	return start, min(start+SegmentSize, f.Length)
}

// handleKey names an open file: a torrent file (seg < 0) or one of its segment files.
type handleKey struct{ file, seg int }

// fileHandle is one open file. refs counts the users of the handle right now: a pinned handle
// (refs > 0) is never closed by the eviction and is used for its I/O without holding any lock;
// os.File.ReadAt and WriteAt take an explicit offset and are safe for concurrent use.
type fileHandle struct {
	f      *os.File
	rw     bool
	refs   int
	elem   *list.Element // position in the LRU list, nil for a handle that is not cached
	path   string
	unlink bool // a moved segment: remove the file when the last user releases it
}

// Layout is the on-disk layout of one torrent. All users of the same directory (the download,
// streams of a ready torrent, the merge) share one Layout through OpenLayout, so a segment is
// never removed under a reader and two writers never disagree about where a segment lives.
type Layout struct {
	root  string
	files []*diskFile

	// mu guards the segment maps, the ends, the handle cache, closed, refs and merging. The
	// handles are acquired and released under it, the I/O runs without it.
	mu      sync.Mutex
	handles map[handleKey]*fileHandle
	lru     *list.List // front = most recently used, values are handleKeys
	closed  bool
	refs    int
	merging bool

	// dmu guards the paths written to since the last sync and the directories that got new
	// entries: both are fsynced before a piece state that vouches for their data is saved.
	dmu       sync.Mutex
	dirty     map[string]struct{}
	dirtyDirs map[string]struct{}
}

var (
	registryMu sync.Mutex
	registry   = make(map[string]*Layout)
)

// OpenLayout returns the shared layout of a torrent; Release must be called when done.
func OpenLayout(base string, hash metainfo.Hash, info *metainfo.Info) *Layout {
	root := TorrentRoot(base, hash)
	registryMu.Lock()
	defer registryMu.Unlock()
	if l := registry[root]; l != nil {
		l.mu.Lock()
		if !l.closed {
			l.refs++
			l.mu.Unlock()
			return l
		}
		l.mu.Unlock()
	}
	l := newLayout(root, Files(base, hash, info))
	l.refs = 1
	registry[root] = l
	return l
}

// newLayout scans the disk: the sizes of the files and the segment files that exist.
func newLayout(root string, files []File) *Layout {
	l := &Layout{
		root:      root,
		handles:   make(map[handleKey]*fileHandle),
		lru:       list.New(),
		dirty:     make(map[string]struct{}),
		dirtyDirs: make(map[string]struct{}),
	}
	for i, f := range files {
		df := &diskFile{File: f, index: i, segs: make(map[int]bool)}
		if st, err := os.Stat(f.Disk); err == nil && st.Mode().IsRegular() {
			df.end = st.Size()
		}
		if entries, err := os.ReadDir(segmentDir(root, i)); err == nil {
			n := numSegments(f.Length)
			for _, e := range entries {
				seg, err := strconv.Atoi(e.Name())
				if err != nil || seg < 0 || seg >= n || !e.Type().IsRegular() {
					continue
				}
				df.segs[seg] = true
			}
		}
		l.files = append(l.files, df)
	}
	return l
}

// Release drops one reference; the last one closes the cached files.
func (l *Layout) Release() {
	registryMu.Lock()
	defer registryMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refs--
	if l.refs > 0 {
		return
	}
	l.closeLocked()
	if registry[l.root] == l {
		delete(registry, l.root)
	}
}

// closeLayoutRoot closes the layout of a directory that is about to be removed, whoever still
// uses it: their reads and writes fail from now on, the merge stops.
func closeLayoutRoot(root string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if l := registry[root]; l != nil {
		l.mu.Lock()
		l.closeLocked()
		l.mu.Unlock()
		delete(registry, root)
	}
}

func (l *Layout) closeLocked() {
	if l.closed {
		return
	}
	l.closed = true
	for k, h := range l.handles {
		_ = h.f.Close()
		h.elem = nil
		delete(l.handles, k)
	}
	l.lru.Init()
}

func (l *Layout) pathOf(k handleKey) string {
	if k.seg < 0 {
		return l.files[k.file].Disk
	}
	return segmentPath(l.root, k.file, k.seg)
}

func (l *Layout) openFile(k handleKey, write bool) (*os.File, error) {
	path := l.pathOf(k)
	if write {
		dir := filepath.Dir(path)
		if _, err := os.Stat(dir); err != nil {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			l.markDirtyDir(dir)
			l.markDirtyDir(filepath.Dir(dir))
		}
		if k.seg >= 0 {
			// a new segment file is state: its directory entry must reach the disk before a
			// piece state that relies on it
			if _, err := os.Stat(path); err != nil {
				l.markDirtyDir(dir)
			}
		}
		return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	}
	return os.Open(path)
}

// acquireLocked returns the handle of k with its refs incremented. When a write is requested
// and only a read-only handle is cached, it is upgraded (possible only while nobody uses it) or a
// separate descriptor is opened for this one write - both are positioned I/O, so that is safe.
func (l *Layout) acquireLocked(k handleKey, write bool) (*fileHandle, error) {
	if l.closed {
		return nil, errClosed
	}
	if h := l.handles[k]; h != nil {
		if h.rw || !write {
			h.refs++
			l.lru.MoveToFront(h.elem)
			return h, nil
		}
		if h.refs == 0 {
			// upgrade the cached read-only handle to a writable one
			_ = h.f.Close()
			l.lru.Remove(h.elem)
			delete(l.handles, k)
		} else {
			// the read-only handle is pinned by concurrent readers: open a separate
			// descriptor for this write and do not cache it
			f, err := l.openFile(k, true)
			if err != nil {
				return nil, err
			}
			return &fileHandle{f: f, rw: true, refs: 1, path: l.pathOf(k)}, nil
		}
	}
	if len(l.handles) >= maxOpenFiles {
		l.evictLocked()
	}
	f, err := l.openFile(k, write)
	if err != nil {
		return nil, err
	}
	h := &fileHandle{f: f, rw: write, refs: 1, path: l.pathOf(k)}
	h.elem = l.lru.PushFront(k)
	l.handles[k] = h
	return h, nil
}

func (l *Layout) acquire(k handleKey, write bool) (*fileHandle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquireLocked(k, write)
}

func (l *Layout) release(h *fileHandle) {
	l.mu.Lock()
	l.releaseLocked(h)
	l.mu.Unlock()
}

func (l *Layout) releaseLocked(h *fileHandle) {
	h.refs--
	if h.elem == nil {
		// A handle nobody else can see: a separate write descriptor, a moved segment, or
		// anything left after Close. The last release closes it.
		if h.refs <= 0 {
			_ = h.f.Close()
			if h.unlink {
				_ = os.Remove(h.path)
			}
		}
		return
	}
	l.lru.MoveToFront(h.elem)
}

// evictLocked closes the least recently used unpinned handles until there is room for one more.
// The open file limit is soft: pinned handles are never closed under their user.
func (l *Layout) evictLocked() {
	for len(l.handles) >= maxOpenFiles {
		var victim *list.Element
		for v := l.lru.Back(); v != nil; v = v.Prev() {
			if h := l.handles[v.Value.(handleKey)]; h != nil && h.refs == 0 {
				victim = v
				break
			}
		}
		if victim == nil {
			return // everything is pinned: exceed the limit until they are released
		}
		k := victim.Value.(handleKey)
		_ = l.handles[k].f.Close()
		l.lru.Remove(victim)
		delete(l.handles, k)
	}
}

// placeLocked decides where the bytes of segment seg of f are read from or written to.
// writeEnd is the end of the write inside the file.
func (l *Layout) placeLocked(f *diskFile, seg int, write bool, writeEnd int64) handleKey {
	if f.segs[seg] {
		return handleKey{f.index, seg}
	}
	if !write {
		return handleKey{f.index, -1}
	}
	start := int64(seg) * SegmentSize
	direct := f.end > start // the file already holds data of this segment
	if !direct && ModeFunc() == ModeFiles {
		direct = start <= f.end+SegmentSize
	}
	if direct {
		if writeEnd > f.end {
			f.end = writeEnd
		}
		return handleKey{f.index, -1}
	}
	f.segs[seg] = true
	return handleKey{f.index, seg}
}

// ioSegment reads or writes b at offset inFile of f; b must not cross a segment boundary.
func (l *Layout) ioSegment(f *diskFile, seg int, b []byte, inFile int64, write bool) (int, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, errClosed
	}
	k := l.placeLocked(f, seg, write, inFile+int64(len(b)))
	h, err := l.acquireLocked(k, write)
	l.mu.Unlock()
	if err != nil {
		return 0, err
	}
	off := inFile
	if k.seg >= 0 {
		off -= int64(k.seg) * SegmentSize
	}
	var n int
	if write {
		n, err = h.f.WriteAt(b, off)
		if n > 0 {
			l.markDirty(h.path)
		}
	} else {
		n, err = h.f.ReadAt(b, off)
	}
	l.release(h)
	return n, err
}

// fileIndex returns the file that contains the byte at pos, or -1.
func (l *Layout) fileIndex(pos int64) int {
	i := sort.Search(len(l.files), func(i int) bool {
		return l.files[i].Offset+l.files[i].Length > pos
	})
	if i >= len(l.files) {
		return -1
	}
	return i
}

// span calls fn for the parts of the torrent range [global, global+len(b)) that lie in one
// segment of one file. fn returns the bytes it processed and an error.
func (l *Layout) span(b []byte, global int64, outside error, fn func(f *diskFile, seg int, part []byte, inFile int64) (int, error)) (n int, err error) {
	for n < len(b) {
		pos := global + int64(n)
		i := l.fileIndex(pos)
		if i < 0 {
			return n, outside
		}
		f := l.files[i]
		inFile := pos - f.Offset
		seg := int(inFile / SegmentSize)
		_, segEnd := f.segBounds(seg)
		want := min(int64(len(b)-n), segEnd-inFile)
		m, e := fn(f, seg, b[n:n+int(want)], inFile)
		n += m
		if e != nil {
			return n, e
		}
		if int64(m) < want {
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, nil
}

// readAt reads torrent data at the global offset. Data that is not on disk yet reads as EOF.
func (l *Layout) readAt(b []byte, global int64) (int, error) {
	return l.span(b, global, io.EOF, func(f *diskFile, seg int, part []byte, inFile int64) (int, error) {
		m, err := l.ioSegment(f, seg, part, inFile, false)
		if err != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, errClosed)) {
			// a missing file simply means "no data yet"; anything else (too many open
			// files, permissions...) is a real error and must not be mistaken for it
			return m, io.EOF
		}
		if err != nil && int(m) == len(part) {
			err = nil
		}
		return m, err
	})
}

func (l *Layout) writeAt(b []byte, global int64) (int, error) {
	return l.span(b, global, io.ErrShortWrite, func(f *diskFile, seg int, part []byte, inFile int64) (int, error) {
		return l.ioSegment(f, seg, part, inFile, true)
	})
}

func (l *Layout) markDirty(path string) {
	l.dmu.Lock()
	l.dirty[path] = struct{}{}
	l.dmu.Unlock()
}

func (l *Layout) markDirtyDir(dir string) {
	l.dmu.Lock()
	l.dirtyDirs[dir] = struct{}{}
	l.dmu.Unlock()
}

// syncFile fsyncs one file through its own descriptor: fsync works per file, not per
// descriptor. A file that does not exist (any more: a moved segment) has nothing to flush.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir makes new directory entries durable. Not every system can fsync a directory
// (Windows cannot open one for it): that is not an error, those systems order it themselves.
func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// syncDirty fsyncs the files written to and the directories that got entries since the last
// call. Files that could not be synced stay dirty for the next attempt.
func (l *Layout) syncDirty() error {
	l.dmu.Lock()
	paths := make([]string, 0, len(l.dirty))
	for p := range l.dirty {
		paths = append(paths, p)
	}
	dirs := make([]string, 0, len(l.dirtyDirs))
	for d := range l.dirtyDirs {
		dirs = append(dirs, d)
	}
	l.dirty = make(map[string]struct{})
	l.dirtyDirs = make(map[string]struct{})
	l.dmu.Unlock()

	var firstErr error
	for _, p := range paths {
		if err := syncFile(p); err != nil {
			l.markDirty(p)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	// parents last: a segment directory may have been created for a file synced above
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		syncDir(d)
	}
	return firstErr
}

// intact reports whether every byte of every file has a place on disk: a segment file of the
// full segment size, or the file itself long enough. A file longer than the torrent file is
// broken as well (this layout never writes past the end).
func (l *Layout) intact() bool {
	for _, f := range l.files {
		if f.Length == 0 {
			continue
		}
		var size int64 = -1
		if st, err := os.Stat(f.Disk); err == nil {
			if !st.Mode().IsRegular() || st.Size() > f.Length {
				return false
			}
			size = st.Size()
		}
		l.mu.Lock()
		segs := make(map[int]bool, len(f.segs))
		for s := range f.segs {
			segs[s] = true
		}
		l.mu.Unlock()
		for seg := 0; seg < numSegments(f.Length); seg++ {
			start, end := f.segBounds(seg)
			if segs[seg] {
				st, err := os.Stat(segmentPath(l.root, f.index, seg))
				if err != nil || !st.Mode().IsRegular() || st.Size() != end-start {
					return false
				}
			} else if size < end {
				return false
			}
		}
	}
	return true
}

// anyData reports whether anything of the torrent exists on disk.
func (l *Layout) anyData() bool {
	for _, f := range l.files {
		if _, err := os.Stat(f.Disk); err == nil {
			return true
		}
	}
	_, err := os.Stat(segmentsRoot(l.root))
	return err == nil
}

// allocated counts payload bytes already backed by filesystem blocks, files and segments.
func (l *Layout) allocated() int64 {
	var total int64
	seen := make(map[string]bool)
	for _, f := range l.files {
		if f.Length <= 0 || seen[f.Disk] {
			continue
		}
		seen[f.Disk] = true
		n := allocatedFileBytes(f.Disk, f.Length)
		l.mu.Lock()
		segs := make([]int, 0, len(f.segs))
		for s := range f.segs {
			segs = append(segs, s)
		}
		l.mu.Unlock()
		for _, s := range segs {
			start, end := f.segBounds(s)
			n += allocatedFileBytes(segmentPath(l.root, f.index, s), end-start)
		}
		total += min(n, f.Length)
	}
	return total
}

// SegmentedBytes is the size of the data still stored in segment files.
func (l *Layout) SegmentedBytes() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var n int64
	for _, f := range l.files {
		for s := range f.segs {
			start, end := f.segBounds(s)
			n += end - start
		}
	}
	return n
}

// ---- merge ------------------------------------------------------------------

// ErrMergeStopped is returned by MergeNext when stop asked it to give up; nothing is lost, the
// segment stays where it was.
var ErrMergeStopped = errors.New("merge stopped")

type mergeCandidate struct {
	f          *diskFile
	seg        int
	start, end int64
}

// MergeNext moves one verified segment into its file. complete(off, length) reports whether
// the torrent bytes [off, off+length) are verified; stop is checked between the copied blocks.
// It returns false when nothing can be moved right now.
func (l *Layout) MergeNext(complete func(off, length int64) bool, stop func() bool) (bool, error) {
	l.mu.Lock()
	if l.closed || l.merging {
		l.mu.Unlock()
		return false, nil
	}
	var cands []mergeCandidate
	for _, f := range l.files {
		segs := make([]int, 0, len(f.segs))
		for s := range f.segs {
			segs = append(segs, s)
		}
		sort.Ints(segs)
		for _, s := range segs {
			start, end := f.segBounds(s)
			if start > f.end {
				break // the file has not reached this segment: copying would fill a gap with zeros
			}
			cands = append(cands, mergeCandidate{f, s, start, end})
		}
	}
	l.merging = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.merging = false
		l.mu.Unlock()
	}()

	// the completion is asked without l.mu: it takes the locks of the piece state
	for _, c := range cands {
		if !complete(c.f.Offset+c.start, c.end-c.start) {
			continue
		}
		return true, l.merge(c, stop)
	}
	return false, nil
}

func (l *Layout) merge(c mergeCandidate, stop func() bool) error {
	l.mu.Lock()
	if !c.f.segs[c.seg] {
		l.mu.Unlock()
		return nil // moved or removed meanwhile
	}
	src, err := l.acquireLocked(handleKey{c.f.index, c.seg}, false)
	if err != nil {
		l.mu.Unlock()
		return err
	}
	dst, err := l.acquireLocked(handleKey{c.f.index, -1}, true)
	if err != nil {
		l.releaseLocked(src)
		l.mu.Unlock()
		return err
	}
	l.mu.Unlock()
	releaseBoth := func() {
		l.mu.Lock()
		l.releaseLocked(dst)
		l.releaseLocked(src)
		l.mu.Unlock()
	}

	writeMergeNote(l.root, c.f.index, c.seg)
	length := c.end - c.start
	buf := make([]byte, min(int64(1<<20), length))
	for off := int64(0); off < length; {
		if stop != nil && stop() {
			releaseBoth()
			removeMergeNote(l.root)
			return ErrMergeStopped
		}
		n := min(int64(len(buf)), length-off)
		if m, err := src.f.ReadAt(buf[:n], off); int64(m) < n {
			releaseBoth()
			removeMergeNote(l.root)
			return fmt.Errorf("read segment %d of %s: %w", c.seg, c.f.Path, errOr(err, io.ErrUnexpectedEOF))
		}
		if _, err := dst.f.WriteAt(buf[:n], c.start+off); err != nil {
			releaseBoth()
			removeMergeNote(l.root)
			return err
		}
		off += n
	}
	if err := dst.f.Sync(); err != nil {
		releaseBoth()
		removeMergeNote(l.root)
		return err
	}

	// The copy is durable: from here on the file is authoritative for this segment.
	l.mu.Lock()
	delete(c.f.segs, c.seg)
	if c.end > c.f.end {
		c.f.end = c.end
	}
	l.releaseLocked(dst)
	l.releaseLocked(src)
	l.retireSegmentLocked(handleKey{c.f.index, c.seg})
	empty := len(c.f.segs) == 0
	l.mu.Unlock()
	syncDir(segmentDir(l.root, c.f.index))
	removeMergeNote(l.root)
	if empty {
		_ = os.Remove(segmentDir(l.root, c.f.index))
		if err := os.Remove(segmentsRoot(l.root)); err == nil {
			syncDir(l.root)
		}
	}
	return nil
}

// retireSegmentLocked removes the file of a moved segment; a reader that still has it open
// keeps reading the (identical) old copy and the file goes away with its last release.
func (l *Layout) retireSegmentLocked(k handleKey) {
	path := l.pathOf(k)
	if h := l.handles[k]; h != nil {
		l.lru.Remove(h.elem)
		delete(l.handles, k)
		h.elem = nil
		if h.refs > 0 {
			h.unlink = true
			return
		}
		_ = h.f.Close()
	}
	_ = os.Remove(path)
}

func errOr(err, def error) error {
	if err != nil {
		return err
	}
	return def
}

func mergeNotePath(root string) string { return filepath.Join(segmentsRoot(root), mergeNoteName) }

func writeMergeNote(root string, file, seg int) {
	_ = writeFileSync(mergeNotePath(root), []byte(fmt.Sprintf("%d %d\n", file, seg)))
}

func removeMergeNote(root string) { _ = os.Remove(mergeNotePath(root)) }

// interruptedMerge returns the segment whose move was interrupted and is not covered by its
// segment file any more. Such a segment was fsynced into its file before its segment file was
// removed, but a filesystem without a journal may not have kept that promise after a power loss.
func (l *Layout) interruptedMerge() (f *diskFile, seg int, ok bool) {
	buf, err := os.ReadFile(mergeNotePath(l.root))
	if err != nil {
		return nil, 0, false
	}
	fields := strings.Fields(string(buf))
	if len(fields) != 2 {
		return nil, 0, false
	}
	fi, err1 := strconv.Atoi(fields[0])
	seg, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil || fi < 0 || fi >= len(l.files) || seg < 0 || seg >= numSegments(l.files[fi].Length) {
		return nil, 0, false
	}
	l.mu.Lock()
	inSegment := l.files[fi].segs[seg]
	l.mu.Unlock()
	if inSegment {
		return nil, 0, false // the segment file is still there and still authoritative
	}
	return l.files[fi], seg, true
}

// InterruptedMergePieces returns the pieces of a segment whose move was interrupted by a crash
// (see interruptedMerge): they should be verified by hashing before they are trusted again.
func (l *Layout) InterruptedMergePieces(pieceLen int64) []int {
	f, seg, ok := l.interruptedMerge()
	if !ok || pieceLen <= 0 {
		return nil
	}
	start, end := f.segBounds(seg)
	first := int((f.Offset + start) / pieceLen)
	last := int((f.Offset + end - 1) / pieceLen)
	out := make([]int, 0, last-first+1)
	for p := first; p <= last; p++ {
		out = append(out, p)
	}
	return out
}

// ClearInterruptedMerge forgets the note of an interrupted move once its pieces are handled.
func (l *Layout) ClearInterruptedMerge() { removeMergeNote(l.root) }

// VerifyPieces hashes the given pieces from disk and returns the ones that do not match.
func (l *Layout) VerifyPieces(info *metainfo.Info, pieces []int) []int {
	var bad []int
	buf := make([]byte, info.PieceLength)
	for _, p := range pieces {
		if p < 0 || p >= info.NumPieces() {
			continue
		}
		pc := info.Piece(p)
		b := buf[:pc.Length()]
		if _, err := l.readAt(b, pc.Offset()); err != nil {
			bad = append(bad, p)
			continue
		}
		sum := sha1.Sum(b)
		if metainfo.Hash(sum) != pc.Hash() {
			bad = append(bad, p)
		}
	}
	return bad
}

// ---- reading a file of a finished torrent -------------------------------------

// FileReader reads one file of a torrent wherever its segments are, also while they are being
// moved. It implements io.ReadSeekCloser and io.ReaderAt.
type FileReader struct {
	l   *Layout
	f   *diskFile
	pos int64
}

// OpenFile opens the file with the given index (metainfo order) of an offline torrent.
func OpenFile(base string, hash metainfo.Hash, info *metainfo.Info, index int) (*FileReader, error) {
	l := OpenLayout(base, hash, info)
	if index < 0 || index >= len(l.files) {
		l.Release()
		return nil, fmt.Errorf("file index %d out of range", index)
	}
	f := l.files[index]
	if f.Length > 0 {
		l.mu.Lock()
		inSegments := len(f.segs) > 0
		l.mu.Unlock()
		if !inSegments {
			if _, err := os.Stat(f.Disk); err != nil {
				l.Release()
				return nil, err
			}
		}
	}
	return &FileReader{l: l, f: f}, nil
}

func (r *FileReader) Size() int64 { return r.f.Length }

func (r *FileReader) ReadAt(b []byte, off int64) (int, error) {
	if off >= r.f.Length {
		return 0, io.EOF
	}
	short := false
	if rem := r.f.Length - off; int64(len(b)) > rem {
		b, short = b[:rem], true
	}
	n, err := r.l.readAt(b, r.f.Offset+off)
	if err == nil && short {
		err = io.EOF
	}
	return n, err
}

func (r *FileReader) Read(b []byte) (int, error) {
	if r.pos >= r.f.Length {
		return 0, io.EOF
	}
	n, err := r.ReadAt(b, r.pos)
	r.pos += int64(n)
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}

func (r *FileReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.f.Length
	default:
		return 0, fmt.Errorf("invalid seek whence %d", whence)
	}
	if offset < 0 {
		return 0, fmt.Errorf("negative seek position %d", offset)
	}
	r.pos = offset
	return offset, nil
}

func (r *FileReader) Close() error {
	if r.l != nil {
		r.l.Release()
		r.l = nil
	}
	return nil
}

// ---- helpers for torrents that are not open -------------------------------------

// HasSegments tells cheaply whether a torrent keeps any data in segment files.
func HasSegments(base string, hash metainfo.Hash) bool {
	_, err := os.Stat(segmentsRoot(TorrentRoot(base, hash)))
	return err == nil
}
