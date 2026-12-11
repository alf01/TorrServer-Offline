package offline

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func pieceData(i int, n int64) []byte {
	b := make([]byte, n)
	for k := range b {
		b[k] = byte(i*7 + k%251)
	}
	return b
}

func bufInfo(pieceLen int64, pieces int, files ...int64) *metainfo.Info {
	info := &metainfo.Info{Name: "Show", PieceLength: pieceLen, Pieces: make([]byte, 20*pieces)}
	for i, n := range files {
		info.Files = append(info.Files, metainfo.FileInfo{Path: []string{"e" + string(rune('1'+i)) + ".mkv"}, Length: n})
	}
	return info
}

func openBuffered(t *testing.T, info *metainfo.Info) (*Storage, storage.TorrentImpl, metainfo.Hash, string) {
	t.Helper()
	base := t.TempDir()
	ih := testHash()
	s := NewStorage(base)
	impl, err := s.OpenTorrent(info, ih)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Discard(ih); _ = impl.Close() })
	return s, impl, ih, base
}

func writeChunks(t *testing.T, p storage.PieceImpl, data []byte, chunks []int) {
	t.Helper()
	for _, c := range chunks {
		from := int64(c) * bufBlock
		to := min(from+bufBlock, int64(len(data)))
		if n, err := p.WriteAt(data[from:to], from); err != nil || n != int(to-from) {
			t.Fatalf("write chunk %d: n=%d err=%v", c, n, err)
		}
	}
}

func readAll(p storage.PieceImpl, n int64) ([]byte, error) {
	b := make([]byte, n)
	got, err := p.ReadAt(b, 0)
	if err != nil && got == len(b) {
		err = nil
	}
	return b[:got], err
}

func fileBytes(t *testing.T, base string, ih metainfo.Hash, info *metainfo.Info, index int) []byte {
	t.Helper()
	r, err := OpenFile(base, ih, info, index)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func savedBits(t *testing.T, base string, ih metainfo.Hash, pieces int) string {
	t.Helper()
	buf, err := os.ReadFile(sidecarPath(base, ih))
	if err != nil {
		t.Fatal(err)
	}
	bits, ok := parseSidecar(buf, pieces)
	if !ok {
		t.Fatal("damaged sidecar")
	}
	return string(bits)
}

// The chunks of a piece stay in memory until it is verified, the hash is read from memory, and
// the verified piece reaches the files in one go.
func TestBufferedPieceReachesTheDiskAfterVerification(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 2, 2*pl)
	s, impl, ih, base := openBuffered(t, info)
	p := impl.Piece(info.Piece(0))
	data := pieceData(0, pl)
	writeChunks(t, p, data, []int{3, 1, 0, 2}) // out of order, as peers deliver them

	if _, err := os.Stat(Files(base, ih, info)[0].Disk); !os.IsNotExist(err) {
		t.Fatalf("an unverified piece must not touch the disk: %v", err)
	}
	if got, err := readAll(p, pl); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("hash read from memory: err=%v equal=%v", err, bytes.Equal(got, data))
	}
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if !p.Completion().Complete {
		t.Fatal("a verified piece is complete for the client while it is being written")
	}
	if err := s.Flush(ih); err != nil {
		t.Fatal(err)
	}
	if bits := savedBits(t, base, ih, 2); bits != "10" {
		t.Fatalf("saved state %q, want 10", bits)
	}
	if got := fileBytes(t, base, ih, info, 0); !bytes.Equal(got[:pl], data) {
		t.Fatal("the file does not hold the verified piece")
	}
	if got, err := readAll(p, pl); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read from the disk after the write: err=%v", err)
	}
}

// A buffered piece reads as EOF where chunks are missing, like a missing file does.
func TestPartialBufferedPieceReadsAsEOF(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	_, impl, _, _ := openBuffered(t, info)
	p := impl.Piece(info.Piece(0))
	data := pieceData(0, pl)
	writeChunks(t, p, data, []int{1})
	b := make([]byte, bufBlock)
	if n, err := p.ReadAt(b, 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("missing chunk: n=%d err=%v, want 0 EOF", n, err)
	}
	if n, err := p.ReadAt(b, bufBlock); n != bufBlock || err != nil || !bytes.Equal(b, data[bufBlock:2*bufBlock]) {
		t.Fatalf("present chunk: n=%d err=%v", n, err)
	}
	b = make([]byte, 2*bufBlock)
	if n, err := p.ReadAt(b, bufBlock); n != bufBlock || !errors.Is(err, io.EOF) {
		t.Fatalf("read across a gap: n=%d err=%v, want %d EOF", n, err, bufBlock)
	}
}

// A piece that fails its hash never reaches the disk.
func TestFailedPieceNeverReachesTheDisk(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	s, impl, ih, base := openBuffered(t, info)
	p := impl.Piece(info.Piece(0))
	writeChunks(t, p, pieceData(0, pl), []int{0, 1, 2, 3})
	if err := p.MarkNotComplete(); err != nil {
		t.Fatal(err)
	}
	if n, err := p.ReadAt(make([]byte, 10), 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("data of a failed piece must be gone: n=%d err=%v", n, err)
	}
	if err := s.Flush(ih); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(Files(base, ih, info)[0].Disk); !os.IsNotExist(err) {
		t.Fatalf("a failed piece must not touch the disk: %v", err)
	}
	if ts := s.torrents[ih]; ts.bufferedBytes() != 0 {
		t.Fatalf("%d bytes still buffered", ts.bufferedBytes())
	}
}

// The saved state never vouches for a piece that is only in memory: while the disk refuses the
// write the piece is saved as missing and Flush fails; once the disk works again the writer
// retries and the piece is saved.
func TestSavedStateWaitsForTheWrite(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	s, impl, ih, base := openBuffered(t, info)
	disk := Files(base, ih, info)[0].Disk
	if err := os.MkdirAll(disk, 0o755); err != nil { // a directory cannot be written as a file
		t.Fatal(err)
	}
	p := impl.Piece(info.Piece(0))
	data := pieceData(0, pl)
	writeChunks(t, p, data, []int{0, 1, 2, 3})
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(ih); err == nil {
		t.Fatal("Flush must fail while a verified piece cannot be written")
	}
	if bits := savedBits(t, base, ih, 1); bits != "0" {
		t.Fatalf("saved state %q vouches for a piece that is not on the disk", bits)
	}
	if got, err := readAll(p, pl); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the piece must stay readable from memory: %v", err)
	}
	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := s.Flush(ih)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the writer did not retry: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if bits := savedBits(t, base, ih, 1); bits != "1" {
		t.Fatalf("saved state %q after the retry, want 1", bits)
	}
	if got := fileBytes(t, base, ih, info, 0); !bytes.Equal(got, data) {
		t.Fatal("wrong data on the disk after the retry")
	}
}

// Closing writes the verified pieces that are still in memory.
func TestCloseWritesVerifiedPieces(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 3, 3*pl)
	base := t.TempDir()
	ih := testHash()
	s := NewStorage(base)
	impl, err := s.OpenTorrent(info, ih)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		p := impl.Piece(info.Piece(i))
		writeChunks(t, p, pieceData(i, pl), []int{0, 1, 2, 3})
		if err := p.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	writeChunks(t, impl.Piece(info.Piece(2)), pieceData(2, pl), []int{0}) // unfinished: dropped
	if err := impl.Close(); err != nil {
		t.Fatal(err)
	}
	if bits := savedBits(t, base, ih, 3); bits != "110" {
		t.Fatalf("saved state %q, want 110", bits)
	}
	got := fileBytes(t, base, ih, info, 0)
	if !bytes.Equal(got[:2*pl], append(pieceData(0, pl), pieceData(1, pl)...)) {
		t.Fatal("verified pieces were not written on close")
	}
}

// Over the memory budget: unfinished pieces are spilled to the disk and finished there, verified
// ones make the download wait for the writer. Every byte ends up in the right place either way.
func TestBufferBudgetSpillsAndWaits(t *testing.T) {
	old := WriteBufferFunc
	WriteBufferFunc = func() int64 { return 1 } // clamped to the minimum (16 MiB)
	t.Cleanup(func() { WriteBufferFunc = old })

	const pl = 1 << 20
	const pieces = 40
	info := bufInfo(pl, pieces, 15*pl, 25*pl)
	s, impl, ih, base := openBuffered(t, info)
	chunks := int(pl / bufBlock)
	half := make([]int, 0, chunks)
	rest := make([]int, 0, chunks)
	for c := 0; c < chunks; c++ {
		if c%2 == 0 {
			half = append(half, c)
		} else {
			rest = append(rest, c)
		}
	}
	// start every piece (more than the budget holds), then finish them
	for i := 0; i < pieces; i++ {
		writeChunks(t, impl.Piece(info.Piece(i)), pieceData(i, pl), half)
	}
	ts := s.torrents[ih]
	if b := ts.bufferedBytes(); b > writeBufferBudget() {
		t.Fatalf("%d bytes buffered over the budget of %d", b, writeBufferBudget())
	}
	for i := 0; i < pieces; i++ {
		p := impl.Piece(info.Piece(i))
		writeChunks(t, p, pieceData(i, pl), rest)
		if got, err := readAll(p, pl); err != nil || !bytes.Equal(got, pieceData(i, pl)) {
			t.Fatalf("piece %d reads wrong before verification: %v", i, err)
		}
		if err := p.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(ih); err != nil {
		t.Fatal(err)
	}
	if bits := savedBits(t, base, ih, pieces); bits != strings.Repeat("1", pieces) {
		t.Fatalf("saved state %q", bits)
	}
	var want []byte
	for i := 0; i < pieces; i++ {
		want = append(want, pieceData(i, pl)...)
	}
	got := append(fileBytes(t, base, ih, info, 0), fileBytes(t, base, ih, info, 1)...)
	if !bytes.Equal(got, want) {
		t.Fatal("wrong data on the disk")
	}
}

// Many peers write, the client hashes and verifies, readers read, all at once (run with -race).
func TestConcurrentBufferedDownload(t *testing.T) {
	old := WriteBufferFunc
	WriteBufferFunc = func() int64 { return 1 }
	t.Cleanup(func() { WriteBufferFunc = old })

	const pl = 256 << 10
	const pieces = 120
	info := bufInfo(pl, pieces, 50*pl, 70*pl)
	s, impl, ih, base := openBuffered(t, info)
	chunks := int(pl / bufBlock)

	var wg sync.WaitGroup
	errs := make(chan error, pieces)
	sem := make(chan struct{}, 24) // pieces in flight, like a request window
	for i := 0; i < pieces; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			p := impl.Piece(info.Piece(i))
			data := pieceData(i, pl)
			var cw sync.WaitGroup
			for peer := 0; peer < 4; peer++ {
				cw.Add(1)
				go func(peer int) {
					defer cw.Done()
					for c := peer; c < chunks; c += 4 {
						from := int64(c) * bufBlock
						if _, err := p.WriteAt(data[from:from+bufBlock], from); err != nil {
							errs <- err
							return
						}
					}
				}(peer)
			}
			cw.Wait()
			got, err := readAll(p, pl)
			if err != nil || !bytes.Equal(got, data) {
				errs <- errors.New("hash read mismatch")
				return
			}
			if i%17 == 0 {
				// a bad piece once: dropped and downloaded again
				_ = p.MarkNotComplete()
				for c := 0; c < chunks; c++ {
					from := int64(c) * bufBlock
					if _, err := p.WriteAt(data[from:from+bufBlock], from); err != nil {
						errs <- err
						return
					}
				}
			}
			_ = p.MarkComplete()
			if got, err := readAll(p, pl); err != nil || !bytes.Equal(got, data) {
				errs <- errors.New("read after verification mismatch")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := s.Flush(ih); err != nil {
		t.Fatal(err)
	}
	var want []byte
	for i := 0; i < pieces; i++ {
		want = append(want, pieceData(i, pl)...)
	}
	got := append(fileBytes(t, base, ih, info, 0), fileBytes(t, base, ih, info, 1)...)
	if !bytes.Equal(got, want) {
		t.Fatal("wrong data on the disk")
	}
	if bits := savedBits(t, base, ih, pieces); bits != strings.Repeat("1", pieces) {
		t.Fatalf("saved state %q", bits)
	}
}

// The backlog shows verified pieces the disk has not taken yet.
func TestWriteBacklog(t *testing.T) {
	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	s, impl, ih, base := openBuffered(t, info)
	if err := os.MkdirAll(Files(base, ih, info)[0].Disk, 0o755); err != nil { // the write fails
		t.Fatal(err)
	}
	p := impl.Piece(info.Piece(0))
	writeChunks(t, p, pieceData(0, pl), []int{0, 1, 2, 3})
	if b := s.WriteBacklog(ih); b != 0 {
		t.Fatalf("unverified data is no backlog: %d", b)
	}
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if b := s.WriteBacklog(ih); b != pl {
		t.Fatalf("backlog %d, want %d", b, pl)
	}
}

// A full buffer makes the download wait for the disk, but not while a player waits for pieces:
// a waiting chunk blocks its whole connection, the pieces of the player included.
func TestPlaybackDoesNotWaitForTheDisk(t *testing.T) {
	old := WriteBufferFunc
	WriteBufferFunc = func() int64 { return 1 } // 16 MiB
	t.Cleanup(func() { WriteBufferFunc = old })
	const pl = 1 << 20
	const pieces = 60
	info := bufInfo(pl, pieces, pieces*pl)
	s, impl, ih, base := openBuffered(t, info)
	if err := os.MkdirAll(Files(base, ih, info)[0].Disk, 0o755); err != nil { // the disk "hangs"
		t.Fatal(err)
	}
	all := make([]int, pl/bufBlock)
	for i := range all {
		all[i] = i
	}
	for i := 0; i < 16; i++ { // fill the budget with verified pieces the disk does not take
		p := impl.Piece(info.Piece(i))
		writeChunks(t, p, pieceData(i, pl), all)
		_ = p.MarkComplete()
	}
	write := func(i int) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := impl.Piece(info.Piece(i)).WriteAt(pieceData(i, pl)[:bufBlock], 0)
			done <- err
		}()
		return done
	}
	waits := func(c chan error) bool {
		select {
		case err := <-c:
			if err != nil {
				t.Fatal(err)
			}
			return false
		case <-time.After(300 * time.Millisecond):
			return true
		}
	}

	background := write(20)
	if !waits(background) {
		t.Fatal("with nothing playing a full buffer must make the download wait for the disk")
	}
	s.SetUrgent(ih, 30, 34) // playback starts
	select {
	case err := <-background:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a waiting chunk must be released when playback starts")
	}
	if waits(write(31)) {
		t.Fatal("a piece a player waits for waited for the disk")
	}
	// playingBufferLimit is the limit even while playing
	for i := 32; i < 32+14; i++ {
		if waits(write(i)) {
			t.Fatalf("piece %d waited below the playing limit", i)
		}
	}
	if b := s.torrents[ih].bufferedBytes(); b > playingBufferLimit() {
		t.Fatalf("%d bytes buffered, over the playing limit", b)
	}
	s.Discard(ih)
	_ = impl.Close() // stops the writer and releases anything waiting
}

// While a stream starts the writer leaves the disk to the player; a flush still gets everything
// written at once.
func TestWriterKeepsQuietWhileAStreamStarts(t *testing.T) {
	oldPlaying, oldStarted := Playing, StreamStarted
	started := time.Now()
	Playing = func() bool { return true }
	StreamStarted = func() time.Time { return started }
	t.Cleanup(func() { Playing, StreamStarted = oldPlaying, oldStarted })

	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	s, impl, ih, base := openBuffered(t, info)
	ts := s.torrents[ih]
	ts.wb.mu.Lock()
	ts.wb.speed = 5 << 20 // a memory card
	ts.wb.mu.Unlock()
	p := impl.Piece(info.Piece(0))
	writeChunks(t, p, pieceData(0, pl), []int{0, 1, 2, 3})
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(Files(base, ih, info)[0].Disk); !os.IsNotExist(err) {
		t.Fatalf("the writer wrote while a stream was starting: %v", err)
	}
	t0 := time.Now()
	if err := s.Flush(ih); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("a flush waited %v for the quiet period", d)
	}
	if got := fileBytes(t, base, ih, info, 0); !bytes.Equal(got, pieceData(0, pl)) {
		t.Fatal("wrong data after the flush")
	}
}

// The cache setting is the budget; the extra room while playing is at most 128 MiB.
func TestBufferLimits(t *testing.T) {
	old := WriteBufferFunc
	t.Cleanup(func() { WriteBufferFunc = old })
	for _, c := range []struct{ setting, budget, playing int64 }{
		{1, 16 << 20, 32 << 20},
		{64 << 20, 64 << 20, 128 << 20},
		{256 << 20, 256 << 20, 384 << 20},
		{4 << 30, 512 << 20, 640 << 20},
	} {
		WriteBufferFunc = func() int64 { return c.setting }
		if b, p := writeBufferBudget(), playingBufferLimit(); b != c.budget || p != c.playing {
			t.Fatalf("cache %d: budget %d playing %d, want %d %d", c.setting, b, p, c.budget, c.playing)
		}
	}
}

// A disk that keeps up is not kept quiet while something plays: the background download goes on.
func TestFastDiskIsNotKeptQuiet(t *testing.T) {
	oldPlaying, oldStarted := Playing, StreamStarted
	started := time.Now()
	Playing = func() bool { return true }
	StreamStarted = func() time.Time { return started }
	t.Cleanup(func() { Playing, StreamStarted = oldPlaying, oldStarted })

	const pl = 4 * bufBlock
	info := bufInfo(pl, 1, pl)
	s, impl, ih, base := openBuffered(t, info)
	ts := s.torrents[ih]
	ts.wb.mu.Lock()
	ts.wb.speed = 500 << 20
	ts.wb.mu.Unlock()
	p := impl.Piece(info.Piece(0))
	writeChunks(t, p, pieceData(0, pl), []int{0, 1, 2, 3})
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.WriteBacklog(ih) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("a fast disk was kept quiet while a stream started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := fileBytes(t, base, ih, info, 0); !bytes.Equal(got, pieceData(0, pl)) {
		t.Fatal("wrong data")
	}
}

// A download that fills the memory has to wait for the disk: DiskWaited reports it, so that the
// download window does not take the full memory for a scarce swarm and widen.
func TestDiskWaitedWhenTheMemoryIsFull(t *testing.T) {
	old := WriteBufferFunc
	WriteBufferFunc = func() int64 { return 1 } // 16 MiB
	t.Cleanup(func() { WriteBufferFunc = old })

	const pl = 1 << 20
	const pieces = 24
	info := bufInfo(pl, pieces, 12*pl, 12*pl)
	s, impl, ih, _ := openBuffered(t, info)
	if w := s.DiskWaited(ih); !w.IsZero() {
		t.Fatalf("fresh store waited for the disk at %v", w)
	}
	// pieces that fit in the memory: no waiting
	for i := 0; i < 8; i++ {
		writeChunks(t, impl.Piece(info.Piece(i)), pieceData(i, pl), []int{0})
	}
	if w := s.DiskWaited(ih); !w.IsZero() {
		t.Fatalf("waited for the disk with room in the memory at %v", w)
	}
	// more started pieces than the memory holds: the emptiest go to the disk
	before := time.Now()
	for i := 8; i < pieces; i++ {
		writeChunks(t, impl.Piece(info.Piece(i)), pieceData(i, pl), []int{0})
	}
	if w := s.DiskWaited(ih); w.Before(before) {
		t.Fatalf("memory overflowed to the disk, DiskWaited = %v, want after %v", w, before)
	}
	if w := s.DiskWaited(metainfo.Hash{1}); !w.IsZero() {
		t.Fatalf("unknown torrent: %v", w)
	}
}

// A write that is still running after slowWrite counts as the disk holding the download up.
func TestDiskWaitedDuringASlowWrite(t *testing.T) {
	const pl = 1 << 20
	info := bufInfo(pl, 4, 2*pl, 2*pl)
	s, _, ih, _ := openBuffered(t, info)
	ts := s.torrents[ih]
	ts.wb.mu.Lock()
	ts.wb.writing = 1
	ts.wb.writingSince = time.Now().Add(-slowWrite - time.Second)
	ts.wb.mu.Unlock()
	if w := s.DiskWaited(ih); time.Since(w) > time.Second {
		t.Fatalf("slow write in progress: DiskWaited = %v", w)
	}
	ts.wb.mu.Lock()
	ts.wb.writingSince = time.Now()
	ts.wb.mu.Unlock()
	if w := s.DiskWaited(ih); !w.IsZero() {
		t.Fatalf("a write that just started: DiskWaited = %v", w)
	}
	ts.wb.mu.Lock()
	ts.wb.writing = -1
	ts.wb.mu.Unlock()
}
