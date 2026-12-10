package offline

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"server/log"
)

const (
	flushInterval = 2 * time.Second
	// flushIntervalPlaying is used while something is played: on FAT an fsync holds the lock of
	// the file while the card writes its metadata, and the writes of the stream wait for it.
	// A power loss then costs at most this much downloading, the state is still never ahead of
	// the data.
	flushIntervalPlaying = 20 * time.Second
	// flushIntervalMax bounds the interval that grows with slow flushes (see flushLoop).
	flushIntervalMax = 60 * time.Second
)

// Playing reports whether a stream is being served; the server binds it.
var Playing = func() bool { return false }

// Storage is a storage.ClientImpl that keeps torrent data as ordinary files and segments
// (see disklayout.go).
// It is passed to the torrent client per torrent through TorrentSpec.Storage.
type Storage struct {
	base string

	mu       sync.Mutex
	torrents map[metainfo.Hash]*torrentStore
	dirs     map[metainfo.Hash]string // per-torrent base directory
}

// NewStorage creates a storage; base is the default directory for torrents
// that have no directory of their own (see Use).
func NewStorage(base string) *Storage {
	return &Storage{
		base:     base,
		torrents: make(map[metainfo.Hash]*torrentStore),
		dirs:     make(map[metainfo.Hash]string),
	}
}

func (s *Storage) Base() string { return s.base }

// Use makes the torrent keep its data under dir (set before the torrent is added to the client).
func (s *Storage) Use(ih metainfo.Hash, dir string) {
	s.mu.Lock()
	s.dirs[ih] = dir
	s.mu.Unlock()
}

func (s *Storage) baseFor(ih metainfo.Hash) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.dirs[ih]; d != "" {
		return d
	}
	return s.base
}

func (s *Storage) OpenTorrent(info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	base := s.baseFor(ih)
	if err := os.MkdirAll(TorrentRoot(base, ih), 0o755); err != nil {
		return nil, err
	}
	ts := newTorrentStore(s, base, info, ih)
	s.mu.Lock()
	old := s.torrents[ih]
	s.torrents[ih] = ts
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return ts, nil
}

// CloseHash closes all file handles of one torrent (needed before its files
// can be deleted on Windows).
func (s *Storage) CloseHash(ih metainfo.Hash) {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts != nil {
		_ = ts.Close()
	}
}

// Flush saves the piece state of an open torrent after the downloaded data has
// been fsynced; it returns an error when either step failed.
func (s *Storage) Flush(ih metainfo.Hash) error {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return nil
	}
	if err := ts.drain(); err != nil {
		_ = ts.saveCompletion()
		return err
	}
	if err := ts.saveCompletion(); err != nil {
		return err
	}
	ts.cmu.Lock()
	pending := len(ts.unwritten)
	ts.cmu.Unlock()
	if pending > 0 {
		// pieces verified while draining (a download that goes on): not all of it is on the disk
		return fmt.Errorf("%d verified pieces are not on the disk yet", pending)
	}
	return nil
}

// Stats returns the number of verified pieces, the number of pieces and the size of the
// verified data of an open torrent.
func (s *Storage) Stats(ih metainfo.Hash) (complete, total int, verified int64, ok bool) {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return 0, 0, 0, false
	}
	return ts.completeCount(), len(ts.state), ts.verifiedBytes(), true
}

// VerifiedPiecesChanged yields a coalesced signal when a new piece is verified.
func (s *Storage) VerifiedPiecesChanged(ih metainfo.Hash) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts := s.torrents[ih]; ts != nil {
		return ts.verifiedChanged
	}
	return nil
}

// NextIncomplete returns the indexes of the first n pieces that are not verified yet.
func (s *Storage) NextIncomplete(ih metainfo.Hash, n int) []int {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil || n <= 0 {
		return nil
	}
	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	out := make([]int, 0, n)
	for i, st := range ts.state {
		if st != pieceComplete {
			out = append(out, i)
			if len(out) >= n {
				break
			}
		}
	}
	return out
}

// FirstIncomplete finds the first gap in playback's piece range, or -1.
func (s *Storage) FirstIncomplete(ih metainfo.Hash, first, end int) int {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return -1
	}

	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	for i := first; i < min(end, len(ts.state)); i++ {
		if ts.state[i] != pieceComplete {
			return i
		}
	}
	return -1
}

// IncompleteInRange lists the missing pieces within the given playback lead.
func (s *Storage) IncompleteInRange(ih metainfo.Hash, first, end int) []int {
	if first >= end {
		return nil
	}
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return nil
	}

	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	var pieces []int
	for i := first; i < min(end, len(ts.state)); i++ {
		if ts.state[i] != pieceComplete {
			pieces = append(pieces, i)
		}
	}
	return pieces
}

// Discard marks the open torrent whose data is about to be deleted: its Close does not flush
// anything to the disk (on a memory card that could take seconds while the client is locked).
func (s *Storage) Discard(ih metainfo.Hash) {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts != nil {
		ts.discard.Store(true)
	}
}

// RangeComplete reports whether every piece that overlaps the torrent bytes
// [off, off+length) of an open torrent is verified.
func (s *Storage) RangeComplete(ih metainfo.Hash, off, length int64) bool {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil || length <= 0 || ts.pieceLen <= 0 {
		return false
	}
	first := int(off / ts.pieceLen)
	last := int((off + length - 1) / ts.pieceLen)
	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	if first < 0 || last >= len(ts.state) {
		return false
	}
	for i := first; i <= last; i++ {
		if !ts.onDiskLocked(i) {
			return false
		}
	}
	return true
}

func (s *Storage) Close() error {
	s.mu.Lock()
	list := make([]*torrentStore, 0, len(s.torrents))
	for _, ts := range s.torrents {
		list = append(list, ts)
	}
	s.mu.Unlock()
	for _, ts := range list {
		_ = ts.Close()
	}
	return nil
}

func (s *Storage) forget(ts *torrentStore) {
	s.mu.Lock()
	if s.torrents[ts.hash] == ts {
		delete(s.torrents, ts.hash)
	}
	s.mu.Unlock()
}

// Piece states.
const (
	pieceUnknown     = 0 // nothing is known, the client verifies it by hashing
	pieceComplete    = 1
	pieceNotComplete = 2
)

type torrentStore struct {
	verifiedChanged chan struct{}
	owner           *Storage
	hash            metainfo.Hash
	files           []File
	pieceLen        int64
	total           int64

	// layout does the I/O: files, segments and the shared handle cache. Reads of different
	// (and even the same) files run in parallel (review remark N-1), the handle eviction is
	// least-recently-used (review remark N-2).
	layout *Layout
	closed atomic.Bool
	// discard is set when the data is about to be deleted: closing then skips the flush.
	discard atomic.Bool

	// cmu guards the completion state.
	cmu        sync.Mutex
	state      []uint8
	unwritten  map[int]bool // verified pieces still in the write buffer (complete for the client, not on disk)
	dirty      bool
	sidecar    string
	lastErrLog time.Time
	stopOnce   sync.Once
	closeOnce  sync.Once
	stop       chan struct{}

	// wb holds pieces that are not on the disk yet (writebuf.go).
	wb writeBuffer
}

func newTorrentStore(owner *Storage, base string, info *metainfo.Info, ih metainfo.Hash) *torrentStore {
	ts := &torrentStore{
		verifiedChanged: make(chan struct{}, 1),
		owner:           owner,
		hash:            ih,
		files:           Files(base, ih, info),
		pieceLen:        info.PieceLength,
		layout:          OpenLayout(base, ih, info),
		state:           make([]uint8, info.NumPieces()),
		unwritten:       make(map[int]bool),
		sidecar:         sidecarPath(base, ih),
		stop:            make(chan struct{}),
	}
	if n := len(ts.files); n > 0 {
		ts.total = ts.files[n-1].Offset + ts.files[n-1].Length
	}
	done, found := ts.loadCompletion()
	if found && done > 0 && done == len(ts.state) && !ts.filesIntact() {
		// The saved state claims a complete download, but the files on disk are
		// missing or have unexpected sizes: the state is stale (the data was
		// deleted, lost or the directory was moved). Distrust it and verify
		// every piece by hashing; otherwise the download would "finish"
		// instantly with the same broken state (review remark V-1).
		log.TLogln("offline: saved state says complete but the files on disk do not match, verifying by hashing", ih.HexString())
		for i := range ts.state {
			ts.state[i] = pieceUnknown
		}
		done, found = 0, false
	}
	if found {
		log.TLogln("offline: opened", ih.HexString(), "- verified pieces from the saved state:", done, "of", len(ts.state))
	} else if !ts.anyFileOnDisk() {
		// a new download: there is nothing to verify, do not hash every piece
		for i := range ts.state {
			ts.state[i] = pieceNotComplete
		}
		ts.dirty = true
		log.TLogln("offline: opened", ih.HexString(), "- new download")
	} else {
		log.TLogln("offline: opened", ih.HexString(), "- no saved state, pieces found on disk are verified by hashing")
	}
	ts.distrustInterruptedMerge()
	ts.wb.init()
	go ts.writerLoop()
	go ts.flushLoop()
	return ts
}

// distrustInterruptedMerge makes the client verify by hashing the pieces of a segment whose
// move into its file was interrupted by a crash (see Layout.interruptedMerge).
func (ts *torrentStore) distrustInterruptedMerge() {
	pieces := ts.layout.InterruptedMergePieces(ts.pieceLen)
	if len(pieces) == 0 {
		return
	}
	ts.cmu.Lock()
	for _, p := range pieces {
		if p < len(ts.state) && ts.state[p] == pieceComplete {
			ts.state[p] = pieceUnknown
			ts.dirty = true
		}
	}
	ts.cmu.Unlock()
	log.TLogln("offline: a segment move was interrupted, verifying", len(pieces), "pieces by hashing", ts.hash.HexString())
	// the saved state must not vouch for those pieces any more before the note goes away
	if ts.saveCompletion() == nil {
		ts.layout.ClearInterruptedMerge()
	}
}

// anyFileOnDisk reports whether anything of the torrent already exists on disk.
func (ts *torrentStore) anyFileOnDisk() bool { return ts.layout.anyData() }

// filesIntact reports whether every byte of every file has its place on disk.
// It is the torrentStore-side equivalent of FilesIntact (layout.go).
func (ts *torrentStore) filesIntact() bool { return ts.layout.intact() }

func sidecarPath(base string, hash metainfo.Hash) string {
	return filepath.Join(base, hash.HexString()+".pieces")
}

const sidecarMagic = "TSOFF1\n"

// loadCompletion restores the verified-pieces bitmap saved earlier. The saved state is trusted
// in both directions: a piece that is not marked complete is downloaded again without hashing
// it first. (Hashing every unfinished piece at start made a resumed download crawl for minutes
// and could crash the client when the torrent was closed meanwhile.) Without a saved state the
// client hashes every piece it finds on disk.
func (ts *torrentStore) loadCompletion() (complete int, found bool) {
	buf, err := os.ReadFile(ts.sidecar)
	if err != nil {
		return 0, false
	}
	bits, ok := parseSidecar(buf, len(ts.state))
	if !ok {
		return 0, false // missing or damaged (e.g. torn write): verify by hashing instead
	}
	for i, b := range bits {
		if b == '1' {
			ts.state[i] = pieceComplete
			complete++
		} else {
			ts.state[i] = pieceNotComplete
		}
	}
	return complete, true
}

// parseSidecar returns the bitmap of a saved state (current format with a CRC, or the legacy one).
func parseSidecar(buf []byte, pieces int) ([]byte, bool) {
	bits := buf
	if len(buf) == len(sidecarMagic)+pieces+4 && string(buf[:len(sidecarMagic)]) == sidecarMagic {
		body := buf[:len(buf)-4]
		if crc32.ChecksumIEEE(body) != binary.BigEndian.Uint32(buf[len(buf)-4:]) {
			return nil, false
		}
		bits = body[len(sidecarMagic):]
	}
	if len(bits) != pieces {
		return nil, false
	}
	return bits, true
}

// SidecarProgress returns the size of the verified data saved for a torrent that is not open
// (for example a paused one).
func SidecarProgress(base string, hash metainfo.Hash, pieceLen int64, pieces int, total int64) (int64, bool) {
	buf, err := os.ReadFile(sidecarPath(base, hash))
	if err != nil {
		return 0, false
	}
	bits, ok := parseSidecar(buf, pieces)
	if !ok {
		return 0, false
	}
	n := 0
	for _, b := range bits {
		if b == '1' {
			n++
		}
	}
	bytes := int64(n) * pieceLen
	if pieces > 0 && bits[pieces-1] == '1' {
		bytes -= int64(pieces)*pieceLen - total // the last piece is usually shorter
	}
	if bytes < 0 {
		bytes = 0
	}
	if bytes > total {
		bytes = total
	}
	return bytes, true
}

// RecheckInterruptedMerge verifies by hashing the pieces of a segment whose move into its file
// was interrupted by a crash, for a torrent that is not open (a finished one). Pieces that do not
// match are marked incomplete in the saved state, so that a download can fetch them again.
func RecheckInterruptedMerge(base string, hash metainfo.Hash, info *metainfo.Info) ([]int, error) {
	l := OpenLayout(base, hash, info)
	defer l.Release()
	pieces := l.InterruptedMergePieces(info.PieceLength)
	if len(pieces) == 0 {
		return nil, nil
	}
	bad := l.VerifyPieces(info, pieces)
	if len(bad) > 0 {
		if err := markSidecarIncomplete(sidecarPath(base, hash), info.NumPieces(), bad); err != nil {
			return bad, err
		}
	}
	l.ClearInterruptedMerge()
	return bad, nil
}

// markSidecarIncomplete clears the given pieces in a saved state. Without a usable saved state
// there is nothing to change: the next download verifies every piece on disk by hashing anyway.
func markSidecarIncomplete(path string, pieces int, bad []int) error {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	bits, ok := parseSidecar(buf, pieces)
	if !ok {
		return nil
	}
	out := make([]byte, len(sidecarMagic)+pieces+4)
	copy(out, sidecarMagic)
	copy(out[len(sidecarMagic):], bits)
	for _, p := range bad {
		if p >= 0 && p < pieces {
			out[len(sidecarMagic)+p] = '0'
		}
	}
	binary.BigEndian.PutUint32(out[len(out)-4:], crc32.ChecksumIEEE(out[:len(out)-4]))
	return writeSidecar(path, out)
}

// completeCount returns the number of verified pieces.
func (ts *torrentStore) completeCount() int {
	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	n := 0
	for _, st := range ts.state {
		if st == pieceComplete {
			n++
		}
	}
	return n
}

// verifiedBytes is the size of the verified pieces, i.e. the data that survives a restart.
func (ts *torrentStore) verifiedBytes() int64 {
	ts.cmu.Lock()
	defer ts.cmu.Unlock()
	n := 0
	for _, st := range ts.state {
		if st == pieceComplete {
			n++
		}
	}
	b := int64(n) * ts.pieceLen
	if last := len(ts.state) - 1; last >= 0 && ts.state[last] == pieceComplete {
		b -= int64(len(ts.state))*ts.pieceLen - ts.total // the last piece is usually shorter
	}
	if b < 0 {
		b = 0
	}
	if b > ts.total {
		b = ts.total
	}
	return b
}

// writeSidecar overwrites the saved state in place and fsyncs it. A rename of a temporary file is
// deliberately not used: on Windows it fails whenever a virus scanner or indexer holds the file,
// which left the saved state stale for a long time. Retries cover short sharing violations; the CRC
// protects against a torn write.
func writeSidecar(path string, buf []byte) (err error) {
	for attempt := 0; attempt < 5; attempt++ {
		if err = writeFileSync(path, buf); err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
	}
	return err
}

func writeFileSync(path string, buf []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(buf)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// saveCompletion saves the piece state. The state must never get ahead of the
// data: the files written to are fsynced first, and the state is saved only if
// that worked (otherwise it stays dirty and is retried). Without the fsync a
// power loss could leave a state that vouches for pieces that never reached the disk.
func (ts *torrentStore) saveCompletion() error {
	ts.cmu.Lock()
	if !ts.dirty {
		ts.cmu.Unlock()
		return nil
	}
	buf := make([]byte, len(sidecarMagic)+len(ts.state)+4)
	copy(buf, sidecarMagic)
	for i, st := range ts.state {
		if st == pieceComplete && !ts.unwritten[i] {
			buf[len(sidecarMagic)+i] = '1'
		} else {
			buf[len(sidecarMagic)+i] = '0'
		}
	}
	binary.BigEndian.PutUint32(buf[len(buf)-4:], crc32.ChecksumIEEE(buf[:len(buf)-4]))
	ts.dirty = false
	ts.cmu.Unlock()

	// every piece in buf was written before it was marked complete (or, from the write buffer,
	// before pieceWritten), so every file and segment that has data of these pieces is already
	// in the dirty set
	err := ts.layout.syncDirty()
	if err == nil {
		err = writeSidecar(ts.sidecar, buf)
	}
	if err != nil {
		ts.cmu.Lock()
		ts.dirty = true // try again on the next tick
		quiet := time.Since(ts.lastErrLog) < 30*time.Second
		if !quiet {
			ts.lastErrLog = time.Now()
		}
		ts.cmu.Unlock()
		if !quiet {
			log.TLogln("offline: cannot save the piece state of", ts.hash.HexString(), err)
		}
		return err
	}
	return nil
}

func (ts *torrentStore) flushLoop() {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	last := time.Now()
	var took time.Duration
	for {
		select {
		case <-ts.stop:
			return
		case now := <-t.C:
			// An fsync on a memory card takes long and stalls the writes meanwhile: the interval
			// grows with the time the last flush took, so the card spends at most about a tenth of
			// its time flushing. A power loss costs at most flushIntervalMax of downloading.
			wait := max(flushInterval, 10*took)
			if Playing() {
				wait = max(wait, flushIntervalPlaying)
			}
			if now.Sub(last) < min(wait, flushIntervalMax) {
				continue
			}
			start := time.Now()
			ts.saveCompletion()
			took = time.Since(start)
			last = time.Now()
		}
	}
}

// Close implements storage.TorrentImpl. It is safe to call more than once.
//
// The client calls it while holding its own lock, so every torrent waits for it: a flush of
// the data written since the last one can take seconds on a memory card. Callers that keep the
// data flush it beforehand (Storage.Flush), callers that delete it mark it with Discard.
func (ts *torrentStore) Close() error {
	ts.closeOnce.Do(func() {
		ts.stopOnce.Do(func() { close(ts.stop) })
		// verified pieces still in memory are written first (callers that keep the data have
		// drained them already with Flush), unfinished ones are dropped
		ts.stopWriter(ts.discard.Load())
		if ts.discard.Load() {
			log.TLogln("offline: storage closed without a flush, the data is being deleted", ts.hash.HexString())
		} else {
			ts.saveCompletion()
			ts.saveCompletion() // a failed save leaves the state dirty: one more try
			log.TLogln("offline: storage closed", ts.hash.HexString(),
				"- verified pieces:", ts.completeCount(), "of", len(ts.state))
		}

		ts.closed.Store(true)
		ts.layout.Release()

		ts.owner.forget(ts)
	})
	return nil
}

func (ts *torrentStore) Piece(p metainfo.Piece) storage.PieceImpl {
	return &pieceImpl{ts: ts, idx: p.Index(), off: p.Offset()}
}

// readAt and writeAt run through the shared layout. After Close the store reads as empty and
// refuses writes, whoever else still uses the layout.
func (ts *torrentStore) readAt(b []byte, global int64) (int, error) {
	if ts.closed.Load() {
		return 0, io.EOF
	}
	return ts.layout.readAt(b, global)
}

func (ts *torrentStore) writeAt(b []byte, global int64) (int, error) {
	if ts.closed.Load() {
		return 0, errClosed
	}
	return ts.layout.writeAt(b, global)
}

type pieceImpl struct {
	ts  *torrentStore
	idx int
	off int64 // offset of the piece inside the torrent data stream
}

func (p *pieceImpl) ReadAt(b []byte, off int64) (int, error)  { return p.ts.readPiece(p.idx, b, off) }
func (p *pieceImpl) WriteAt(b []byte, off int64) (int, error) { return p.ts.writePiece(p.idx, b, off) }

func (p *pieceImpl) setState(st uint8, inMemory bool) {
	p.ts.cmu.Lock()
	if p.idx >= 0 && p.idx < len(p.ts.state) {
		if inMemory {
			p.ts.unwritten[p.idx] = true
		} else if p.ts.unwritten[p.idx] {
			delete(p.ts.unwritten, p.idx)
			p.ts.dirty = true
		}
		if p.ts.state[p.idx] != st {
			p.ts.state[p.idx] = st
			p.ts.dirty = true
			if st == pieceComplete {
				select {
				case p.ts.verifiedChanged <- struct{}{}:
				default:
				}
			}
		}
	}
	p.ts.cmu.Unlock()
}

func (p *pieceImpl) MarkComplete() error {
	// Marked as only in memory before the writer can see it, so that its pieceWritten always
	// comes after; corrected right away when the piece is not buffered.
	p.setState(pieceComplete, true)
	if !p.ts.pieceVerified(p.idx) {
		p.ts.pieceWritten(p.idx)
	}
	return nil
}

func (p *pieceImpl) MarkNotComplete() error {
	p.ts.pieceFailed(p.idx)
	p.setState(pieceNotComplete, false)
	return nil
}

// pieceWritten is called by the writer once a verified piece is on the disk: from now on the
// saved state may vouch for it (after the next fsync).
func (ts *torrentStore) pieceWritten(idx int) {
	ts.cmu.Lock()
	if ts.unwritten[idx] {
		delete(ts.unwritten, idx)
		ts.dirty = true
	}
	ts.cmu.Unlock()
}

// onDisk reports whether piece i is verified and its data is in the files (not only in memory).
// Must be called with cmu held.
func (ts *torrentStore) onDiskLocked(i int) bool {
	return ts.state[i] == pieceComplete && !ts.unwritten[i]
}

func (p *pieceImpl) Completion() storage.Completion {
	p.ts.cmu.Lock()
	defer p.ts.cmu.Unlock()
	if p.idx < 0 || p.idx >= len(p.ts.state) {
		return storage.Completion{}
	}
	switch p.ts.state[p.idx] {
	case pieceComplete:
		return storage.Completion{Complete: true, Ok: true}
	case pieceNotComplete:
		return storage.Completion{Complete: false, Ok: true}
	}
	return storage.Completion{}
}
