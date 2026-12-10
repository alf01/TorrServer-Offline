package offline

import (
	"io"
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"server/log"
)

// The write buffer keeps the chunks of a piece in memory until the piece is verified; a
// background writer then puts the whole piece on the disk in one write, lowest piece first.
//
// Peers deliver 16 KiB chunks of dozens of pieces at once. Written as they arrive, that is a
// stream of small writes scattered over the files, and every piece is read back from the disk to
// be hashed. A memory card handles that pattern an order of magnitude slower than whole pieces
// written in order (measured on a TV box: 1.2 MB/s written plus 1.1 MB/s of hash reads with the
// card busy 100% of the time, against 11 MB/s for 2 MiB writes in order), and the reads of the
// player wait behind those writes. With the buffer a piece is hashed from memory, a piece that
// fails its hash never reaches the disk, and the disk sees one write per verified piece.
//
// The saved state never vouches for a piece that is only in memory (see saveCompletion): a
// crash loses at most the buffered pieces, which are downloaded again.

const bufBlock = 16 << 10 // the chunk size of the client

// WriteBufferFunc returns the memory a torrent may use for pieces that are not on the disk yet;
// the server binds it to the cache size, which offline torrents do not use otherwise.
var WriteBufferFunc = func() int64 { return 64 << 20 }

// WriteBufferBudget is the memory a torrent may use for pieces that are not on the disk yet.
func WriteBufferBudget() int64 { return writeBufferBudget() }

func writeBufferBudget() int64 {
	return min(max(WriteBufferFunc(), 16<<20), 512<<20)
}

type pieceBuf struct {
	data   []byte
	have   []bool // per bufBlock
	filled int    // blocks present
	queued bool   // verified, waiting for the writer
}

func (pb *pieceBuf) full() bool { return pb.filled == len(pb.have) }

type writeBuffer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	bufs    map[int]*pieceBuf
	direct  map[int]bool // pieces written straight to the disk (spilled or unaligned writes)
	bytes   int64        // memory held by bufs and by pieces being spilled
	writing int          // piece the writer is putting on the disk, -1 when idle
	err     error        // the last write of the writer failed (cleared by a successful one)
	kick    chan struct{}
	done    chan struct{} // closed when the writer has exited
	stopped bool
	// urgent is the piece range [urgentFirst, urgentEnd) a player waits for. While it is not empty
	// chunks are taken into memory even over the budget (up to twice it), and those pieces are
	// spilled to the disk last: a stream never waits for a slow disk.
	urgentFirst, urgentEnd int
}

func (wb *writeBuffer) init() {
	wb.cond = sync.NewCond(&wb.mu)
	wb.bufs = make(map[int]*pieceBuf)
	wb.direct = make(map[int]bool)
	wb.writing = -1
	wb.kick = make(chan struct{}, 1)
	wb.done = make(chan struct{})
}

func (wb *writeBuffer) wake() {
	select {
	case wb.kick <- struct{}{}:
	default:
	}
}

func (ts *torrentStore) pieceSize(idx int) int64 {
	off := int64(idx) * ts.pieceLen
	return max(min(ts.pieceLen, ts.total-off), 0)
}

// writePiece stores a chunk of piece idx at offset off inside the piece.
func (ts *torrentStore) writePiece(idx int, b []byte, off int64) (int, error) {
	if ts.closed.Load() {
		return 0, errClosed
	}
	size := ts.pieceSize(idx)
	global := int64(idx)*ts.pieceLen + off
	aligned := off%bufBlock == 0 && (int64(len(b))%bufBlock == 0 || off+int64(len(b)) == size)
	wb := &ts.wb
	wb.mu.Lock()
	for {
		if wb.stopped {
			wb.mu.Unlock()
			return ts.writeAt(b, global)
		}
		if wb.direct[idx] || !aligned || size <= 0 || off+int64(len(b)) > size {
			if pb := wb.bufs[idx]; pb != nil {
				ts.spillLocked(idx, pb) // releases and retakes wb.mu
				continue
			}
			wb.direct[idx] = true
			wb.mu.Unlock()
			return ts.writeAt(b, global)
		}
		if pb := wb.bufs[idx]; pb != nil {
			if pb.queued {
				// already verified and possibly being written by the writer: nothing to add
				wb.mu.Unlock()
				return len(b), nil
			}
			copy(pb.data[off:], b)
			first := int(off / bufBlock)
			last := int((off + int64(len(b)) - 1) / bufBlock)
			for i := first; i <= last; i++ {
				if !pb.have[i] {
					pb.have[i] = true
					pb.filled++
				}
			}
			wb.mu.Unlock()
			return len(b), nil
		}
		// While a player waits for pieces, nothing waits for the disk up to twice the budget: a
		// chunk that waits blocks the whole connection it came from, and the pieces of the player
		// arrive on the same connections (the background download stops requesting meanwhile, so
		// little more than the pieces already started can come).
		playing := wb.urgentEnd > wb.urgentFirst
		if wb.bytes+size <= writeBufferBudget() || wb.bytes == 0 || (playing && wb.bytes+size <= 2*writeBufferBudget()) {
			wb.bufs[idx] = &pieceBuf{
				data: make([]byte, size),
				have: make([]bool, (size+bufBlock-1)/bufBlock),
			}
			wb.bytes += size
			continue
		}
		// Over budget. Verified pieces free their memory once the writer has stored them: wait
		// for that, the download then simply runs at the speed of the disk. Otherwise the memory
		// is held by unfinished pieces: put the emptiest one on the disk and write it directly.
		if wb.anyQueuedLocked() {
			wb.cond.Wait()
			continue
		}
		victim, vb := wb.emptiestLocked(idx)
		if vb == nil {
			wb.direct[idx] = true
			continue
		}
		ts.spillLocked(victim, vb)
	}
}

func (wb *writeBuffer) anyQueuedLocked() bool {
	for _, pb := range wb.bufs {
		if pb.queued {
			return true
		}
	}
	return false
}

func (wb *writeBuffer) emptiestLocked(except int) (int, *pieceBuf) {
	victim, vb := -1, (*pieceBuf)(nil)
	victimUrgent := false
	for i, pb := range wb.bufs {
		if i == except || pb.queued {
			continue
		}
		urgent := i >= wb.urgentFirst && i < wb.urgentEnd
		if vb != nil && urgent != victimUrgent {
			if urgent {
				continue // pieces a player waits for are spilled last
			}
			victim, vb, victimUrgent = i, pb, urgent
			continue
		}
		if vb == nil || pb.filled < vb.filled || (pb.filled == vb.filled && i > victim) {
			victimUrgent = urgent
			victim, vb = i, pb
		}
	}
	return victim, vb
}

// spillLocked moves an unfinished piece from memory to the disk; later chunks of it are written
// directly. It is called with wb.mu held, releases it for the disk I/O and retakes it. The piece
// is marked direct before the lock is released, so concurrent chunks go to the disk as well; the
// client hashes a piece only after every WriteAt that touched it has returned, this one included.
func (ts *torrentStore) spillLocked(idx int, pb *pieceBuf) {
	wb := &ts.wb
	delete(wb.bufs, idx)
	wb.direct[idx] = true
	wb.mu.Unlock()
	if err := ts.writeRuns(idx, pb); err != nil {
		log.TLogln("offline: cannot write piece", idx, "of", ts.hash.HexString(), err)
	}
	wb.mu.Lock()
	wb.bytes -= int64(len(pb.data))
	wb.cond.Broadcast()
}

// writeRuns writes the blocks present in pb, coalesced into runs.
func (ts *torrentStore) writeRuns(idx int, pb *pieceBuf) error {
	base := int64(idx) * ts.pieceLen
	for i := 0; i < len(pb.have); {
		if !pb.have[i] {
			i++
			continue
		}
		j := i
		for j < len(pb.have) && pb.have[j] {
			j++
		}
		from := int64(i) * bufBlock
		to := min(int64(j)*bufBlock, int64(len(pb.data)))
		if _, err := ts.writeAt(pb.data[from:to], base+from); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// readPiece reads from piece idx at offset off inside the piece. Data of a buffered piece is
// served from memory; a range that is not there reads as EOF, exactly like a missing file.
func (ts *torrentStore) readPiece(idx int, b []byte, off int64) (int, error) {
	wb := &ts.wb
	wb.mu.Lock()
	if pb := wb.bufs[idx]; pb != nil {
		if off >= int64(len(pb.data)) {
			wb.mu.Unlock()
			return 0, io.EOF
		}
		n := 0
		for n < len(b) && off+int64(n) < int64(len(pb.data)) {
			pos := off + int64(n)
			blk := int(pos / bufBlock)
			if !pb.have[blk] {
				break
			}
			end := min(int64(blk+1)*bufBlock, int64(len(pb.data)))
			n += copy(b[n:], pb.data[pos:end])
		}
		wb.mu.Unlock()
		if n < len(b) {
			return n, io.EOF
		}
		return n, nil
	}
	wb.mu.Unlock()
	return ts.readAt(b, int64(idx)*ts.pieceLen+off)
}

// pieceVerified hands a buffered piece to the writer. It reports whether the piece is only in
// memory for now.
func (ts *torrentStore) pieceVerified(idx int) bool {
	wb := &ts.wb
	wb.mu.Lock()
	defer wb.mu.Unlock()
	delete(wb.direct, idx)
	pb := wb.bufs[idx]
	if pb == nil || wb.stopped {
		return false
	}
	pb.queued = true
	wb.wake()
	return true
}

// pieceFailed drops the buffered data of a piece that failed its hash (or turned out missing).
func (ts *torrentStore) pieceFailed(idx int) {
	wb := &ts.wb
	wb.mu.Lock()
	delete(wb.direct, idx)
	if pb := wb.bufs[idx]; pb != nil && wb.writing != idx {
		delete(wb.bufs, idx)
		wb.bytes -= int64(len(pb.data))
		wb.cond.Broadcast()
	} else if pb != nil {
		pb.queued = false // the writer drops it when done
	}
	wb.mu.Unlock()
}

// writerLoop stores verified pieces, lowest index first, so that the files grow in order.
func (ts *torrentStore) writerLoop() {
	wb := &ts.wb
	defer close(wb.done)
	var failedAt time.Time
	for {
		wb.mu.Lock()
		idx, pb := -1, (*pieceBuf)(nil)
		for i, b := range wb.bufs {
			if b.queued && (idx < 0 || i < idx) {
				idx, pb = i, b
			}
		}
		if pb == nil {
			if wb.stopped {
				wb.mu.Unlock()
				return
			}
			wb.cond.Broadcast() // drain waiters: nothing is queued
			wb.mu.Unlock()
			<-wb.kick
			continue
		}
		wb.writing = idx
		wb.mu.Unlock()

		err := ts.writeRuns(idx, pb)

		wb.mu.Lock()
		wb.writing = -1
		wb.err = err
		stopping := false
		select {
		case <-ts.stop:
			stopping = true
		default:
		}
		if err != nil && pb.queued && !wb.stopped && !stopping {
			wb.cond.Broadcast() // a drain waiting for this piece gives up (see drain)
			wb.mu.Unlock()
			if time.Since(failedAt) > 30*time.Second {
				failedAt = time.Now()
				log.TLogln("offline: cannot write piece", idx, "of", ts.hash.HexString(), err)
			}
			select { // retry later; the piece stays in memory and in the queue
			case <-time.After(time.Second):
			case <-ts.stop:
			}
			continue
		}
		if err != nil {
			// closing: the piece is dropped, the saved state never claimed it
			log.TLogln("offline: dropping piece", idx, "of", ts.hash.HexString(), "that could not be written:", err)
		}
		if wb.bufs[idx] == pb {
			delete(wb.bufs, idx)
			wb.bytes -= int64(len(pb.data))
		}
		wb.cond.Broadcast()
		wb.mu.Unlock()
		if err == nil {
			ts.pieceWritten(idx)
		}
	}
}

// drain waits until every verified piece is on the disk. It gives up when a write fails (the
// writer keeps retrying in the background) and then returns that error.
func (ts *torrentStore) drain() error {
	wb := &ts.wb
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.err = nil
	for wb.anyQueuedLocked() && !wb.stopped {
		if wb.err != nil {
			return wb.err
		}
		wb.wake()
		wb.cond.Wait()
	}
	return nil
}

// stopWriter makes the writer store what is queued and exit; unfinished pieces are dropped
// (the client downloads them again). With discard nothing more is written.
func (ts *torrentStore) stopWriter(discard bool) {
	wb := &ts.wb
	if !discard {
		_ = ts.drain() // a failing disk: what is still queued is dropped below
	}
	wb.mu.Lock()
	wb.stopped = true
	{
		for i, pb := range wb.bufs {
			if wb.writing != i {
				delete(wb.bufs, i)
				wb.bytes -= int64(len(pb.data))
			}
			pb.queued = false
		}
	}
	wb.cond.Broadcast()
	wb.wake()
	wb.mu.Unlock()
	<-wb.done
}

// BufferedBytes is the memory held by pieces that are not on the disk yet.
func (ts *torrentStore) bufferedBytes() int64 {
	ts.wb.mu.Lock()
	defer ts.wb.mu.Unlock()
	return ts.wb.bytes
}

// queuedBytes is the size of the verified pieces waiting for the writer.
func (ts *torrentStore) queuedBytes() int64 {
	ts.wb.mu.Lock()
	defer ts.wb.mu.Unlock()
	var n int64
	for _, pb := range ts.wb.bufs {
		if pb.queued {
			n += int64(len(pb.data))
		}
	}
	return n
}

// WriteBacklog is the size of the verified pieces of an open torrent that are not on the disk
// yet: it grows when the disk is slower than the download.
func (s *Storage) WriteBacklog(ih metainfo.Hash) int64 {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return 0
	}
	return ts.queuedBytes()
}

// SetUrgent tells the store of an open torrent which pieces a player waits for (end exclusive;
// an empty range when nothing plays).
func (s *Storage) SetUrgent(ih metainfo.Hash, first, end int) {
	s.mu.Lock()
	ts := s.torrents[ih]
	s.mu.Unlock()
	if ts == nil {
		return
	}
	ts.wb.mu.Lock()
	ts.wb.urgentFirst, ts.wb.urgentEnd = first, end
	ts.wb.cond.Broadcast() // a chunk of a piece that just became urgent may be waiting
	ts.wb.mu.Unlock()
}
