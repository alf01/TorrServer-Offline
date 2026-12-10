package offline

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

// segTorrent is a small torrent with real piece hashes over deterministic data. Tiny segments
// make the out-of-order cases cheap: SegmentSize is restored after the test.
type segTorrent struct {
	base string
	hash metainfo.Hash
	info *metainfo.Info
	data []byte
}

func newSegTorrent(t *testing.T, segSize, pieceLen int64, lengths ...int64) *segTorrent {
	t.Helper()
	old := SegmentSize
	SegmentSize = segSize
	t.Cleanup(func() { SegmentSize = old })
	oldMode := ModeFunc
	t.Cleanup(func() { ModeFunc = oldMode })

	var total int64
	files := make([]metainfo.FileInfo, len(lengths))
	for i, n := range lengths {
		files[i] = metainfo.FileInfo{Path: []string{string(rune('a'+i)) + ".bin"}, Length: n}
		total += n
	}
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	var pieces []byte
	for off := int64(0); off < total; off += pieceLen {
		sum := sha1.Sum(data[off:min(off+pieceLen, total)])
		pieces = append(pieces, sum[:]...)
	}
	info := &metainfo.Info{Name: "Show", PieceLength: pieceLen, Pieces: pieces, Files: files}
	st := &segTorrent{base: t.TempDir(), hash: testHash(), info: info, data: data}
	t.Cleanup(func() { closeLayoutRoot(TorrentRoot(st.base, st.hash)) })
	return st
}

func (st *segTorrent) open() *Layout { return OpenLayout(st.base, st.hash, st.info) }

func (st *segTorrent) write(t *testing.T, l *Layout, off, n int64) {
	t.Helper()
	if m, err := l.writeAt(st.data[off:off+n], off); err != nil || int64(m) != n {
		t.Fatalf("write [%d,+%d): n=%d err=%v", off, n, m, err)
	}
}

func (st *segTorrent) checkRead(t *testing.T, l *Layout, off, n int64) {
	t.Helper()
	buf := make([]byte, n)
	if m, err := l.readAt(buf, off); err != nil || int64(m) != n {
		t.Fatalf("read [%d,+%d): n=%d err=%v", off, n, m, err)
	}
	if !bytes.Equal(buf, st.data[off:off+n]) {
		t.Fatalf("read [%d,+%d): wrong data", off, n)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return -1
	}
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

var allComplete = func(off, length int64) bool { return true }

// A write far behind the end of the file must not extend the file (a filesystem without
// sparse files would write zeros up to it): it goes to a segment file of its own.
func TestFarWriteGoesToSegment(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 1000)
	l := st.open()
	defer l.Release()
	disk := l.files[0].Disk

	st.write(t, l, 0, 40) // near the start: into the file itself
	if got := fileSize(t, disk); got != 40 {
		t.Fatalf("file size after a write at the start = %d, want 40", got)
	}
	st.write(t, l, 640, 50) // segment 10, far behind the end
	if got := fileSize(t, disk); got != 40 {
		t.Fatalf("a far write extended the file to %d bytes", got)
	}
	seg := segmentPath(l.root, 0, 10)
	if got := fileSize(t, seg); got != 50 {
		t.Fatalf("segment 10 size = %d, want 50", got)
	}
	st.checkRead(t, l, 0, 40)
	st.checkRead(t, l, 640, 50)

	// the next segment after the end of the file is still written in place: the frontier of a
	// download in file order never pays for a copy
	st.write(t, l, 100, 30) // segment 1 starts at 64 <= 40+64
	if exists(segmentPath(l.root, 0, 1)) {
		t.Fatal("a write within one segment after the end of the file must go to the file")
	}
	if got := fileSize(t, disk); got != 130 {
		t.Fatalf("file size = %d, want 130", got)
	}
}

// Once a segment lives in a segment file, every byte of it goes there: data of one segment is
// never split between the file and its segment file.
func TestSegmentStaysWhole(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 1000)
	l := st.open()
	defer l.Release()

	st.write(t, l, 330, 10) // segment 5 -> segment file
	st.write(t, l, 0, 64)   // segment 0 in place
	st.write(t, l, 64, 64)  // segment 1 in place
	st.write(t, l, 128, 64) // 2
	st.write(t, l, 192, 64) // 3
	st.write(t, l, 256, 64) // 4, the file now reaches segment 5
	st.write(t, l, 320, 10) // the rest of segment 5 must join its segment file
	st.write(t, l, 340, 44)
	if got := fileSize(t, segmentPath(l.root, 0, 5)); got != 64 {
		t.Fatalf("segment 5 size = %d, want the whole segment (64)", got)
	}
	st.checkRead(t, l, 0, 384)
}

func TestMergeMovesVerifiedSegmentsInOrder(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 1000)
	l := st.open()
	defer l.Release()
	disk := l.files[0].Disk

	st.write(t, l, 0, 64)
	st.write(t, l, 320, 64) // segment 5
	st.write(t, l, 960, 40) // the last, short segment 15

	// the file has not reached segment 5 yet: nothing can be moved without writing zeros
	if moved, err := l.MergeNext(allComplete, nil); err != nil || moved {
		t.Fatalf("merge before the file reaches the segment: moved=%v err=%v", moved, err)
	}
	st.write(t, l, 64, 256) // segments 1-4 in place, the file now ends where segment 5 starts

	// not verified yet: stays
	if moved, _ := l.MergeNext(func(off, n int64) bool { return false }, nil); moved {
		t.Fatal("an unverified segment must not be moved")
	}
	if moved, err := l.MergeNext(allComplete, nil); err != nil || !moved {
		t.Fatalf("merge of segment 5: moved=%v err=%v", moved, err)
	}
	if exists(segmentPath(l.root, 0, 5)) {
		t.Fatal("the segment file must be removed after the move")
	}
	if got := fileSize(t, disk); got != 384 {
		t.Fatalf("file size after the move = %d, want 384", got)
	}
	st.checkRead(t, l, 0, 384)
	st.checkRead(t, l, 960, 40)

	// the rest arrives in order, then the last segment can be moved as well
	st.write(t, l, 384, 576)
	if moved, err := l.MergeNext(allComplete, nil); err != nil || !moved {
		t.Fatalf("merge of the last segment: moved=%v err=%v", moved, err)
	}
	if got := fileSize(t, disk); got != 1000 {
		t.Fatalf("file size = %d, want 1000", got)
	}
	if exists(segmentsRoot(l.root)) {
		t.Fatal("the empty #segments directory must be removed")
	}
	if !l.intact() {
		t.Fatal("a complete file must be intact")
	}
	got, err := os.ReadFile(disk)
	if err != nil || !bytes.Equal(got, st.data) {
		t.Fatalf("the merged file differs from the torrent data (err=%v)", err)
	}
	if moved, _ := l.MergeNext(allComplete, nil); moved {
		t.Fatal("nothing must be left to move")
	}
}

// A stream that has the segment open while it is moved keeps reading the old copy; the segment
// file disappears with the last reader, new readers use the file.
func TestMergeWhileReading(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	defer l.Release()

	st.write(t, l, 0, 64)
	st.write(t, l, 192, 64) // segment 3, far: segment file
	st.write(t, l, 64, 128)
	segFile := segmentPath(l.root, 0, 3)

	h, err := l.acquire(handleKey{0, 3}, false) // a reader in the middle of a read
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := l.MergeNext(allComplete, nil); err != nil || !moved {
		t.Fatalf("merge: moved=%v err=%v", moved, err)
	}
	buf := make([]byte, 64)
	if _, err := h.f.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, st.data[192:256]) {
		t.Fatalf("the pinned reader lost its data: %v", err)
	}
	st.checkRead(t, l, 192, 64) // a new read comes from the file
	l.release(h)
	if exists(segFile) {
		t.Fatal("the moved segment file must be removed once its last reader is gone")
	}
}

// A crash after the copy but before the segment file was removed: on the next start the segment
// file is still authoritative, whatever the file holds in that range.
func TestCrashBeforeSegmentRemoval(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	st.write(t, l, 0, 64)
	st.write(t, l, 192, 64)
	l.Release()

	// the "copy" reached the file only partly and with garbage
	f, err := os.OpenFile(filepath.Join(TorrentRoot(st.base, st.hash), "Show", "a.bin"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xEE}, 150), 64); err != nil {
		t.Fatal(err)
	}
	f.Close()

	l = st.open()
	defer l.Release()
	st.checkRead(t, l, 192, 64)
	st.write(t, l, 64, 128) // the real data of segments 1-2
	if moved, err := l.MergeNext(allComplete, nil); err != nil || !moved {
		t.Fatalf("merge after the restart: moved=%v err=%v", moved, err)
	}
	st.checkRead(t, l, 0, 256)
}

// The move of a segment completed and its segment file was removed, but the note is still
// there: the pieces of that segment are reported, and a damaged copy is detected by hashing.
func TestInterruptedMergeIsVerified(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	st.write(t, l, 0, 256)
	l.Release()
	if err := os.MkdirAll(segmentsRoot(TorrentRoot(st.base, st.hash)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMergeNote(TorrentRoot(st.base, st.hash), 0, 2)

	l = st.open()
	defer l.Release()
	pieces := l.InterruptedMergePieces(st.info.PieceLength)
	if len(pieces) != 2 || pieces[0] != 4 || pieces[1] != 5 {
		t.Fatalf("pieces of the interrupted segment = %v, want [4 5]", pieces)
	}
	if bad := l.VerifyPieces(st.info, pieces); len(bad) != 0 {
		t.Fatalf("intact pieces reported bad: %v", bad)
	}
	// the filesystem lost a part of the copy
	f, _ := os.OpenFile(l.files[0].Disk, os.O_WRONLY, 0)
	f.WriteAt([]byte{0, 0, 0}, 170)
	f.Close()
	if bad := l.VerifyPieces(st.info, pieces); len(bad) != 1 || bad[0] != 5 {
		t.Fatalf("damaged piece not found: %v", bad)
	}
	l.ClearInterruptedMerge()
	if l.InterruptedMergePieces(st.info.PieceLength) != nil {
		t.Fatal("the note must be gone")
	}
}

// A note about a segment whose segment file still exists is harmless: that copy is authoritative.
func TestInterruptedMergeWithSegmentFileIsIgnored(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	defer l.Release()
	st.write(t, l, 0, 64)
	st.write(t, l, 192, 64)
	writeMergeNote(l.root, 0, 3)
	if p := l.InterruptedMergePieces(st.info.PieceLength); p != nil {
		t.Fatalf("pieces reported for a segment that is still a segment file: %v", p)
	}
}

func TestSegmentsModeKeepsEverythingInSegments(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 300)
	ModeFunc = func() Mode { return ModeSegments }
	l := st.open()
	defer l.Release()
	st.write(t, l, 0, 300)
	if exists(l.files[0].Disk) {
		t.Fatal("in the segments mode nothing must be written to the file itself")
	}
	for seg := 0; seg < 5; seg++ {
		if !exists(segmentPath(l.root, 0, seg)) {
			t.Fatalf("segment %d missing", seg)
		}
	}
	st.checkRead(t, l, 0, 300)
	if !l.intact() {
		t.Fatal("complete segments must count as intact")
	}
	if got := l.SegmentedBytes(); got != 300 {
		t.Fatalf("SegmentedBytes = %d, want 300", got)
	}
	// switching back to files lets the merge assemble the file from the start
	ModeFunc = func() Mode { return ModeFiles }
	for i := 0; i < 5; i++ {
		if moved, err := l.MergeNext(allComplete, nil); err != nil || !moved {
			t.Fatalf("merge %d: moved=%v err=%v", i, moved, err)
		}
	}
	got, _ := os.ReadFile(l.files[0].Disk)
	if !bytes.Equal(got, st.data) {
		t.Fatal("the assembled file differs")
	}
}

// A download made before segments existed is a plain file: it is read and checked as it is.
func TestPlainFilesNeedNoConversion(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 200, 50)
	for _, f := range Files(st.base, st.hash, st.info) {
		if err := os.MkdirAll(filepath.Dir(f.Disk), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.Disk, st.data[f.Offset:f.Offset+f.Length], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !FilesIntact(st.base, st.hash, st.info) {
		t.Fatal("plain files must be intact")
	}
	if HasSegments(st.base, st.hash) {
		t.Fatal("plain files have no segments")
	}
	r, err := OpenFile(st.base, st.hash, st.info, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, st.data[200:250]) {
		t.Fatalf("reading a plain file: err=%v", err)
	}
	// even in the segments mode new writes to such a file stay in it
	ModeFunc = func() Mode { return ModeSegments }
	l := st.open()
	defer l.Release()
	st.write(t, l, 100, 20)
	if HasSegments(st.base, st.hash) {
		t.Fatal("a write into an existing plain file must not create a segment")
	}
}

func TestIntactNeedsEveryByte(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	defer l.Release()
	st.write(t, l, 0, 64)
	st.write(t, l, 192, 64)
	if l.intact() {
		t.Fatal("segments 1-2 are missing: not intact")
	}
	st.write(t, l, 64, 128)
	if !l.intact() {
		t.Fatal("every byte is on disk: intact")
	}
	if err := os.Truncate(segmentPath(l.root, 0, 3), 10); err != nil {
		t.Fatal(err)
	}
	if l.intact() {
		t.Fatal("a truncated segment file must break the check")
	}
}

func TestFileReaderAcrossSegments(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 100, 400)
	l := st.open()
	defer l.Release()
	st.write(t, l, 0, 100)
	st.write(t, l, 100, 30)
	st.write(t, l, 400, 100) // far in the second file: a segment file
	st.write(t, l, 130, 270)

	r, err := OpenFile(st.base, st.hash, st.info, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if n, _ := r.Seek(0, io.SeekEnd); n != 400 {
		t.Fatalf("size = %d, want 400", n)
	}
	if _, err := r.Seek(250, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, st.data[350:500]) {
		t.Fatalf("read across a file/segment boundary: err=%v len=%d", err, len(got))
	}
}

func TestRemoveDataClosesLayout(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	st.write(t, l, 192, 64)
	if err := RemoveData(st.base, st.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := l.writeAt(st.data[:10], 0); !errors.Is(err, errClosed) {
		t.Fatalf("a write after the removal must fail with errClosed, got %v", err)
	}
	l.Release()
	if exists(TorrentRoot(st.base, st.hash)) {
		t.Fatal("the torrent directory must be removed")
	}
	// a new download of the same torrent gets a fresh layout
	l = st.open()
	defer l.Release()
	st.write(t, l, 0, 64)
	st.checkRead(t, l, 0, 64)
}

// The store of a download that was interrupted while moving a segment distrusts its pieces.
func TestStoreDistrustsInterruptedMerge(t *testing.T) {
	st := newSegTorrent(t, 64, 32, 256)
	l := st.open()
	st.write(t, l, 0, 256)
	l.Release()
	writeBits(t, st.base, st.hash, "11111111")
	root := TorrentRoot(st.base, st.hash)
	if err := os.MkdirAll(segmentsRoot(root), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMergeNote(root, 0, 1) // segment 1 = pieces 2 and 3

	ts := newTorrentStore(NewStorage(st.base), st.base, st.info, st.hash)
	defer ts.Close()
	for p, want := range []uint8{1, 1, pieceUnknown, pieceUnknown, 1, 1, 1, 1} {
		if ts.state[p] != want {
			t.Fatalf("piece %d: state %d, want %d", p, ts.state[p], want)
		}
	}
	if exists(mergeNotePath(root)) {
		t.Fatal("the note must be removed once the state no longer vouches for the pieces")
	}
	if done, _ := ts.loadCompletion(); done != 6 {
		t.Fatalf("the saved state still vouches for %d pieces, want 6", done)
	}
}

// Writers deliver chunks in random order while readers read verified ranges and the merge
// moves segments: in the end the file holds exactly the torrent data. Run it with -race.
func TestConcurrentWritesReadsAndMerges(t *testing.T) {
	st := newSegTorrent(t, 256, 64, 6000, 4000)
	l := st.open()
	defer l.Release()

	const chunk = 64
	total := int64(len(st.data))
	order := make([]int64, 0, total/chunk+1)
	for off := int64(0); off < total; off += chunk {
		order = append(order, off)
	}
	// a playback-like jump ahead first, then a mostly sequential download
	rnd := uint32(12345)
	next := func(n int) int { rnd = rnd*1664525 + 1013904223; return int(rnd>>8) % n }
	for i := range order {
		j := i + next(min(8, len(order)-i))
		order[i], order[j] = order[j], order[i]
	}
	order = append([]int64{5000, 5064, 5128, 9000}, order...)

	var verified sync.Map // chunk offset -> written
	complete := func(off, n int64) bool {
		for o := off - off%chunk; o < off+n; o += chunk {
			if _, ok := verified.Load(o); !ok {
				return false
			}
		}
		return true
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	work := make(chan int64)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for off := range work {
				n := min(int64(chunk), total-off)
				if _, err := l.writeAt(st.data[off:off+n], off); err != nil {
					t.Error(err)
					return
				}
				verified.Store(off, true)
			}
		}()
	}
	var rg sync.WaitGroup
	rg.Add(2)
	go func() { // merge
		defer rg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, err := l.MergeNext(complete, nil); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() { // reader of verified chunks
		defer rg.Done()
		buf := make([]byte, chunk)
		for {
			select {
			case <-done:
				return
			default:
			}
			verified.Range(func(k, _ any) bool {
				off := k.(int64)
				n := min(int64(chunk), total-off)
				if m, err := l.readAt(buf[:n], off); err != nil || int64(m) != n || !bytes.Equal(buf[:n], st.data[off:off+n]) {
					t.Errorf("read of a written chunk at %d: n=%d err=%v", off, m, err)
					return false
				}
				return true
			})
		}
	}()
	seen := make(map[int64]bool)
	for _, off := range order {
		if !seen[off] {
			seen[off] = true
			work <- off
		}
	}
	close(work)
	wg.Wait()
	close(done)
	rg.Wait() // MergeNext reports "nothing to do" while another merge runs: finish alone
	for moved := true; moved; {
		var err error
		if moved, err = l.MergeNext(complete, nil); err != nil {
			t.Fatal(err)
		}
	}

	if got := l.SegmentedBytes(); got != 0 {
		t.Fatalf("%d bytes left in segments after the download", got)
	}
	for _, f := range l.files {
		got, err := os.ReadFile(f.Disk)
		if err != nil || !bytes.Equal(got, st.data[f.Offset:f.Offset+f.Length]) {
			t.Fatalf("%s differs from the torrent data (err=%v)", f.Path, err)
		}
	}
}
