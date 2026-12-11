package torr

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/dms/dlna"
	"github.com/anacrolix/missinggo/v2/httptoo"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"server/log"
	mt "server/mimetype"
	sets "server/settings"
	"server/torr/offline"
	"server/torr/state"
	utils2 "server/utils"
)

// OnOfflineReady is called (in its own goroutine) when an offline torrent has
// been downloaded completely. Notification channels (Telegram bot, webhook...)
// can subscribe by assigning it.
var OnOfflineReady func(hash, title string)

// offlineBaseDir is the directory where torrents switched to offline mode from now on are stored
// (setting OfflineSavePath; a relative path is relative to the config directory).
func offlineBaseDir() string {
	p := strings.TrimSpace(sets.BTsets.OfflineSavePath)
	if p == "" {
		return filepath.Join(sets.Path, "offline")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(sets.Path, p)
	}
	return filepath.Clean(p)
}

// offlineDirRaw is the directory stored for this torrent ("" = not set).
func (t *Torrent) offlineDirRaw() string {
	t.muOffline.RLock()
	defer t.muOffline.RUnlock()
	return t.offlineDir
}

func (t *Torrent) setOfflineDir(dir string) {
	t.muOffline.Lock()
	t.offlineDir = dir
	t.muOffline.Unlock()
}

// offlineBase is the directory holding the offline data of this torrent.
func (t *Torrent) offlineBase() string {
	if d := t.offlineDirRaw(); d != "" {
		return d
	}
	return offlineBaseDir()
}

// offlineDirOf finds the offline directory of a torrent by hash.
func offlineDirOf(hash metainfo.Hash) string {
	if db := GetTorrentDB(hash); db != nil {
		return db.offlineBase()
	}
	if bts != nil {
		if live := bts.GetTorrent(hash); live != nil {
			return live.offlineBase()
		}
	}
	return offlineBaseDir()
}

// checkOfflineDir creates the directory and makes sure it is writable.
func checkOfflineDir(dir string) error {
	// 0o755/0o644 instead of the world-writable 0o777/0o666: on a
	// multi-user machine the offline copies must not be writable (or even
	// listable) by everyone (review remark N-4)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("offline directory %q is not usable: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return fmt.Errorf("offline directory %q is not writable: %w", dir, err)
	}
	name := f.Name()
	f.Close()
	_ = os.Remove(name)
	return nil
}

// offlineSpaceMargin is the extra room required on top of the remaining
// torrent size: the sidecar state, filesystem overhead, and the database and
// logs the server keeps writing while the download runs.
const offlineSpaceMargin = 32 << 20

// offlineMinFreeFloor is the free space offline downloads always leave on their disk, even
// with no reserve set (OfflineMinFreeSpace): a full disk stops everything else on it.
const offlineMinFreeFloor = 5 << 30

// checkOfflineSpace refuses to start (or resume) an offline download when the
// filesystem that hosts dir cannot visibly hold the data still missing. It is
// a preflight check, not a guarantee: if the free space cannot be determined
// (exotic mount, restricted permissions), the download is not blocked, and a
// disk that fills up mid-download is still handled as an ordinary write error.
func checkOfflineSpace(dir string, remaining int64) error {
	if remaining <= 0 {
		return nil
	}
	free, err := offline.FreeSpace(dir)
	if err != nil {
		log.TLogln("offline: cannot determine the free space on", dir, err)
		return nil
	}
	need := remaining + offlineSpaceMargin
	if free >= need {
		return nil
	}
	return fmt.Errorf("not enough disk space for the offline download: need %s, available %s (%s)", bytesHuman(need), bytesHuman(free), dir)
}

// bytesHuman formats a byte count for the error messages (1.3 GiB etc.).
func bytesHuman(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// offlineErrors keeps the reason why a download was stopped by the server (for
// example the disk turned out to be too small once the metadata arrived); the
// status reports it as offline_error. Kept per hash, so it survives the
// closing of the live torrent.
var offlineErrors sync.Map // metainfo.Hash -> string

func setOfflineError(hash metainfo.Hash, msg string) { offlineErrors.Store(hash, msg) }
func clearOfflineError(hash metainfo.Hash)           { offlineErrors.Delete(hash) }
func offlineErrorOf(hash metainfo.Hash) string {
	if v, ok := offlineErrors.Load(hash); ok {
		return v.(string)
	}
	return ""
}

// recheckOfflineSpace repeats the free space check once the metadata is known:
// a torrent added from a magnet link has no size when it is switched to the
// offline mode, so the check in EnableOffline could not run.
func (t *Torrent) recheckOfflineSpace(gt *torrent.Torrent) error {
	var verified int64
	if t.offStore != nil {
		if _, _, b, ok := t.offStore.Stats(t.Hash()); ok {
			verified = b
		}
	}
	// the quotas (and the rotation) apply as soon as the size is known
	unlockQuota := lockOfflineQuota()
	defer unlockQuota()
	dir := t.offlineBase()
	return ensureOfflineRoom(offlineRoom{self: t.Hash(), dir: dir,
		total: gt.Length(), remaining: gt.Length() - verified,
		allocated: offline.AllocatedBytes(dir, t.Hash(), gt.Info())})
}

// offlineTotalLength returns the full payload size of the torrent, 0 when the
// metadata is not available (yet).
func offlineTotalLength(db *Torrent) int64 {
	if db == nil || db.TorrentSpec == nil || len(db.TorrentSpec.InfoBytes) == 0 {
		return 0
	}
	info, err := offline.LoadInfo(db.TorrentSpec.InfoBytes)
	if err != nil {
		return 0
	}
	return info.TotalLength()
}

// offlineVerifiedBytes is the verified download progress saved on disk.
func offlineVerifiedBytes(dir string, hash metainfo.Hash, info *metainfo.Info) int64 {
	total := info.TotalLength()
	if verified, ok := offline.SidecarProgress(dir, hash, info.PieceLength, info.NumPieces(), total); ok {
		return min(verified, total)
	}
	return 0
}

// offlineRemainingBytes measures unverified progress independently of disk allocation.
func offlineRemainingBytes(db *Torrent, hash metainfo.Hash) int64 {
	if db == nil || db.TorrentSpec == nil || len(db.TorrentSpec.InfoBytes) == 0 {
		return 0
	}
	info, err := offline.LoadInfo(db.TorrentSpec.InfoBytes)
	if err != nil {
		return 0
	}
	return info.TotalLength() - offlineVerifiedBytes(db.offlineBase(), hash, info)
}

// OfflineState returns "", state.OfflineDownloading or state.OfflineReady.
func (t *Torrent) OfflineState() string {
	t.muOffline.RLock()
	defer t.muOffline.RUnlock()
	return t.offlineState
}

func (t *Torrent) setOfflineState(s string) {
	t.muOffline.Lock()
	t.offlineState = s
	t.muOffline.Unlock()
}

// OfflineReady reports whether the torrent is fully stored on disk and is served from there.
func (t *Torrent) OfflineReady() bool {
	return t.OfflineState() == state.OfflineReady
}

// FileCount returns the number of files of the torrent. Unlike len(Files()) it
// also works for offline torrents that are not loaded into the torrent client.
func (t *Torrent) FileCount() int {
	if t.OfflineReady() {
		if lay, err := t.offlineLayout(); err == nil {
			return len(lay.files)
		}
		return 0
	}
	return len(t.Files())
}

type offlineFile struct {
	Id     int
	Index  int // position in the metainfo order (the order of the files on disk)
	Path   string
	Disk   string
	Length int64
}

type offlineLayout struct {
	info     *metainfo.Info
	name     string
	total    int64
	pieceLen int64
	pieces   int
	files    []offlineFile // sorted like Status() sorts them; Id = index + 1
}

func (l *offlineLayout) byID(id int) *offlineFile {
	for i := range l.files {
		if l.files[i].Id == id {
			return &l.files[i]
		}
	}
	return nil
}

var offlineLayouts sync.Map // metainfo.Hash -> *offlineLayout

func (t *Torrent) offlineLayout() (*offlineLayout, error) {
	hash := t.Hash()
	if v, ok := offlineLayouts.Load(hash); ok {
		return v.(*offlineLayout), nil
	}
	if t.TorrentSpec == nil || len(t.TorrentSpec.InfoBytes) == 0 {
		return nil, errors.New("offline torrent has no metadata")
	}
	info, err := offline.LoadInfo(t.TorrentSpec.InfoBytes)
	if err != nil {
		return nil, err
	}
	list := offline.Files(t.offlineBase(), hash, info)
	lay := &offlineLayout{info: info, name: info.BestName(), pieceLen: info.PieceLength, pieces: info.NumPieces(),
		files: make([]offlineFile, 0, len(list))}
	for i, f := range list {
		lay.files = append(lay.files, offlineFile{Index: i, Path: f.Path, Disk: f.Disk, Length: f.Length})
		lay.total += f.Length
	}
	sort.Slice(lay.files, func(i, j int) bool {
		return utils2.CompareStrings(lay.files[i].Path, lay.files[j].Path)
	})
	for i := range lay.files {
		lay.files[i].Id = i + 1
	}
	offlineLayouts.Store(hash, lay)
	return lay, nil
}

// pausedVerified is the size of the verified data of a paused offline download (from the saved state).
func (t *Torrent) pausedVerified(lay *offlineLayout) int64 {
	b, _ := offline.SidecarProgress(t.offlineBase(), t.Hash(), lay.pieceLen, lay.pieces, lay.total)
	return b
}

// fillOfflineStatus fills the status of a ready offline torrent that has no live client torrent.
func (t *Torrent) fillOfflineStatus(st *state.TorrentStatus) {
	lay, err := t.offlineLayout()
	if err != nil {
		return
	}
	st.Name = lay.name
	st.LoadedSize = lay.total
	st.TorrentSize = lay.total
	if t.OfflineState() == state.OfflinePaused {
		st.LoadedSize = t.pausedVerified(lay)
	}
	for _, f := range lay.files {
		st.FileStats = append(st.FileStats, &state.TorrentFileStat{Id: f.Id, Path: f.Path, Length: f.Length})
	}
}

// streamOffline serves a file of a ready offline torrent straight from disk.
func (t *Torrent) streamOffline(fileID int, req *http.Request, resp http.ResponseWriter) error {
	lay, err := t.offlineLayout()
	if err != nil {
		http.Error(resp, err.Error(), http.StatusInternalServerError)
		return err
	}
	file := lay.byID(fileID)
	if file == nil {
		err := fmt.Errorf("file with id %v not found", fileID)
		http.Error(resp, err.Error(), http.StatusNotFound)
		return err
	}
	if int64(sets.MaxSize) > 0 && file.Length > int64(sets.MaxSize) {
		err := fmt.Errorf("file size exceeded max allowed %d bytes", sets.MaxSize)
		http.Error(resp, err.Error(), http.StatusForbidden)
		return err
	}
	// the file may still be partly kept in segments that are being moved into it: the reader
	// follows them wherever they are at the moment of each read
	fh, err := offline.OpenFile(t.offlineBase(), t.Hash(), lay.info, file.Index)
	if err != nil {
		log.TLogln("offline: cannot open", file.Disk, err)
		http.Error(resp, "offline file is not available", http.StatusNotFound)
		return err
	}
	defer fh.Close()

	// the copy is in use: the rotation must not remove it (see offline_quota.go), and
	// the segments are not moved while a stream reads from the disk
	defer offlineBeginUse(t.Hash())()
	atomic.AddInt32(&activeStreams, 1)
	defer atomic.AddInt32(&activeStreams, -1)
	noteStreamStart()
	defer noteStreamActivity()

	t.prepareStreamResponse(resp, req, fileID, file.Path)
	http.ServeContent(resp, req, file.Path, time.Unix(t.Timestamp, 0), fh)
	return nil
}

// readOfflineFile is ReadFile for a ready offline torrent.
func (t *Torrent) readOfflineFile(fileID int, maxSize int64) ([]byte, error) {
	lay, err := t.offlineLayout()
	if err != nil {
		return nil, err
	}
	file := lay.byID(fileID)
	if file == nil {
		return nil, fmt.Errorf("file with id %v not found", fileID)
	}
	if file.Length > maxSize {
		return nil, fmt.Errorf("file too large: %d bytes (max %d)", file.Length, maxSize)
	}
	fh, err := offline.OpenFile(t.offlineBase(), t.Hash(), lay.info, file.Index)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	defer offlineBeginUse(t.Hash())()
	buf := make([]byte, file.Length)
	if _, err := io.ReadFull(fh, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// prepareStreamResponse marks the file as viewed and sets the response headers
// shared by every offline stream (from disk and from a running download).
func (t *Torrent) prepareStreamResponse(resp http.ResponseWriter, req *http.Request, fileID int, path string) {
	hash := t.Hash().HexString()

	// Mark as viewed without resetting existing TimeCode (same as Stream)
	var timecode float64
	for _, v := range sets.ListViewed(hash) {
		if v.FileIndex == fileID {
			timecode = v.TimeCode
			break
		}
	}
	sets.SetViewed(&sets.Viewed{Hash: hash, FileIndex: fileID, TimeCode: timecode})

	if sets.BTsets.EnableDebug {
		host, port, clerr := net.SplitHostPort(req.RemoteAddr)
		if clerr == nil {
			log.TLogln("[Offline stream] connect", host+":"+port, path)
		}
	}

	resp.Header().Set("Connection", "close")
	resp.Header().Set("Server", "TorrServer (Portable SDK for UPnP devices)")
	if timeout := sets.BTsets.TorrentDisconnectTimeout; timeout > 0 {
		resp.Header().Set("X-Stream-Timeout", fmt.Sprintf("%d", timeout))
	}
	etag := hex.EncodeToString([]byte(fmt.Sprintf("%s/%s", hash, path)))
	resp.Header().Set("ETag", httptoo.EncodeQuotedString(etag))
	resp.Header().Set("transferMode.dlna.org", "Streaming")
	if mime, merr := mt.MimeTypeByPath(path); merr == nil && mime.IsMedia() {
		resp.Header().Set("content-type", mime.String())
	}
	if req.Header.Get("getContentFeatures.dlna.org") != "" {
		resp.Header().Set("contentFeatures.dlna.org", dlna.ContentFeatures{
			SupportRange:    true,
			SupportTimeSeek: true,
		}.String())
	}
	if req.Header.Get("Range") != "" {
		resp.Header().Set("Accept-Ranges", "bytes")
	}
}

// offlineStreamReadahead is how far ahead of the player the client fetches
// pieces while an offline torrent is being downloaded and watched at once.
const offlineStreamReadahead = 16 << 20

// closeOnce makes closing a reader safe from several places (the deferred
// close and the watchdog goroutine that aborts a blocked read).
func closeOnce(c io.Closer) func() {
	var once sync.Once
	return func() { once.Do(func() { _ = c.Close() }) }
}

// offlineLiveFile returns the client file with the given id of a torrent that
// is being downloaded. Ids are the positions in the list sorted by path, the
// same order the status reports them in.
func (t *Torrent) offlineLiveFile(fileID int) (*torrent.File, error) {
	t.muTorrent.Lock()
	gt := t.Torrent
	t.muTorrent.Unlock()
	if gt == nil || gt.Info() == nil {
		return nil, errors.New("torrent doesn't have info yet")
	}
	files := append([]*torrent.File(nil), gt.Files()...)
	sort.Slice(files, func(i, j int) bool {
		return utils2.CompareStrings(files[i].Path(), files[j].Path())
	})
	if fileID < 1 || fileID > len(files) {
		return nil, fmt.Errorf("file with id %v not found", fileID)
	}
	return files[fileID-1], nil
}

// streamOfflineLive plays a file of an offline torrent that is still being
// downloaded. The offline storage has no stream cache, so the file is read
// through the reader of the BitTorrent client. The download worker gives
// playback the bandwidth while the reader's readahead still needs pieces.
func (t *Torrent) streamOfflineLive(fileID int, req *http.Request, resp http.ResponseWriter) error {
	playback := t.offPlayback
	reader := &offlinePlaybackReader{ctx: req.Context(), playback: playback}
	playback.mu.Lock()
	if t.OfflineReady() {
		playback.mu.Unlock()
		return t.streamOffline(fileID, req, resp)
	}
	playback.readers[reader] = &offlinePlaybackDemand{}
	playback.mu.Unlock()
	defer reader.close()

	atomic.AddInt32(&activeStreams, 1)
	defer atomic.AddInt32(&activeStreams, -1)
	noteStreamStart()
	defer noteStreamActivity()

	if !t.GotInfo() {
		http.NotFound(resp, req)
		return errors.New("torrent doesn't have info yet")
	}
	file, err := t.offlineLiveFile(fileID)
	if err != nil {
		http.Error(resp, err.Error(), http.StatusNotFound)
		return err
	}
	if int64(sets.MaxSize) > 0 && file.Length() > int64(sets.MaxSize) {
		err := fmt.Errorf("file size exceeded max allowed %d bytes", sets.MaxSize)
		http.Error(resp, err.Error(), http.StatusForbidden)
		return err
	}

	reader.file = file
	t.prepareStreamResponse(resp, req, fileID, file.Path())
	http.ServeContent(resp, req, file.Path(), time.Unix(t.Timestamp, 0), reader)
	return nil
}

// readOfflineLiveFile is ReadFile for an offline torrent that is still being
// downloaded (subtitles and other small files).
func (t *Torrent) readOfflineLiveFile(ctx context.Context, fileID int, maxSize int64) ([]byte, error) {
	file, err := t.offlineLiveFile(fileID)
	if err != nil {
		return nil, err
	}
	if file.Length() > maxSize {
		return nil, fmt.Errorf("file too large: %d bytes (max %d)", file.Length(), maxSize)
	}
	reader := file.NewReader()
	reader.SetResponsive()
	closeReader := closeOnce(reader)
	defer closeReader()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-t.closed:
		case <-done:
			return
		}
		closeReader()
	}()

	buf := make([]byte, file.Length())
	if _, err := io.ReadFull(reader, buf); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return buf, nil
}

const (
	// Amount of data that is requested at the same time. Pieces are started roughly in order
	// instead of all at once, so only a bounded amount of data sits in unfinished pieces (the
	// client forgets those after a restart and downloads them again).
	offlineWindowBytes = 128 << 20
	// The window is widened when no piece gets verified for this long (scarce swarm).
	offlineWindowStall = 20 * time.Second
)

// offlineWindow limits the pieces that are requested to the first few unverified ones.
type offlineWindow struct {
	base, size int
	// wide is the window of offlineWindowBytes: a stalled window grows to at least twice it at once.
	// The base window is bounded by the write buffer, but a stall means no data arrives, so the
	// memory does not limit how far the window may look for pieces that a scarce peer has.
	wide         int
	total        int
	prioritized  map[int]bool // true for pieces ahead of playback
	lastVerified int
	lastProgress time.Time
	pieceLen     int64
	lastUseful   int64 // useful payload received when the stall timer was last reset
}

// offlineWindowLimit is the window size for the current settings: unfinished pieces are kept in the
// write buffer (offline/writebuf.go), the window must fit in it with room to spare. Pieces that
// do not fit are written to the disk chunk by chunk, which a memory card does very slowly.
func offlineWindowLimit() int64 {
	return min(int64(offlineWindowBytes), offline.WriteBufferBudget()*3/4)
}

func newOfflineWindow(windowBytes, pieceLen int64, pieces int) *offlineWindow {
	base := 8
	if pieceLen > 0 {
		if n := int(windowBytes / pieceLen); n > base {
			base = n
		}
	}
	if base > pieces {
		base = pieces
	}
	wide := base
	if pieceLen > 0 {
		wide = max(base, int(offlineWindowBytes/pieceLen))
	}
	return &offlineWindow{base: base, size: base, wide: wide, total: pieces, pieceLen: pieceLen,
		prioritized: make(map[int]bool), lastProgress: time.Now()}
}

// received resets the stall timer while the peers keep delivering data. A download that is
// merely slow to complete its pieces is not a scarce swarm: widening the window then only
// spreads the requests over the whole torrent (it used to grow to the full torrent within
// minutes whenever writes to the disk stalled).
func (w *offlineWindow) received(useful int64, now time.Time) {
	if useful-w.lastUseful >= max(w.pieceLen, 1) {
		w.lastUseful = useful
		w.lastProgress = now
	}
}

// diskWaited resets the stall timer while the disk holds the download up (last is when the
// download last waited for it). Pieces then stop completing because the memory for them is full,
// not because the peers lack them: a wider window only spreads the pieces over the whole torrent,
// which on a memory card means scattered writes the card takes at a fraction of its speed. On the
// TV box a card pause widened the window to 4000 pieces within minutes and the card then wrote
// 0.3 MB/s for hours.
func (w *offlineWindow) diskWaited(last, now time.Time) {
	if !last.IsZero() && now.Sub(last) < offlineWindowStall {
		w.lastProgress = now
	}
}

// progress updates the window size bookkeeping: on any new verified piece the
// window collapses back to its base size, after offlineWindowStall without
// progress it doubles (scarce swarm) up to the number of pieces of the torrent.
// It is separate from update() so it can be tested without a torrent client.
func (w *offlineWindow) progress(complete int, now time.Time) {
	if complete > w.lastVerified {
		w.lastVerified = complete
		w.lastProgress = now
		w.size = w.base
	} else if now.Sub(w.lastProgress) > offlineWindowStall && w.size < w.total {
		w.size = max(w.size*2, 2*w.wide)
		if w.size > w.total {
			w.size = w.total
		}
		w.lastProgress = now
	}
}

// keepStartedPieces keeps the pieces that were requested before and are partly downloaded in
// the new window. Dropping them (when the window shrinks back after growing, or the playback
// moves) left them unfinished: their chunks stayed in the write buffer until it overflowed and
// they had to go to the disk chunk by chunk, and the next restart downloaded them again.
func keepStartedPieces(previous, want map[int]bool, started func(int) bool) {
	for i := range previous {
		if _, ok := want[i]; !ok && started(i) {
			want[i] = false
		}
	}
}

// With background false only the playback lead (and pieces already started) is requested.
func (w *offlineWindow) update(gt *torrent.Torrent, off *offline.Storage, hash metainfo.Hash, ahead offlinePieceRange, background bool) {
	complete, _, _, ok := off.Stats(hash)
	if !ok {
		return
	}
	now := time.Now()
	stats := gt.Stats()
	w.received(stats.BytesReadUsefulData.Int64(), now)
	w.diskWaited(off.DiskWaited(hash), now)
	w.progress(complete, now)

	var want []int
	if background {
		want = off.NextIncomplete(hash, w.size)
	}
	wantSet := make(map[int]bool, len(want))
	for _, i := range want {
		wantSet[i] = false
	}
	for _, i := range off.IncompleteInRange(hash, ahead.first, ahead.end) {
		wantSet[i] = true
	}
	keepStartedPieces(w.prioritized, wantSet, func(i int) bool {
		ps := gt.PieceState(i)
		return ps.Partial && !ps.Complete
	})
	for i, ahead := range wantSet {
		if previous, ok := w.prioritized[i]; !ok || previous != ahead {
			priority := torrent.PiecePriorityNormal
			if ahead {
				priority = torrent.PiecePriorityHigh
			}
			gt.Piece(i).SetPriority(priority)
		}
	}
	for i := range w.prioritized {
		if _, ok := wantSet[i]; !ok {
			gt.Piece(i).SetPriority(torrent.PiecePriorityNone)
		}
	}
	w.prioritized = wantSet
}

// runOffline drives the download of an offline torrent: waits (without a
// timeout) for the metadata, asks for all pieces and finishes the torrent when
// everything is on disk. It is started once per live Torrent by NewTorrent.
func (t *Torrent) runOffline(autoAdded bool) {
	if !t.GotInfo() {
		return
	}
	t.muTorrent.Lock()
	gt := t.Torrent
	t.muTorrent.Unlock()
	if gt == nil {
		return
	}
	if err := t.recheckOfflineSpace(gt); err != nil {
		// not enough room for what is still missing: stop instead of dying on ENOSPC later
		hash := t.Hash()
		log.TLogln("offline: pausing", hash.HexString(), err)
		setOfflineError(hash, err.Error())
		go func() {
			if _, perr := PauseOffline(hash.HexString()); perr != nil {
				log.TLogln("offline: cannot pause", hash.HexString(), perr)
			}
		}()
		return
	}
	log.TLogln("offline: start download", t.Hash().HexString(), "dir", t.offlineBase(),
		"completed", gt.BytesCompleted(), "of", gt.Length())
	hash := t.Hash()
	playback := t.offPlayback
	win := newOfflineWindow(offlineWindowLimit(), gt.Info().PieceLength, gt.Info().NumPieces())
	yielded := false
	// throttled: a stream plays (of any torrent: they share the disk) while the disk cannot keep
	// up with the download (a slow memory card). The background download then waits, only the playback lead is fetched: the disk is
	// what the player reads from, and stock TorrServer does not write to it at all.
	throttled := false
	var lastAhead offlinePieceRange
	updateWindow := func(tick bool) {
		backlog := t.offStore.WriteBacklog(hash)
		wasThrottled := throttled
		throttled = offline.Playing() && (backlog > offline.WriteBufferBudget()/8 || (throttled && backlog > 0))
		if throttled != wasThrottled {
			if throttled {
				log.TLogln("offline: a stream plays and the disk is behind, background download waits", hash.HexString())
			} else {
				log.TLogln("offline: background download resumes", hash.HexString())
			}
			tick = true
		}
		buffering, ahead := playback.priority(yielded, func(first, end int) (int, int64) {
			piece := t.offStore.FirstIncomplete(hash, first, end)
			if piece < 0 {
				return -1, 0
			}
			return piece, gt.PieceBytesMissing(piece)
		})
		t.offStore.SetUrgent(hash, ahead.first, ahead.end)
		changedFocus := ahead != lastAhead && (ahead.first >= lastAhead.end || lastAhead.first >= ahead.end)
		switch {
		case buffering && !yielded:
			for i := range win.prioritized {
				gt.Piece(i).SetPriority(torrent.PiecePriorityNone)
			}
			clear(win.prioritized)
		case !buffering && (yielded || tick || changedFocus):
			if yielded {
				win.size = win.base
				win.lastProgress = time.Now()
			}
			win.update(gt, t.offStore, hash, ahead, !throttled)
			lastAhead = ahead
		}
		if buffering != yielded {
			gt.RefreshPrioritizedRequests()
		}
		yielded = buffering
	}
	updateWindow(true)

	if autoAdded {
		unlock := lockOfflineTransition(t.Hash())
		db := GetTorrentDB(t.Hash())
		if db != nil && db.OfflineState() == state.OfflineDownloading && t.bt.GetTorrent(t.Hash()) == t {
			AddTorrentDB(t)
		}
		unlock()
	}

	lastLog := time.Now()
	var lastUseful int64
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()

	// Refill a draining window without waiting for the maintenance tick.
	// Batch verification events to keep the scheduler work bounded.
	verifiedChanged := t.offStore.VerifiedPiecesChanged(hash)
	refill := time.NewTicker(250 * time.Millisecond)
	defer refill.Stop()
	for {
		select {
		case <-t.closed:
			log.TLogln("offline: torrent closed", t.Hash().HexString(), "completed", gt.BytesCompleted())
			return
		case <-playback.changed:
			updateWindow(false)
		case <-refill.C:
			select {
			case <-verifiedChanged:
				// Let widened windows for sparse swarms keep their usual
				// maintenance cadence and finish the newly available pieces.
				if yielded || win.size == win.base {
					updateWindow(true)
				}
			default:
			}
		case <-tick.C:
			if t.OfflineState() != state.OfflineDownloading {
				return
			}
			if useful := gt.Stats().BytesReadUsefulData; useful.Int64() > lastUseful {
				lastUseful = useful.Int64()
				noteDownloadActivity() // the segment merge waits for it (offline_merge.go)
			}
			updateWindow(true)
			if time.Since(lastLog) >= 15*time.Second {
				lastLog = time.Now()
				verified := ""
				if c, n, _, ok := t.offStore.Stats(hash); ok {
					verified = fmt.Sprintf("| verified pieces %d of %d, window %d", c, n, len(win.prioritized))
				}
				log.TLogln("offline: progress", t.Hash().HexString(), gt.BytesCompleted(), "of", gt.Length(), verified)
			}
			if gt.Info() != nil && gt.BytesMissing() == 0 {
				if t.finishOffline() {
					return
				}
				// the data could not be flushed to the disk: try again on the next tick
			}
		}
	}
}

// finishOffline declares a fully downloaded torrent ready. It returns false
// only when the download must be retried because the downloaded data could not
// be flushed to the disk; true means there is nothing more for the caller to do.
func (t *Torrent) finishOffline() bool {
	unlock := lockOfflineTransition(t.Hash())
	defer unlock()
	if t.OfflineState() != state.OfflineDownloading {
		// the download was paused or disabled while we were finishing: never
		// overwrite the state the user has chosen
		return true
	}
	// Keep live readers open when the last piece is verified. Once the current
	// requests end, new streams can open the ready copy directly from disk.
	playback := t.offPlayback
	playback.mu.Lock()
	defer playback.mu.Unlock()
	if len(playback.readers) != 0 {
		return false
	}

	hash := t.Hash()
	title := t.Title

	// The data and the piece state must be on stable storage BEFORE the torrent
	// is declared ready: after a power loss a ready torrent is only checked by
	// the file sizes, so unflushed pieces would turn into silent corruption.
	if t.offStore != nil {
		if err := t.offStore.Flush(hash); err != nil {
			log.TLogln("offline: cannot flush the downloaded data to the disk, will retry", hash.HexString(), err)
			return false
		}
	}

	t.setOfflineState(state.OfflineReady)
	now := time.Now().Unix()
	t.setOfflineUsedAt(now) // a fresh copy is the youngest one for the rotation
	markOfflineFinished(hash, now)
	clearOfflineError(hash)
	AddTorrentDB(t) // persists the ready state together with the metadata
	log.TLogln("offline: ready", hash.HexString(), title)
	kickOfflineMerge()

	// Leave the BitTorrent network: from now on the data is served from disk.
	// Closing the torrent also closes its storage, which saves the completion bitmap.
	t.Close()

	if cb := OnOfflineReady; cb != nil {
		go cb(hash.HexString(), title)
	}
	return true
}

func startOffline(db *Torrent) (*Torrent, error) {
	for attempt := 0; attempt < 3; attempt++ {
		tr, err := NewTorrent(db.TorrentSpec, bts)
		if err != nil {
			return nil, err
		}
		if tr.OfflineState() != state.OfflineDownloading {
			// A regular torrent got registered in the meantime (for example a status request
			// loaded it from the DB right after the old instance was closed). Its storage
			// cannot be replaced, so drop it and add the torrent again with the offline storage.
			log.TLogln("offline: torrent was loaded in the normal mode, reloading", db.Hash().HexString())
			closeAndWait(tr)
			continue
		}
		tr.Title = db.Title
		tr.Poster = db.Poster
		tr.Category = db.Category
		tr.Data = db.Data
		tr.Size = db.Size
		tr.setOfflineUsedAt(db.offlineUsedAt())
		tr.setOfflinePinned(db.OfflinePinned())
		if db.Timestamp != 0 {
			tr.Timestamp = db.Timestamp
		}
		return tr, nil
	}
	return nil, errors.New("cannot start the offline download, try again")
}

func closeAndWait(t *Torrent) {
	closed := t.closed
	if bts.RemoveTorrent(t.Hash()) {
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			log.TLogln("Warning: timeout waiting for torrent close:", t.Hash().HexString())
		}
	}
}

// discardOfflineStore tells the offline storage of a torrent that its data is about to be
// deleted, so that closing the torrent does not wait for a flush of that data.
func discardOfflineStore(hash metainfo.Hash) {
	if bts == nil {
		return
	}
	bts.mu.RLock()
	off := bts.offline
	bts.mu.RUnlock()
	if off != nil {
		off.Discard(hash)
	}
}

// flushOfflineStore saves the data and the piece state of a download that is about to be
// closed and kept, before the close: the client closes the storage under its own lock.
func flushOfflineStore(t *Torrent) {
	if t != nil && t.offStore != nil {
		if err := t.offStore.Flush(t.Hash()); err != nil {
			log.TLogln("offline: cannot flush before closing", t.Hash().HexString(), err)
		}
	}
}

func removeOfflineData(hash metainfo.Hash, dir string) {
	offlineLayouts.Delete(hash)
	offlineUses.Delete(hash)
	clearOfflineError(hash)
	if bts != nil {
		bts.mu.RLock()
		off := bts.offline
		bts.mu.RUnlock()
		if off != nil {
			off.CloseHash(hash)
		}
	}
	if err := offline.RemoveData(dir, hash); err != nil {
		log.TLogln("offline: cannot remove data:", err)
	}
}

// restartOfflineDownload switches a torrent whose offline data went missing back to
// downloading and starts the download again. Review remark V-1: the saved piece
// state must be removed together with the data — the stale sidecar marks every
// piece complete, so the new download would "finish" instantly with no files on
// disk and the torrent would be reported ready while nothing can be played.
func restartOfflineDownload(db *Torrent, hash metainfo.Hash) (*Torrent, error) {
	log.TLogln("offline: files are missing, downloading again", hash.HexString())
	// closed outside of the transition lock: finishOffline of a concurrently
	// finishing download needs the lock, and closeAndWait waits for it
	if live := bts.GetTorrent(hash); live != nil && live.OfflineState() != "" {
		discardOfflineStore(hash)
		closeAndWait(live)
	}
	unlock := lockOfflineTransition(hash)
	defer unlock()
	// The download starts from zero, so the whole torrent must fit; check
	// before anything is removed, so that a full disk does not destroy the
	// old (stale) data with nowhere to download to.
	// The lock is released by the deferred unlock only: a second explicit
	// unlock() here would unlock an already unlocked mutex, which is a fatal,
	// unrecoverable runtime error (and, if another goroutine took the lock in
	// between, would release the lock of that goroutine).
	// The quotas apply as well; the quota lock is held until the new state is saved.
	total := offlineTotalLength(db)
	unlockQuota := lockOfflineQuota()
	if err := ensureOfflineRoom(offlineRoom{self: hash, dir: db.offlineBase(), total: total, remaining: total}); err != nil {
		unlockQuota()
		return nil, err
	}
	removeOfflineData(hash, db.offlineBase()) // removes the sidecar, the layout cache and the files
	db.setOfflineState(state.OfflineDownloading)
	AddTorrentDB(db)
	unlockQuota()
	return startOffline(db)
}

// offlineTransitions serialises the offline state transitions of one torrent
// (review remark S-3): EnableOffline, PauseOffline, ResumeOfflineDownload,
// DisableOffline and finishOffline all read the current state and write a new
// one. Without a lock two transitions interleave: a pause racing a download
// that finishes at the same moment would downgrade the ready state to paused,
// a disable racing a finish could resurrect the offline mode. The lock is held
// only for the read-check-write section on the DB; closing the torrent happens
// outside of it, so nobody waits for a torrent close while holding the lock.
var offlineTransitions sync.Map // metainfo.Hash -> *sync.Mutex

func lockOfflineTransition(hash metainfo.Hash) (unlock func()) {
	v, _ := offlineTransitions.LoadOrStore(hash, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// EnableOffline switches the torrent to offline mode: it is downloaded
// completely into the offline directory and, once finished, served from there.
func EnableOffline(hashHex string) (*Torrent, error) {
	if sets.ReadOnly {
		return nil, errors.New("read-only DB mode")
	}
	hash := metainfo.NewHashFromHex(hashHex)

	live := bts.GetTorrent(hash)
	db := GetTorrentDB(hash)
	if db == nil && live != nil {
		SaveTorrentToDB(live)
		db = GetTorrentDB(hash)
	}
	if db == nil || db.TorrentSpec == nil {
		return nil, errors.New("torrent not found, add it first")
	}

	// The transition lock serialises this decision against the other offline
	// transitions and against finishOffline (review remark S-3).
	unlock := lockOfflineTransition(hash)
	switch db.OfflineState() {
	case state.OfflineReady:
		// The torrent is marked ready, but its files may be gone (manual
		// cleanup, disk failure, moved directory) while the server is running:
		// verify instead of returning a torrent that would only 404 on play
		// (review remark S-4). Safe since V-1: restartOfflineDownload removes
		// the stale piece state together with the data.
		if db.TorrentSpec == nil || len(db.TorrentSpec.InfoBytes) == 0 {
			unlock()
			return db, nil
		}
		if info, err := offline.LoadInfo(db.TorrentSpec.InfoBytes); err != nil || offline.FilesIntact(db.offlineBase(), hash, info) {
			unlock()
			return db, nil
		}
		unlock()
		return restartOfflineDownload(db, hash)
	case state.OfflinePaused:
		unlock() // ResumeOfflineDownload takes the lock itself
		return ResumeOfflineDownload(hashHex)
	case state.OfflineDownloading:
		unlock()
		if live != nil {
			return live, nil
		}
		return startOffline(db)
	}

	// New offline torrents use the directory from the settings; it is remembered per torrent.
	dir := offlineBaseDir()
	if err := checkOfflineDir(dir); err != nil {
		unlock()
		return nil, err
	}
	// A fresh offline download needs room for the whole torrent: refuse the
	// switch before the state is written and the client is reloaded, so the
	// user gets a clear error instead of a download that dies on ENOSPC.
	// The quotas (maximum size, free space reserve) apply here as well, and the
	// rotation may remove old copies; the quota lock is held until the new state is saved.
	total := offlineTotalLength(db)
	unlockQuota := lockOfflineQuota()
	if err := ensureOfflineRoom(offlineRoom{self: hash, dir: dir, total: total, remaining: total}); err != nil {
		unlockQuota()
		unlock()
		return nil, err
	}
	// The state is saved BEFORE the live torrent is closed: from that moment on anything that
	// (re)loads the torrent from the DB, e.g. a status request of the web UI, already creates it
	// with the offline storage.
	clearOfflineError(hash)
	db.setOfflineDir(dir)
	db.setOfflineState(state.OfflineDownloading)
	AddTorrentDB(db)
	unlockQuota()
	unlock()

	// The storage of a torrent cannot be replaced while it is loaded: reload it.
	if live != nil {
		closeAndWait(live)
	}
	log.TLogln("offline: enable", hash.HexString(), dir)
	return startOffline(db)
}

// PauseOffline stops a running offline download. The data downloaded so far stays on disk and
// the torrent leaves the BitTorrent network until ResumeOfflineDownload is called.
func PauseOffline(hashHex string) (*Torrent, error) {
	if sets.ReadOnly {
		return nil, errors.New("read-only DB mode")
	}
	hash := metainfo.NewHashFromHex(hashHex)
	// The transition lock is held for the whole check-and-write: a download
	// finishing at the same moment (finishOffline) either completed under this
	// lock - then the fresh DB state is ready and is never downgraded to
	// paused - or completes after this write, which is equally correct
	// (review remark S-3).
	unlock := lockOfflineTransition(hash)
	db := GetTorrentDB(hash)
	if db == nil {
		unlock()
		return nil, errors.New("torrent not found")
	}
	switch db.OfflineState() {
	case state.OfflinePaused:
		unlock()
		return db, nil
	case state.OfflineDownloading:
	default:
		unlock()
		return nil, errors.New("the torrent is not being downloaded for offline viewing")
	}

	// The paused state is saved BEFORE the live torrent is closed (see EnableOffline). When the
	// torrent is loaded, it is saved as it is, so the metadata fetched so far is kept as well.
	live := bts.GetTorrent(hash)
	if live != nil && live.OfflineState() == state.OfflineDownloading {
		live.setOfflineState(state.OfflinePaused)
		AddTorrentDB(live)
	} else {
		db.setOfflineState(state.OfflinePaused)
		AddTorrentDB(db)
	}
	unlock()
	if live != nil {
		flushOfflineStore(live)
		closeAndWait(live) // closing the torrent also saves the verified pieces
	}
	log.TLogln("offline: paused", hash.HexString())
	if paused := GetTorrentDB(hash); paused != nil {
		return paused, nil
	}
	return db, nil
}

// ResumeOfflineDownload continues a paused offline download.
func ResumeOfflineDownload(hashHex string) (*Torrent, error) {
	if sets.ReadOnly {
		return nil, errors.New("read-only DB mode")
	}
	hash := metainfo.NewHashFromHex(hashHex)
	unlock := lockOfflineTransition(hash)
	db := GetTorrentDB(hash)
	if db == nil || db.TorrentSpec == nil {
		unlock()
		return nil, errors.New("torrent not found")
	}
	switch db.OfflineState() {
	case state.OfflineDownloading:
		unlock()
		if live := bts.GetTorrent(hash); live != nil {
			return live, nil
		}
		return startOffline(db)
	case state.OfflinePaused:
	default:
		unlock()
		return nil, errors.New("the offline download is not paused")
	}
	if err := checkOfflineDir(db.offlineBase()); err != nil {
		unlock()
		return nil, err
	}
	// Only the still-missing part counts: a half-downloaded torrent resumed on
	// a full disk must fail with a clear message instead of ENOSPC halfway
	// through a write.
	unlockQuota := lockOfflineQuota()
	if err := ensureOfflineRoom(offlineRoomFromDB(db, hash)); err != nil {
		unlockQuota()
		unlock()
		return nil, err
	}
	live := bts.GetTorrent(hash) // may be loaded for online use while the download was paused
	clearOfflineError(hash)
	db.setOfflineState(state.OfflineDownloading)
	AddTorrentDB(db)
	unlockQuota()
	unlock()
	if live != nil {
		closeAndWait(live)
	}
	log.TLogln("offline: resume", hash.HexString())
	return startOffline(db)
}

// DisableOffline switches the torrent back to the normal (streaming) mode and
// deletes the offline data.
func DisableOffline(hashHex string) (*Torrent, error) {
	if sets.ReadOnly {
		return nil, errors.New("read-only DB mode")
	}
	hash := metainfo.NewHashFromHex(hashHex)
	return disableOffline(hash, lockOfflineTransition(hash))
}

// disableOffline is DisableOffline for a caller that already holds the transition
// lock of the torrent (the rotation takes it with a try-lock); unlock is called here.
func disableOffline(hash metainfo.Hash, unlock func()) (*Torrent, error) {
	db := GetTorrentDB(hash)
	if db == nil {
		unlock()
		return nil, errors.New("torrent not found")
	}
	dir := db.offlineBase()
	if db.OfflineState() != "" {
		// saved first, so nothing reloads the torrent in offline mode while it is being switched off;
		// finishOffline waits for this lock and skips itself once the state is not downloading
		db.setOfflineState("")
		db.setOfflineDir("")
		AddTorrentDB(db)
	}
	live := bts.GetTorrent(hash)
	liveIsOffline := live != nil && live.OfflineState() != ""
	if liveIsOffline {
		live.setOfflineState("")
	}
	unlock()
	if liveIsOffline {
		discardOfflineStore(hash)
		closeAndWait(live)
	}
	removeOfflineData(hash, dir)
	return db, nil
}

// ResumeOffline restarts unfinished offline downloads and re-checks finished
// ones. It runs after every (re)connect of the torrent client.
func ResumeOffline() {
	// Connect starts this before the DB exists in tests (and possibly before
	// it is open in embedded setups): without a DB there is nothing to resume.
	if bts == nil || !sets.IsDBOpen() {
		return
	}
	startOfflineMerger()
	for hash, db := range ListTorrentsDB() {
		if st := db.OfflineState(); st != "" {
			log.TLogln("offline: resume check", hash.HexString(), "state", st, "dir", db.offlineBase())
		}
		switch db.OfflineState() {
		case state.OfflineDownloading:
			if bts.GetTorrent(hash) == nil {
				if _, err := startOffline(db); err != nil {
					log.TLogln("offline: cannot resume", hash.HexString(), err)
				}
			}
		case state.OfflinePaused:
			// stays paused until the user resumes it
		case state.OfflineReady:
			if db.TorrentSpec == nil || len(db.TorrentSpec.InfoBytes) == 0 {
				continue
			}
			info, err := offline.LoadInfo(db.TorrentSpec.InfoBytes)
			if err != nil {
				continue
			}
			if recheckInterruptedOfflineMerge(db, hash, info) {
				continue
			}
			if offline.FilesIntact(db.offlineBase(), hash, info) {
				continue
			}
			if _, err := restartOfflineDownload(db, hash); err != nil {
				log.TLogln("offline: cannot resume", hash.HexString(), err)
			}
		}
	}
}
