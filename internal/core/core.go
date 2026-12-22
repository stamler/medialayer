// Package core is MediaLayer's Go core for the player apps: it connects a
// cloud, indexes a music folder into SQLite, keeps the library's
// .medialayer repository on the cloud, and streams tracks to the player
// over a localhost HTTP endpoint.
//
// The apps read the SQLite index directly; the core only fetches from the
// cloud and serves byte ranges. Everything here runs in the app's process.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/rclone/rclone/backend/drive" // Google Drive
	_ "github.com/rclone/rclone/backend/local" // local folders, and the Prober's temporary copies
	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/personal"
)

// remoteName is the rclone remote the core creates for Google Drive, in
// its own rclone config file (not the user's).
const remoteName = "gdrive"

// Core is one library on one device.
type Core struct {
	dataDir   string
	lastStart lastStart

	mu sync.Mutex
	// playlistMu serialises playlist changes, and keeps the index from
	// being swapped (restore, SetFolder) during one; take it before mu.
	playlistMu sync.Mutex
	// pers is the Personal Database, once opened (personal.go); under
	// playlistMu.
	pers *personal.Installation
	// persCat is the index as a Catalog for the playlists, and the
	// state of the index it was made from (playlistCatalog).
	persCat    *library.Catalog
	persCatKey string
	settings   settings
	fsys       fs.Fs            // the library folder, nil until one is picked
	jobFs      map[string]fs.Fs // folders the running job opened, by fsKey
	// listed is the running job's latest listing of the primary, made
	// by the indexer, for mirroring to take (takeListing).
	listed      *listing
	listedFs    fs.Fs
	listedAt    time.Time
	db          *index.DB // nil until a folder is picked
	dbEpoch     int64     // raised each time the database file is replaced
	job         jobStatus
	jobDone     chan struct{}      // closed when the running job ends; nil if none
	phaseStart  time.Time          // when the job's current phase began
	resync      bool               // start a sync when the job ends (errSwitchFinished)
	takePrimary bool               // the next restore takes the primary's newest snapshot (publish)
	cancel      context.CancelFunc // stops the running job
	// tracks is the index's track count, kept here so Status never waits
	// on the database while the indexer writes.
	tracks atomic.Int64
	// protonKeyWait is set while a Proton sign-in waits for a security
	// key's touch.
	protonKeyWait atomic.Int32       // a KeyTouch
	protonCancel  context.CancelFunc // ends the Proton sign-in under way; under mu
	protonPending *protonSignIn      // a sign-in waiting for an answer; under mu
	// badCovers are folder images that failed to read or decode, so later
	// syncs in this session don't download them again.
	badCovers map[string]bool
	mirrors   map[string]*mirrorState // by secondary id
	// audioHashes are the audio hashes made on this device, by audioKey,
	// loaded from audio-hashes.json on first use.
	audioHashes      map[string]string
	audioHashesDirty bool
	// checked are the hashes uploads' Checks read, by path on the
	// Primary, until the index has their rows (checkedhash.go).
	checked map[string]checkedHash
	// factsStored: an index pass of this run took the facts file's
	// hashes (storeFacts).
	factsStored bool
	// factsPending: the Primary's facts changed since that pass.
	factsPending bool
	// healPrimary: this device moved the primary (Move…), so the next
	// write of repo.json names its new folder (healPrimaryFolder).
	healPrimary bool
	// adoptHeld are the added folders a sync holds for the user's yes,
	// while it reports its plan (source.Adopt).
	adoptHeld map[string]bool
	hash      hashState // the background hash pass
	// hashWrite is held by the hash pass while it writes the index; a job
	// takes it once after stopping the pass, so no write lands after.
	hashWrite sync.Mutex
	// audioFileMu serialises writes of audio-hashes.json.
	audioFileMu sync.Mutex
	// hashFileHook, if set (by tests), runs before the pass reads each
	// file.
	hashFileHook func()
	notice       string // something the user should know, until the next sync
	// keyNotice says the saved sign-ins were set aside at start-up. It
	// shows for the session, as the first sync starts at once.
	keyNotice string
	// primaryFull is set when the last publish found the primary's cloud
	// full, so a sync can't save changes there until space is freed.
	primaryFull bool
	stream      *streamServer
	// leaseSeen is when each other device's claim on a sync lease was
	// first seen as it is now, by folder and file.
	leaseSeen map[string]leaseSighting
	// retry starts the next sync after another device kept this one
	// waiting; closed stops it for good.
	retry  *time.Timer
	closed bool

	// The Sync by the library rules (libsync.go).
	pendingOp *pendingOp // a Trash view action for the next Sync
	// What the running Sync took of the user's requests: kept in
	// requests.json until it ends (requests.go).
	opInFlight    *pendingOp
	pauseInFlight string
	movesKept     map[string]bool // answers a Sync that ended well used
	requestsKept  savedRequests   // what requests.json holds
	// activityLast is the last problem or notice logged at a job's end,
	// so a retry that fails the same way isn't logged again.
	activityLast string
	// activityFailed is the last failure logged for each source that
	// keeps failing.
	activityFailed map[string]string
	// Files that may have been moved on the Primary (moves.go): the
	// pairs a Sync asks about, and the user's answers.
	movesAsked        []movePair
	movesYes, movesNo map[string]bool
	movesAnswered     bool              // answered during a job: sync again after it
	approvedDuring    bool              // a pause approved during a job: sync again after it
	approvedPause     string            // the pause (pauseKey) the user said yes to, for the next Sync
	lastPlan          *lastSync         // the last Sync's Catalog and listings
	settleAgain       bool              // a file waited to be Settled: sync again soon
	primaryWrote      bool              // the Sync wrote to the Primary: index it again
	again             int               // Syncs started in a row for those
	moreImports       bool              // a Sync imported a batch, and more wait: go on now
	syncing           bool              // the job is a Sync, or imports: if it fails, try again soon
	relocating        bool              // the job moves a source or makes one the primary: SetStopped waits
	syncFails         int               // Syncs in a row that failed
	settleWindow      time.Duration     // tests: how long a file must be seen unchanged; 0 is the rule's
	onRead            func(path string) // tests: told of each file a sync reads for its facts
}

// settings are kept in settings.json in the data directory.
type settings struct {
	Folder string `json:"folder"` // the primary's library folder, e.g. "Music"
	// PrimaryRemote is the primary's rclone remote; "" means remoteName.
	PrimaryRemote string `json:"primary_remote,omitempty"`
	// PrimaryID is the primary's member id in repo.json; "" means replica.
	PrimaryID string `json:"primary_id,omitempty"`
	DeviceID  string `json:"device_id"` // random, made once per install
	// DBFile is the local index's file name. A restore writes a new file
	// rather than replacing this one under the app's open connection.
	DBFile string `json:"db_file,omitempty"`
	// Secondaries hold copies of the library, synced one way from the
	// primary (the Folder above).
	Secondaries []source `json:"secondaries,omitempty"`
	// Stopped are the ids of the sources the user stopped playing from
	// and, for secondaries, syncing to (SetStopped).
	Stopped map[string]bool `json:"stopped,omitempty"`
	// ListedMembers is set while this device has listed secondaries in the
	// primary's repo.json, so it clears them there when the last goes.
	ListedMembers bool `json:"listed_members,omitempty"`
	// WrittenKept is set once the secondaries' Written flags are kept.
	// Settings from before have every secondary taken as written to, so
	// one that went missing before the upgrade isn't made again either;
	// one never filled is still filled, as its folder is there.
	WrittenKept bool `json:"written_kept,omitempty"`
	// ReviewFirst is a demoted primary whose next sync pauses before any
	// removal or replacement, as anything it would change there was
	// changed on it after the last check.
	ReviewFirst string `json:"review_first,omitempty"`
	// Moving is a move of a source's folder while it is done; one left
	// here was cut short by a quit (finishFolderMove).
	Moving *folderMove `json:"moving,omitempty"`
	// Picked is set from picking the folder until the first sync reads
	// its repository.
	Picked bool `json:"picked,omitempty"`
	// DebugOff turns off debug logging, which is on until then.
	DebugOff bool `json:"debug_off,omitempty"`
	// Transfers is how many files a sync copies or imports at once; 0 is
	// defaultTransfers.
	Transfers int `json:"transfers,omitempty"`
	// GoogleEmails are the connected Google accounts' addresses, by
	// remote (googleemail.go).
	GoogleEmails map[string]string `json:"google_emails,omitempty"`
	// OutsideRecent are the Primary's files changed outside MediaLayer in
	// each Sync of the last 24 hours (rule 11's pause).
	OutsideRecent []recentChange `json:"outside_recent,omitempty"`
	// ImportsRecent are the files each Secondary imported to the Primary
	// in each Sync of the last 24 hours, and ImportsYes when the user
	// last let more than a day's imports go on (rule 18's pause).
	ImportsRecent map[string][]recentChange `json:"imports_recent,omitempty"`
	ImportsYes    map[string]time.Time      `json:"imports_yes,omitempty"`
	// PersonalFolder keeps this Installation's playlists (personal.go),
	// in the file named by InstallationID.
	PersonalFolder string `json:"personal_folder,omitempty"`
	InstallationID string `json:"installation_id,omitempty"`
}

// New opens the core with its files in dataDir and its sign-ins
// unencrypted. The apps use Open.
func New(dataDir string) (*Core, error) { return Open(dataDir, "") }

// Open opens the core with its files in dataDir (on macOS,
// ~/Library/Application Support/MediaLayer), its sign-ins encrypted with
// configKey (see setupConfig). It starts the streaming endpoint and, if a
// folder was picked before, opens its index.
func Open(dataDir, configKey string) (*Core, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "art"), 0o700); err != nil {
		return nil, err
	}
	notice, err := setupConfig(filepath.Join(dataDir, "rclone.conf"), configKey)
	if err != nil {
		return nil, err
	}
	checkConnections()

	c := &Core{dataDir: dataDir, keyNotice: notice}
	if err := c.loadSettings(); err != nil {
		return nil, err
	}
	setupLogging(dataDir, !c.settings.DebugOff)
	c.loadRequestsLocked()
	watchThrottles()
	if c.settings.DeviceID == "" {
		c.settings.DeviceID = index.NewID()
		if err := c.saveSettings(); err != nil {
			return nil, err
		}
	}
	srv, err := startStreamServer(c)
	if err != nil {
		return nil, err
	}
	c.stream = srv
	removeStaleDBs(dataDir, filepath.Base(c.dbPath()))
	removeTemps(dataDir)
	removeStaleStarts(dataDir)
	if c.settings.Folder != "" {
		if err := c.openDB(); err != nil {
			return nil, err
		}
	}
	// Listed here, before anything else can use rclone's config, which
	// loads on first use without a lock.
	if todo := c.unknownGoogleEmailsLocked(); len(todo) > 0 {
		go c.learnGoogleEmails(todo)
	}
	return c, nil
}

func (c *Core) dbPath() string {
	if c.settings.DBFile == "" {
		return filepath.Join(c.dataDir, "library.sqlite")
	}
	return filepath.Join(c.dataDir, c.settings.DBFile)
}
func (c *Core) artDir() string       { return filepath.Join(c.dataDir, "art") }
func (c *Core) settingsPath() string { return filepath.Join(c.dataDir, "settings.json") }

func (c *Core) loadSettings() error {
	b, err := os.ReadFile(c.settingsPath())
	if errors.Is(err, os.ErrNotExist) {
		c.settings.WrittenKept = true // new: every flag is kept from the start
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &c.settings); err != nil {
		return err
	}
	if !c.settings.WrittenKept {
		for i := range c.settings.Secondaries {
			c.settings.Secondaries[i].Written = true
		}
		c.settings.WrittenKept = true
	}
	return nil
}

func (c *Core) saveSettings() error {
	b, err := json.MarshalIndent(c.settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(c.settingsPath(), b)
}

// openDB opens the local index. The caller holds c.mu or is New.
func (c *Core) openDB() error {
	db, err := index.Open(c.dbPath())
	if err != nil {
		return err
	}
	c.db = db
	c.dbEpoch++
	c.countTracks(db)
	return nil
}

// countTracks refreshes the cached track count from db. It does not take
// c.mu.
func (c *Core) countTracks(db *index.DB) {
	if n, err := db.TrackCount(); err == nil {
		c.tracks.Store(n)
	}
}

// Connected reports whether the primary's cloud is connected.
func (c *Core) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectedLocked()
}

// connectedLocked is Connected for a caller holding c.mu.
func (c *Core) connectedLocked() bool {
	r := c.primaryRemote()
	if r == localPrimary {
		return true
	}
	return remoteConnected(r)
}

// libraryFs returns the rclone Fs for the library folder, opening it on
// first use.
// The open runs without c.mu, as it can take a while (signing in to
// Proton, say) and Status and streaming take c.mu.
func (c *Core) libraryFs(ctx context.Context) (fs.Fs, error) {
	c.mu.Lock()
	if c.fsys != nil {
		f := c.fsys
		c.mu.Unlock()
		return f, nil
	}
	s := source{Remote: c.primaryRemote(), Folder: c.settings.Folder}
	c.mu.Unlock()
	if s.Folder == "" {
		return nil, errors.New("no library folder picked")
	}
	f, err := c.openJobSource(ctx, s)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", s.Folder, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.primaryRemote() != s.Remote || c.settings.Folder != s.Folder:
		return nil, errors.New("the library folder changed while it was opening")
	case c.fsys != nil:
		return c.fsys, nil // opened meanwhile by another caller
	}
	c.fsys = f
	return f, nil
}

// restartJobFsLocked forgets the running job's clients, after a sign-in
// changed an account, so the job opens each folder once more. The caller
// holds c.mu.
func (c *Core) restartJobFsLocked() {
	if c.jobFs != nil {
		c.jobFs = map[string]fs.Fs{}
	}
}

// keepListing keeps the indexer's listing of f for this job's mirroring.
func (c *Core) keepListing(f fs.Fs, l *listing) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobFs != nil { // in a job
		c.listed, c.listedFs, c.listedAt = l, f, time.Now()
	}
}

// listingFresh is how old a kept listing may be. Mirroring trusts it for
// what to copy and for where the secondaries are, so it must be about as
// recent as a listing made for mirroring itself would be by the time the
// copying ends.
const listingFresh = 2 * time.Minute

// takeListing returns the listing keepListing kept, once, if it is of f
// and recent.
func (c *Core) takeListing(f fs.Fs) *listing {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.listed
	if c.listedFs != f || time.Since(c.listedAt) > listingFresh {
		l = nil
	}
	c.listed, c.listedFs = nil, nil
	return l
}

// fsKey names a folder for jobFs.
func fsKey(s source) string {
	r := s.Remote
	if r == localPrimary {
		r = ""
	}
	return r + "\x00" + s.Folder
}

// openJobSource opens a folder, reusing the client the running job
// already opened for it. A switch of the primary touches the same two
// folders as primary, secondary and lease holder in turn; one client per
// folder saves a sign-in and the folder lookups each time, and keeps the
// same folder from having two Proton clients renewing one session.
// (Different Proton folders still get a client each.) Out of a job, or
// once it ends, each call opens afresh; after an account is signed in
// again, each folder is opened afresh once more (restartJobFsLocked).
func (c *Core) openJobSource(ctx context.Context, s source) (fs.Fs, error) {
	k := fsKey(s)
	c.mu.Lock()
	if f := c.jobFs[k]; f != nil {
		c.mu.Unlock()
		return f, nil
	}
	c.mu.Unlock()
	// The client outlives the job that opens it (the library's is kept),
	// and rclone keeps the context it was opened with to renew its
	// sign-in: a canceled one fails every renewal once the token expires.
	// The open itself still ends with the job: a cancel returns at once,
	// and a client that arrives later is dropped.
	type opened struct {
		f   fs.Fs
		err error
	}
	ch := make(chan opened, 1)
	open := openSource
	go func() {
		f, err := open(context.WithoutCancel(ctx), s)
		ch <- opened{f, err}
	}()
	var f fs.Fs
	select {
	case <-ctx.Done():
		go func() { // shut down, so a late Proton client doesn't renew the session too
			if o := <-ch; o.err == nil {
				if sh, ok := o.f.(fs.Shutdowner); ok {
					_ = sh.Shutdown(context.Background())
				}
			}
		}()
		return nil, ctx.Err()
	case o := <-ch:
		if o.err != nil {
			return nil, o.err
		}
		f = o.f
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobFs != nil {
		if g := c.jobFs[k]; g != nil {
			return g, nil
		}
		c.jobFs[k] = f
	}
	return f, nil
}

// Prepare gets ready to stream a file, such as the selected track or the
// next one in the queue, by looking up its cloud object in the
// background.
func (c *Core) Prepare(fileID string) { c.stream.prepare(fileID) }

// removeStaleDBs deletes index files left by earlier restores. It runs at
// start-up, when no app connection can still have them open.
func removeStaleDBs(dataDir, current string) {
	matches, _ := filepath.Glob(filepath.Join(dataDir, "library*.sqlite*"))
	for _, m := range matches {
		base := filepath.Base(m)
		if base == current || base == current+"-wal" || base == current+"-shm" {
			continue
		}
		_ = os.Remove(m)
	}
}

// removeTemps removes what writes cut short by a quit left in the data
// folder: snapshots and restores being written. It runs at start-up,
// before any job.
func removeTemps(dataDir string) {
	for _, pat := range []string{"snapshots/*.tmp", "snapshots/*.tmp-*", "snapshots/*.restore", "*.download", "art/*.download", "*.tmp", "*.tmp-journal", "cache/*/*/*.tmp"} {
		old, _ := filepath.Glob(filepath.Join(dataDir, filepath.FromSlash(pat)))
		for _, p := range old {
			_ = os.Remove(p)
		}
	}
}

// Close stops a running job, waits for it, stops the streaming endpoint
// and closes the index.
func (c *Core) Close() error {
	c.mu.Lock()
	c.closed = true
	if c.retry != nil {
		c.retry.Stop()
	}
	done := c.jobDone
	if c.cancel != nil {
		c.cancel()
	}
	c.stopHashPassLocked()
	c.mu.Unlock()
	if done != nil {
		<-done
	}
	c.waitHashPass()
	c.stream.close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db != nil {
		return c.db.Close()
	}
	return nil
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	// On disk before the rename, so a power cut never leaves an empty
	// file under the name.
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir flushes a folder's entries to disk, so a rename in it lasts a
// power cut. It is best effort: not every file system allows it.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
