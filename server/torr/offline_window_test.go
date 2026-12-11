package torr

import (
	"testing"
	"time"

	"server/torr/offline"
)

func TestNewOfflineWindowSizing(t *testing.T) {
	// 128 MiB of 1 MiB pieces -> 128 pieces in the window
	w := newOfflineWindow(offlineWindowBytes, 1<<20, 1000)
	if w.base != 128 || w.size != 128 {
		t.Fatalf("window of 1MiB pieces: base=%d size=%d, want 128", w.base, w.size)
	}
	// fewer pieces than the window: the window is capped by the piece count
	w = newOfflineWindow(offlineWindowBytes, 256<<10, 10)
	if w.base != 10 || w.size != 10 || w.total != 10 {
		t.Fatalf("small torrent: base=%d size=%d total=%d, want 10", w.base, w.size, w.total)
	}
	// no piece length known yet: the minimal window of 8 pieces is used
	w = newOfflineWindow(offlineWindowBytes, 0, 50)
	if w.base != 8 || w.size != 8 {
		t.Fatalf("unknown piece length: base=%d size=%d, want 8", w.base, w.size)
	}
}

func TestOfflineWindowProgress(t *testing.T) {
	w := newOfflineWindow(offlineWindowBytes, 1<<20, 1000) // base = 128
	t0 := time.Now()

	w.progress(10, t0) // the first report establishes the baseline
	if w.size != w.base {
		t.Fatalf("first report: size=%d, want base %d", w.size, w.base)
	}

	w.progress(10, t0.Add(time.Second)) // no new pieces: nothing changes
	if w.size != w.base {
		t.Fatalf("no progress: size=%d, want base %d", w.size, w.base)
	}

	w.progress(11, t0.Add(2*time.Second)) // a piece got verified: collapse back
	if w.size != w.base || w.lastVerified != 11 {
		t.Fatalf("new verified piece: size=%d lastVerified=%d, want size %d and 11", w.size, w.lastVerified, w.base)
	}

	// stalled longer than offlineWindowStall: the window doubles
	w.progress(11, t0.Add(2*time.Second+offlineWindowStall+time.Second))
	if w.size != 2*w.base {
		t.Fatalf("stalled: size=%d, want %d", w.size, 2*w.base)
	}

	// more stalls double it further, but never beyond the piece count
	now := t0.Add(2 * time.Second)
	for w.size < w.total {
		now = now.Add(offlineWindowStall + time.Second)
		w.progress(11, now)
	}
	if w.size != w.total {
		t.Fatalf("repeated stalls: size=%d, want %d", w.size, w.total)
	}
	now = now.Add(offlineWindowStall + time.Second)
	w.progress(11, now)
	if w.size != w.total {
		t.Fatalf("stall past the cap: size=%d, want %d", w.size, w.total)
	}

	// new progress collapses the window again
	w.progress(12, now.Add(time.Second))
	if w.size != w.base || w.lastVerified != 12 {
		t.Fatalf("progress after stall: size=%d lastVerified=%d, want size %d and 12", w.size, w.lastVerified, w.base)
	}
}

// Peers that keep delivering data hold the window: only a swarm that delivers nothing widens it
// (it used to grow to the whole torrent whenever the writes to the disk stalled).
func TestOfflineWindowDoesNotGrowWhileDataArrives(t *testing.T) {
	w := newOfflineWindow(offlineWindowBytes, 1<<20, 1000)
	t0 := time.Now()
	w.progress(10, t0)
	for i := 1; i <= 10; i++ {
		now := t0.Add(time.Duration(i) * offlineWindowStall)
		w.received(int64(i)<<20, now) // one piece worth of data per stall period
		w.progress(10, now)
	}
	if w.size != w.base {
		t.Fatalf("window grew to %d while data kept arriving, want %d", w.size, w.base)
	}
	// nothing arrives any more: the scarce swarm case widens as before
	stall := t0.Add(10*offlineWindowStall + offlineWindowStall + time.Second)
	w.received(10<<20, stall)
	w.progress(10, stall)
	if w.size != 2*w.base {
		t.Fatalf("stalled swarm: size %d, want %d", w.size, 2*w.base)
	}
}

// A piece that was started stays in the window until it is done, also when the window shrinks.
func TestKeepStartedPieces(t *testing.T) {
	previous := map[int]bool{10: false, 11: false, 12: true, 40: false, 41: false}
	want := map[int]bool{10: false, 11: false}
	started := map[int]bool{12: true, 41: true}
	keepStartedPieces(previous, want, func(i int) bool { return started[i] })
	if len(want) != 4 {
		t.Fatalf("window %v", want)
	}
	for _, i := range []int{10, 11, 12, 41} {
		if _, ok := want[i]; !ok {
			t.Fatalf("piece %d missing from %v", i, want)
		}
	}
	if _, ok := want[40]; ok {
		t.Fatal("a piece that was not started is dropped")
	}
	if want[12] {
		t.Fatal("a kept piece is not in the playback lead any more: normal priority")
	}
}

// The window fits in the write buffer: unfinished pieces stay in memory.
func TestOfflineWindowFitsTheWriteBuffer(t *testing.T) {
	if got := offlineWindowLimit(); got > offline.WriteBufferBudget() {
		t.Fatalf("window of %d bytes does not fit the write buffer of %d", got, offline.WriteBufferBudget())
	}
	w := newOfflineWindow(48<<20, 2<<20, 12643)
	if w.base != 24 {
		t.Fatalf("48 MiB of 2 MiB pieces: base=%d, want 24", w.base)
	}
}

// A window bounded by the write buffer still jumps as far as the full-size window on a stall:
// a scarce peer may have only pieces far ahead.
func TestSmallWindowGrowsLikeTheFullOneOnStall(t *testing.T) {
	w := newOfflineWindow(48<<20, 1<<20, 288) // base 48, full-size window 128
	t0 := time.Now()
	w.progress(0, t0)
	w.progress(0, t0.Add(offlineWindowStall+time.Second))
	if w.size != 256 {
		t.Fatalf("first stall: size=%d, want 256 (twice the full-size window)", w.size)
	}
	w.progress(0, t0.Add(2*offlineWindowStall+2*time.Second))
	if w.size != 288 {
		t.Fatalf("second stall: size=%d, want the whole torrent", w.size)
	}
	w.progress(1, t0.Add(2*offlineWindowStall+3*time.Second))
	if w.size != 48 {
		t.Fatalf("after progress: size=%d, want the base 48", w.size)
	}
}

// While the disk holds the download up the window keeps its size: the pieces stop completing
// because the memory for them is full, and a wider window would scatter the writes over the card.
func TestOfflineWindowDoesNotGrowWhileTheDiskIsBehind(t *testing.T) {
	w := newOfflineWindow(offlineWindowBytes, 1<<20, 1000)
	t0 := time.Now()
	w.progress(10, t0)
	for i := 1; i <= 10; i++ {
		now := t0.Add(time.Duration(i) * offlineWindowStall)
		w.diskWaited(now.Add(-time.Second), now) // the disk made the download wait just now
		w.progress(10, now)
	}
	if w.size != w.base {
		t.Fatalf("window grew to %d while the disk was behind, want %d", w.size, w.base)
	}
	// the disk has kept up for a whole stall period and still nothing completes: a scarce swarm
	last := t0.Add(10 * offlineWindowStall)
	stall := last.Add(offlineWindowStall + time.Second)
	w.diskWaited(last.Add(-time.Second), stall)
	w.progress(10, stall)
	if w.size <= w.base {
		t.Fatalf("stalled swarm with an idle disk: size %d, want it widened", w.size)
	}
	// never waited at all
	w = newOfflineWindow(offlineWindowBytes, 1<<20, 1000)
	w.progress(10, t0)
	w.diskWaited(time.Time{}, t0.Add(offlineWindowStall+time.Second))
	w.progress(10, t0.Add(offlineWindowStall+time.Second))
	if w.size <= w.base {
		t.Fatalf("no disk wait: size %d, want it widened", w.size)
	}
}
