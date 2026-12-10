package torr

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
)

const (
	offlinePlaybackLowWater = 4 << 20
	offlinePlaybackHighWater = 12 << 20
	offlinePlaybackLookahead = 64 << 20
	offlinePlaybackLinger = 30 * time.Second
	offlinePlaybackStall = 5 * time.Second
)

// offlinePlayback tracks live HTTP reads and the last useful playback position.
// The offline worker owns the actual BitTorrent priorities.
type offlinePlayback struct {
	mu      sync.Mutex
	readers map[*offlinePlaybackReader]*offlinePlaybackDemand
	focus   *offlinePlaybackReader
	recent  offlinePieceRange
	until   time.Time
	changed chan struct{}
}

type offlinePieceRange struct {
	first, end int // end is exclusive
}

type offlinePlaybackDemand struct {
	ahead                       offlinePieceRange
	lowEnd, highEnd             int
	waitingPiece                int
	missingBytes                int64
	progressAt                  time.Time
}

// active reports whether something of the torrent is being played.
func (p *offlinePlayback) active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.readers) > 0
}

func (p *offlinePlayback) notify() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// priority reports whether any player needs exclusive bandwidth and which
// interval to fill ahead of the most recently opened read. A stuck interval
// retains its reader priority but lets the background use otherwise idle peers.
func (p *offlinePlayback) priority(yielded bool, missing func(first, end int) (int, int64)) (bool, offlinePieceRange) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	buffering := false
	for _, demand := range p.readers {
		end := demand.lowEnd
		if yielded {
			end = demand.highEnd
		}
		if demand.ahead.first >= end {
			continue
		}
		piece, bytes := missing(demand.ahead.first, end)
		if piece < 0 {
			demand.progressAt = time.Time{}
			continue
		}
		if demand.progressAt.IsZero() || demand.waitingPiece != piece || bytes < demand.missingBytes {
			demand.progressAt = now
		}
		demand.waitingPiece = piece
		demand.missingBytes = bytes
		buffering = buffering || now.Sub(demand.progressAt) < offlinePlaybackStall
	}
	if p.focus != nil {
		return buffering, p.readers[p.focus].ahead
	}
	if now.Before(p.until) {
		return buffering, p.recent
	}
	return buffering, offlinePieceRange{}
}

// offlinePlaybackReader delays opening the BitTorrent reader until ServeContent
// starts reading. Its size checks and seeks alone don't request any pieces.
type offlinePlaybackReader struct {
	ctx       context.Context
	playback  *offlinePlayback
	file      *torrent.File
	reader    torrent.Reader
	position  int64
	consumed  int64
	seek      bool
	lastAhead offlinePieceRange
	lowEnd, highEnd int
}

func (r *offlinePlaybackReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if r.position >= r.file.Length() {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	pieceLength := r.file.Torrent().Info().PieceLength
	from := r.file.Offset() + r.position
	remaining := r.file.Length() - r.position
	lowEnd := int((from+min(int64(offlinePlaybackLowWater), remaining)-1)/pieceLength) + 1
	highEnd := int((from+min(int64(offlinePlaybackHighWater), remaining)-1)/pieceLength) + 1
	ahead := offlinePieceRange{
		first: int(from / pieceLength),
		end:   int((from+min(int64(offlinePlaybackLookahead), remaining)-1)/pieceLength) + 1,
	}
	if r.reader == nil {
		r.reader = r.file.NewReader()
		r.reader.SetResponsive()
		r.seek = true
	}

	moved := r.seek
	if moved {
		if _, err := r.reader.Seek(r.position, io.SeekStart); err != nil {
			return 0, err
		}
		r.reader.SetReadahead(offlineStreamReadahead)
		r.seek = false
	}

	if moved || r.lastAhead != ahead || r.lowEnd != lowEnd || r.highEnd != highEnd {
		r.lastAhead, r.lowEnd, r.highEnd = ahead, lowEnd, highEnd
		p := r.playback
		p.mu.Lock()
		demand := p.readers[r]
		demand.ahead, demand.lowEnd, demand.highEnd = ahead, lowEnd, highEnd
		if moved {
			p.focus = r
			demand.progressAt = time.Time{}
		}
		p.mu.Unlock()
		p.notify()
	}

	n, err := r.reader.ReadContext(r.ctx, buf)
	r.position += int64(n)
	r.consumed += int64(n)
	return n, err
}

func (r *offlinePlaybackReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.position
	case io.SeekEnd:
		offset += r.file.Length()
	default:
		return 0, fmt.Errorf("invalid seek whence %d", whence)
	}
	if offset < 0 {
		return 0, fmt.Errorf("negative seek position %d", offset)
	}
	r.position = offset
	r.seek = true
	return offset, nil
}

func (r *offlinePlaybackReader) close() {
	if r.reader != nil {
		_ = r.reader.Close()
		r.file.Torrent().RefreshPrioritizedRequests()
	}
	p := r.playback
	p.mu.Lock()
	demand := p.readers[r]
	delete(p.readers, r)
	if p.focus == r {
		p.focus = nil
		for other, pending := range p.readers {
			if pending.ahead.first < pending.ahead.end {
				p.focus = other
				break
			}
		}
		// A paused player may close its HTTP connection. Keep a short
		// priority lead for a real read, and ignore tiny metadata probes.
		if p.focus == nil && r.consumed >= 1<<20 {
			p.recent = demand.ahead
			p.until = time.Now().Add(offlinePlaybackLinger)
		}
	}
	p.mu.Unlock()
	p.notify()
}

