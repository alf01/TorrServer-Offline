package torr

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"server/log"
	sets "server/settings"
	"server/torr/offline"
	"server/torr/state"
)

// Moving segments into their files (see server/torr/offline/disklayout.go).
//
// One background worker moves the verified segments of downloading and finished offline
// torrents into their files, one segment at a time, holding the transition lock of the
// torrent only for that one segment: a pause, a removal or the rotation wait at most for one
// segment copy. Memory cards serve a stream and a download badly while they are written to, so
// nothing is moved while any stream runs or an offline download receives data, nor for
// offlineMergeIdle after; a stream or data that arrives in the middle of a copy stops it within
// one block, the segment stays where it was.

func init() {
	offline.Playing = func() bool { return atomic.LoadInt32(&activeStreams) > 0 }
	offline.StreamStarted = func() time.Time { return time.Unix(0, lastStreamStart.Load()) }
	offline.ModeFunc = func() offline.Mode {
		if b := sets.BTsets; b != nil && b.OfflineStorageMode == sets.OfflineStorageSegments {
			return offline.ModeSegments
		}
		return offline.ModeFiles
	}
	// Offline torrents do not use the memory cache; its size bounds their write buffer instead.
	offline.WriteBufferFunc = func() int64 {
		if b := sets.BTsets; b != nil && b.CacheSize > 0 {
			return b.CacheSize
		}
		return 64 << 20
	}
}

const (
	offlineMergeIdle  = 30 * time.Second
	offlineMergeTick  = 5 * time.Second
	offlineMergeSpare = 64 << 20 // free space kept on top of one segment while copying
)

var (
	offlineMergeOnce sync.Once
	offlineMergeKick = make(chan struct{}, 1)
	// lastStreamActivity is the unix time (ns) a stream was last seen running.
	lastStreamActivity atomic.Int64
	// lastStreamStart is the unix time (ns) the last stream request started.
	lastStreamStart atomic.Int64
	// lastDownloadActivity is the unix time (ns) an offline download last received data.
	lastDownloadActivity atomic.Int64
	// offlineSegmented caches the bytes a torrent keeps in segments, for the status of torrents
	// whose layout is not open; the worker refreshes it.
	offlineSegmented sync.Map // metainfo.Hash -> int64
	lastMergeErrLog  atomic.Int64
)

func noteStreamActivity() { lastStreamActivity.Store(time.Now().UnixNano()) }

// noteStreamStart marks a new stream request (a start or a seek): the write buffer keeps the
// disk quiet for a while so that the player gets its data from it fast.
func noteStreamStart() {
	lastStreamStart.Store(time.Now().UnixNano())
	noteStreamActivity()
}

func noteDownloadActivity() { lastDownloadActivity.Store(time.Now().UnixNano()) }

// streamsBusy reports whether a stream runs or ran within offlineMergeIdle.
func streamsBusy() bool {
	if atomic.LoadInt32(&activeStreams) > 0 {
		noteStreamActivity()
		return true
	}
	return time.Since(time.Unix(0, lastStreamActivity.Load())) < offlineMergeIdle
}

// mergeMustWait reports whether the disk is needed for something the user waits for: a stream,
// or an offline download that received data within offlineMergeIdle. Moving segments is the
// least urgent disk work there is (the data reads fine from the segments): on a memory card it
// used to take the card away from a running download, which then crawled.
func mergeMustWait() bool {
	return streamsBusy() || time.Since(time.Unix(0, lastDownloadActivity.Load())) < offlineMergeIdle
}

func kickOfflineMerge() {
	select {
	case offlineMergeKick <- struct{}{}:
	default:
	}
}

func startOfflineMerger() {
	offlineMergeOnce.Do(func() { go offlineMergeLoop() })
}

func offlineMergeLoop() {
	tick := time.NewTicker(offlineMergeTick)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-offlineMergeKick:
		}
		runOfflineMerges()
	}
}

func runOfflineMerges() {
	if bts == nil || !sets.IsDBOpen() || mergeMustWait() {
		return
	}
	for hash, db := range ListTorrentsDB() {
		st := db.OfflineState()
		if st != state.OfflineReady && st != state.OfflineDownloading {
			continue
		}
		dir := db.offlineBase()
		if !offline.HasSegments(dir, hash) {
			offlineSegmented.Delete(hash)
			continue
		}
		if db.TorrentSpec == nil || len(db.TorrentSpec.InfoBytes) == 0 {
			continue
		}
		info, err := offline.LoadInfo(db.TorrentSpec.InfoBytes)
		if err != nil {
			continue
		}
		mergeOfflineTorrent(hash, dir, info)
	}
}

// mergeOfflineTorrent moves the segments of one torrent that can be moved now.
func mergeOfflineTorrent(hash metainfo.Hash, dir string, info *metainfo.Info) {
	l := offline.OpenLayout(dir, hash, info)
	defer func() {
		offlineSegmented.Store(hash, l.SegmentedBytes())
		l.Release()
	}()
	for offline.ModeFunc() == offline.ModeFiles && !mergeMustWait() {
		if free, err := offline.FreeSpace(dir); err == nil && free < offline.SegmentSize+offlineMergeSpare {
			logMergeError(hash, errors.New("not enough free space to move a segment into its file"))
			return
		}
		moved, err := mergeOneSegment(hash, l)
		if err != nil {
			if !errors.Is(err, offline.ErrMergeStopped) {
				logMergeError(hash, err)
			}
			return
		}
		if !moved {
			return
		}
	}
}

func mergeOneSegment(hash metainfo.Hash, l *offline.Layout) (bool, error) {
	unlock, ok := tryLockOfflineTransition(hash)
	if !ok {
		return false, nil // in the middle of a pause, removal or rotation: next time
	}
	defer unlock()
	db := GetTorrentDB(hash)
	if db == nil {
		return false, nil
	}
	var complete func(off, length int64) bool
	switch db.OfflineState() {
	case state.OfflineReady:
		complete = func(off, length int64) bool { return true }
	case state.OfflineDownloading:
		live := bts.GetTorrent(hash)
		if live == nil || live.offStore == nil {
			return false, nil
		}
		off := live.offStore
		complete = func(o, n int64) bool { return off.RangeComplete(hash, o, n) }
	default:
		return false, nil
	}
	return l.MergeNext(complete, mergeMustWait)
}

func logMergeError(hash metainfo.Hash, err error) {
	now := time.Now().Unix()
	if last := lastMergeErrLog.Load(); now-last < 60 || !lastMergeErrLog.CompareAndSwap(last, now) {
		return
	}
	log.TLogln("offline: cannot move a segment into its file", hash.HexString(), err)
}

// offlineSegmentedBytes is the size of the data a torrent still keeps in segments.
func offlineSegmentedBytes(hash metainfo.Hash, dir string) int64 {
	if !offline.HasSegments(dir, hash) {
		return 0
	}
	if v, ok := offlineSegmented.Load(hash); ok {
		return v.(int64)
	}
	return -1 // not counted yet
}

// recheckInterruptedOfflineMerge verifies the pieces of a finished torrent whose segment move
// was interrupted by a crash. Damaged pieces are downloaded again: the torrent goes back to
// downloading. It returns true when that happened.
func recheckInterruptedOfflineMerge(db *Torrent, hash metainfo.Hash, info *metainfo.Info) bool {
	bad, err := offline.RecheckInterruptedMerge(db.offlineBase(), hash, info)
	if err != nil {
		log.TLogln("offline: cannot mark damaged pieces", hash.HexString(), err)
	}
	if len(bad) == 0 {
		return false
	}
	log.TLogln("offline: an interrupted segment move damaged", len(bad), "pieces, downloading them again", hash.HexString())
	unlock := lockOfflineTransition(hash)
	if db.OfflineState() != state.OfflineReady {
		unlock()
		return true
	}
	db.setOfflineState(state.OfflineDownloading)
	AddTorrentDB(db)
	unlock()
	if _, err := startOffline(db); err != nil {
		log.TLogln("offline: cannot resume", hash.HexString(), err)
	}
	return true
}
