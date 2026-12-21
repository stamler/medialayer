package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
)

// The Sync of the Library's Sources by the rules of docs/library-spec.md
// (internal/library). The core gives the engine what it needs from this
// device:
//
//   - The Catalog: catalog.sqlite in the data directory, also kept in the
//     Primary's .medialayer, so another device that takes the sync lock
//     goes on from it. The first time, it is made from the index: each
//     track keeps the index's file id, and its File Hash is read from the
//     Primary's file at the first Sync that needs it.
//   - The facts of each file it read (hashes, audio hash, tags), kept in
//     facts.json.gz by folder, path, size and modification time, so a file
//     is read once; and the Host Helper's Inventory on an SMB share.
//   - When each file was first seen as it is (settle.json), for rule 3.
//
// The old checks of each Secondary (not the Primary, not inside it, the
// same Library and generation) still run first, and member.json and the
// copy of .medialayer still follow each Sync.

const (
	catalogFile   = "catalog.sqlite"
	factsFile     = "facts.json.gz"
	settleFile    = "settle.json"
	maxFacts      = 250_000
	probeBudget   = 20 * time.Minute // reading files for facts, in one Sync
	settleRecheck = library.SettleTime + 30*time.Second
)

// ---- File facts ----

// factsSaveEvery is how many reads go between the saves of the facts
// store during a Sync; the journal keeps each read in between. A var
// for tests.
var factsSaveEvery = 200

type factEntry struct {
	SHA256  string            `json:"s,omitempty"`
	SHA1    string            `json:"s1,omitempty"`
	MD5     string            `json:"m,omitempty"`
	Audio   string            `json:"a,omitempty"`
	Decodes library.Tri       `json:"d,omitempty"`
	Format  string            `json:"f,omitempty"`
	Tags    map[string]string `json:"t,omitempty"`
}

// factStore keeps what this device read of files, by folder, path, size
// and modification time. Each read also goes at once to a journal beside
// the store (record), so a quit or a crash before the next save loses
// none: a file is downloaded to be read once.
type factStore struct {
	mu      sync.Mutex
	saveMu  sync.Mutex // one save at a time: they share a temporary file
	path    string
	m       map[string]factEntry
	seen    map[string]bool
	dirty   bool
	journal *os.File // appended to under mu; nil until the first record
}

// journalLine is one record of the journal.
type journalLine struct {
	K string    `json:"k"`
	E factEntry `json:"e"`
}

// The journal, and the one a save in progress (or one that failed) took
// over; both are replayed on open, and the second is removed once the
// store holding its records is written.
func (st *factStore) journalPath() string    { return st.path + ".journal" }
func (st *factStore) oldJournalPath() string { return st.path + ".journal.old" }

func factKey(folder, p string, size int64, mt time.Time) string {
	return fmt.Sprintf("%s\x00%s\x00%d\x00%d", folder, p, size, mt.UnixNano())
}

func openFacts(p string) *factStore {
	st := loadFacts(p)
	st.replay()
	return st
}

func loadFacts(p string) *factStore {
	st := &factStore{path: p, m: map[string]factEntry{}, seen: map[string]bool{}}
	f, err := os.Open(p)
	if err != nil {
		return st
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err == nil {
		err = json.NewDecoder(gz).Decode(&st.m)
	}
	if err != nil {
		fs.Errorf(nil, "%s: %v", factsFile, err)
		st.m = map[string]factEntry{}
	}
	return st
}

// replay adds the journals' records, which a save hadn't written yet.
func (st *factStore) replay() {
	for _, p := range []string{st.oldJournalPath(), st.journalPath()} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range bytes.Split(b, []byte("\n")) {
			var l journalLine
			if len(line) == 0 || json.Unmarshal(line, &l) != nil || l.K == "" {
				continue // a line cut short by a crash
			}
			st.m[l.K], st.seen[l.K], st.dirty = l.E, true, true // recent: a prune keeps it
		}
	}
}

// record keeps what was read of a file, and writes it to the journal at
// once.
func (st *factStore) record(folder string, f library.File) {
	if f.Hashes.SHA256 == "" {
		return
	}
	k := factKey(folder, f.Path, f.Size, f.ModTime)
	e := factEntry{SHA256: f.Hashes.SHA256, SHA1: f.Hashes.SHA1, MD5: f.Hashes.MD5, Audio: f.AudioHash,
		Decodes: f.Decodes, Format: f.Format, Tags: f.Tags}
	b, err := json.Marshal(journalLine{K: k, E: e})
	st.mu.Lock()
	defer st.mu.Unlock()
	st.m[k], st.seen[k], st.dirty = e, true, true
	if err == nil {
		st.appendLocked(b)
	}
}

// appendLocked writes a journal line. The caller holds mu.
func (st *factStore) appendLocked(b []byte) {
	var err error
	line := append(b, '\n')
	if st.journal == nil {
		if st.journal, err = os.OpenFile(st.journalPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			st.journal = nil
			fs.Errorf(nil, "%s: %v", st.journalPath(), err)
			return
		}
		// A line a crash cut short ends with no newline: this one starts
		// on its own line all the same.
		line = append([]byte{'\n'}, line...)
	}
	if _, err := st.journal.Write(line); err != nil {
		fs.Errorf(nil, "%s: %v", st.journalPath(), err)
	}
}

// closeJournal closes the journal file, if open. The caller holds mu.
func (st *factStore) closeJournalLocked() {
	if st.journal != nil {
		_ = st.journal.Close()
		st.journal = nil
	}
}

// moved keeps what was read of a file for its new path, if its size
// is the same, and reports whether it had any.
func (st *factStore) moved(folder, from string, size int64, mt time.Time, to string, toSize int64, toMt time.Time) bool {
	if size != toSize {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	e, ok := st.m[factKey(folder, from, size, mt)]
	if !ok {
		return false
	}
	k := factKey(folder, to, toSize, toMt)
	st.m[k], st.seen[k], st.dirty = e, true, true
	if b, err := json.Marshal(journalLine{K: k, E: e}); err == nil {
		st.appendLocked(b) // kept at once, as record
	}
	return true
}

// save writes the store. prune, once every Source was looked up, first
// drops what this Sync did not see when the store has grown too big.
func (st *factStore) save(prune bool) (err error) {
	st.saveMu.Lock()
	defer st.saveMu.Unlock()
	st.mu.Lock()
	if !st.dirty {
		st.mu.Unlock()
		return nil
	}
	defer func() {
		if err != nil {
			st.mu.Lock()
			st.dirty = true // tried again by the next save
			st.mu.Unlock()
		}
	}()
	if prune && len(st.m) > maxFacts {
		for k := range st.m {
			if !st.seen[k] {
				delete(st.m, k)
			}
		}
	}
	// The journal's records are all in st.m now: it becomes the old
	// journal, removed once the store is written, and records from now on
	// start a new one. An old journal still there (a save that failed)
	// keeps its records, with this one's after them.
	st.closeJournalLocked()
	if jb, jerr := os.ReadFile(st.journalPath()); jerr == nil {
		if _, oerr := os.Stat(st.oldJournalPath()); oerr == nil {
			if f, err := os.OpenFile(st.oldJournalPath(), os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, werr := f.Write(append([]byte{'\n'}, jb...)) // after a line cut short
				if cerr := f.Close(); werr == nil && cerr == nil {
					_ = os.Remove(st.journalPath())
				}
			}
		} else {
			_ = os.Rename(st.journalPath(), st.oldJournalPath())
		}
	}
	b, err := json.Marshal(st.m)
	st.dirty = false
	st.mu.Unlock()
	if err != nil {
		return err
	}
	var buf strings.Builder
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(b); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := writeFileAtomic(st.path, []byte(buf.String())); err != nil {
		return err
	}
	_ = os.Remove(st.oldJournalPath()) // its records are in the store now
	return nil
}

// folderFacts are a factStore's facts for one folder, as an Inventory.
type folderFacts struct {
	st     *factStore
	folder string
}

func (x folderFacts) Lookup(p string, size int64, mt time.Time) (library.File, bool, bool) {
	k := factKey(x.folder, p, size, mt)
	x.st.mu.Lock()
	e, ok := x.st.m[k]
	if ok {
		x.st.seen[k] = true
	}
	x.st.mu.Unlock()
	if !ok {
		return library.File{}, false, false
	}
	return library.File{Path: p, Size: size, ModTime: mt, Hashes: library.Hashes{SHA256: e.SHA256, SHA1: e.SHA1, MD5: e.MD5},
		AudioHash: e.Audio, Decodes: e.Decodes, Format: e.Format, Tags: e.Tags}, false, true
}

// chainFacts asks each Inventory in turn.
type chainFacts []library.Facts

func (c chainFacts) Lookup(p string, size int64, mt time.Time) (library.File, bool, bool) {
	for _, x := range c {
		if f, fresh, ok := x.Lookup(p, size, mt); ok {
			return f, fresh, ok
		}
	}
	return library.File{}, false, false
}

// storeProbed records in db the audio hash and SHA-256 of fl, a file on
// the Primary read whole, where the index has its row.
func storeProbed(db *index.DB, fl library.File) bool {
	stored := false
	set := func(ok bool, err error) {
		if err != nil {
			fs.Errorf(nil, "index: %s: %v", fl.Path, err)
		}
		stored = stored || ok
	}
	mtime := fl.ModTime.UnixMilli()
	if sha, err := hex.DecodeString(fl.AudioHash); err == nil && len(sha) == sha256.Size {
		set(db.SetAudioSHA(fl.Path, fl.Size, mtime, sha))
	}
	if sha, err := hex.DecodeString(fl.Hashes.SHA256); err == nil && len(sha) == sha256.Size {
		set(db.SetFileSHA(fl.Path, fl.Size, mtime, sha))
	}
	// Each one stored marks the index changed with it, so it goes out
	// with the next index version.
	return stored
}

// ---- Reading a file ----

// coreProber reads a file once for the engine: its SHA-256, SHA-1 and
// MD5, and for an Audio File its format, tags and audio hash. A file
// that is not on a local disk is downloaded to a temporary file first, so
// the network is read once.
type coreProber struct{ tmp string }

func (p coreProber) Probe(ctx context.Context, o fs.Object) (library.File, error) {
	local := ""
	if o.Fs().Features().IsLocal {
		local = filepath.Join(o.Fs().Root(), filepath.FromSlash(o.Remote()))
	}
	var sums fileSums
	if local == "" {
		if err := os.MkdirAll(p.tmp, 0o700); err != nil {
			return library.File{}, err
		}
		tf, err := os.CreateTemp(p.tmp, "read-*"+path.Ext(o.Remote()))
		if err != nil {
			return library.File{}, err
		}
		local = tf.Name()
		defer func() { _ = os.Remove(local) }()
		err = func() error {
			defer func() { _ = tf.Close() }()
			rc, err := o.Open(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = rc.Close() }()
			s256, s1, m5 := sha256.New(), sha1.New(), md5.New()
			if _, err := io.Copy(io.MultiWriter(tf, s256, s1, m5), ctxReader{ctx, rc}); err != nil {
				return err
			}
			sums = fileSums{hex.EncodeToString(s256.Sum(nil)), hex.EncodeToString(s1.Sum(nil)), hex.EncodeToString(m5.Sum(nil))}
			return nil
		}()
		if err != nil {
			return library.File{}, err
		}
	} else {
		var err error
		if sums, err = sumFile(ctx, local); err != nil {
			return library.File{}, err
		}
	}
	f := library.File{Path: o.Remote(), Size: o.Size(), Hashes: library.Hashes{SHA256: sums.sha256, SHA1: sums.sha1, MD5: sums.md5},
		Decodes: library.Yes, Fresh: true}
	if !library.AudioName(o.Remote()) {
		return f, nil
	}
	lf, err := fs.NewFs(ctx, filepath.Dir(local))
	if err != nil {
		return f, err
	}
	lo, err := lf.NewObject(ctx, filepath.Base(local))
	if err != nil {
		return f, err
	}
	// The name of the original decides the format.
	lo = renamedObject{lo, o.Remote()}
	info, err := readInfo(ctx, lo)
	if err != nil {
		f.Decodes = library.No
		return f, nil
	}
	f.Format = libraryFormat(info.Format, info.BitDepth)
	f.Tags = map[string]string{}
	for _, t := range info.Tags {
		k := strings.ToLower(t.Key)
		if _, ok := f.Tags[k]; !ok {
			f.Tags[k] = t.Value
		}
	}
	a, err := hashAudio(ctx, lo)
	if err != nil {
		if ctx.Err() != nil {
			return f, ctx.Err()
		}
		f.Decodes = library.No
		return f, nil
	}
	f.AudioHash = hex.EncodeToString(a)
	return f, nil
}

// renamedObject is a local copy of a file that answers to the original's
// name, so the format is read from its extension.
type renamedObject struct {
	fs.Object
	name string
}

func (r renamedObject) Remote() string { return r.name }

// ---- The Catalog ----

func (c *Core) catalogPath() string { return filepath.Join(c.dataDir, catalogFile) }

// loadCatalog is the Catalog of the Library libraryID: the newer of the
// Primary's copy and this device's (by Saves), or one made from the
// index when there is neither. A copy that can't be read stops the Sync,
// rather than plan from an older Catalog: a Catalog without its
// Deletions Log would bring deleted tracks back.
func (c *Core) loadCatalog(ctx context.Context, f fs.Fs, libraryID string) (*library.Catalog, error) {
	var primary *library.Catalog
	o, err := f.NewObject(ctx, repoDir+"/"+catalogFile)
	switch {
	case errors.Is(err, fs.ErrorObjectNotFound):
	case err != nil:
		return nil, fmt.Errorf("the Primary's %s: %w", catalogFile, err)
	default:
		remote := filepath.Join(c.dataDir, "catalog-primary.sqlite")
		defer func() { _ = os.Remove(remote) }()
		if err := download(ctx, o, remote); err != nil {
			return nil, fmt.Errorf("read the Primary's %s: %w", catalogFile, err)
		}
		if primary, err = library.LoadCatalog(remote); err != nil {
			// Damaged on the Primary: this device's copy serves, if it has
			// one, and the next save writes over the damaged one.
			local, lerr := library.LoadCatalog(c.catalogPath())
			if lerr == nil && local.LibraryID == libraryID {
				fs.Errorf(f, "the Primary's %s can't be read (%v); using this device's", catalogFile, err)
				return local, nil
			}
			return nil, fmt.Errorf("the Primary's %s can't be read, and this device has no copy of it: %w", catalogFile, err)
		}
		if primary.LibraryID != libraryID {
			return nil, fmt.Errorf("the Primary's %s is of another Library (%s)", catalogFile, primary.LibraryID)
		}
	}
	local, err := library.LoadCatalog(c.catalogPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
		local = nil
	case err != nil:
		if primary == nil {
			return nil, fmt.Errorf("this device's %s: %w", catalogFile, err)
		}
		fs.Errorf(nil, "this device's %s: %v; using the Primary's", catalogFile, err)
		local = nil
	case local.LibraryID != libraryID:
		local = nil // another Library's, from before a switch of folder
	}
	switch {
	case primary != nil && (local == nil || primary.Saves >= local.Saves):
		return primary, nil
	case local != nil:
		return local, nil
	}
	return c.catalogFromIndex(libraryID)
}

// catalogFromIndex makes a Catalog from the index: a track for each file
// the index has on the Primary, with its file id, path, audio hash,
// format and tags, its File Hash where the index has one, and the time
// the index first saw it (added_at).
func (c *Core) catalogFromIndex(libraryID string) (*library.Catalog, error) {
	cat := library.NewCatalog(libraryID)
	db := c.currentDB()
	if db == nil {
		return cat, nil
	}
	now := time.Now().UnixMilli()
	rows, err := db.SQL().Query(`SELECT id, path, size, sha256, audio_sha256, format, COALESCE(bit_depth, 0),
		COALESCE(added_at, ?) FROM file WHERE missing = 0`, now)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, p, format string
		var size int64
		var sha, audio []byte
		var depth int
		var added int64
		if err := rows.Scan(&id, &p, &size, &sha, &audio, &format, &depth, &added); err != nil {
			_ = rows.Close()
			return nil, err
		}
		t := &library.Track{FileID: id, Path: p, Size: size, Format: libraryFormat(format, depth), Verified: true,
			AddedAt: time.UnixMilli(added).UTC()}
		if len(sha) == sha256.Size {
			t.Hashes.SHA256 = hex.EncodeToString(sha)
		}
		if len(audio) == sha256.Size {
			t.AudioHash = hex.EncodeToString(audio)
			t.Hashes.Audio = t.AudioHash
		}
		cat.Tracks[id] = t
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	tags, err := db.SQL().Query(`SELECT file_id, key, value FROM tag ORDER BY file_id, key, seq`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tags.Close() }()
	for tags.Next() {
		var id, k, v string
		if err := tags.Scan(&id, &k, &v); err != nil {
			return nil, err
		}
		t := cat.Tracks[id]
		if t == nil {
			continue
		}
		if t.Tags == nil {
			t.Tags = map[string]string{}
		}
		if k = strings.ToLower(k); t.Tags[k] == "" {
			t.Tags[k] = v
		}
	}
	return cat, tags.Err()
}

// saveCatalog keeps the Catalog on this device and on the Primary.
func (c *Core) saveCatalog(ctx context.Context, f fs.Fs, cat *library.Catalog) error {
	cat.Saves++
	if err := library.SaveCatalog(c.catalogPath(), cat); err != nil {
		return err
	}
	if err := upload(ctx, f, c.catalogPath(), repoDir+"/"+catalogFile); err != nil {
		if !isFull(err) {
			return err
		}
		fs.Errorf(f, "can't keep the Catalog on the full Primary: %v", err)
	}
	return nil
}

// ---- Settle ----

func (c *Core) loadSettle() *library.Settle {
	st := &library.Settle{}
	if b, err := os.ReadFile(filepath.Join(c.dataDir, settleFile)); err == nil {
		if err := json.Unmarshal(b, st); err != nil {
			fs.Errorf(nil, "%s: %v", settleFile, err)
			st = &library.Settle{}
		}
	}
	return st
}

func (c *Core) saveSettle(st *library.Settle) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(c.dataDir, settleFile), b)
}

// ---- One Sync ----

// sourceRank orders the Sources to copy from: the fastest first.
func sourceRank(t string) int {
	switch t {
	case "local":
		return 1
	case smbType:
		return 2
	case protonType:
		return 4
	}
	return 3
}

// pendingOp is a Trash view action that the next Sync does, under the
// sync lock and with fresh listings.
type pendingOp struct {
	Kind  string     `json:"kind"` // "delete", "restore", "empty" or "split"
	IDs   []string   `json:"ids,omitempty"`
	Trash []trashKey `json:"trash,omitempty"`
}

// trashKey names a deleted track by what does not change between
// Catalogs: an entry's id counts in the Catalog it came from only.
type trashKey struct {
	FileID    string    `json:"file_id"`
	DeletedAt time.Time `json:"deleted_at"`
}

// trashIDs are the entries of cat that keys name. An entry that is not
// there (another device emptied it, say) is an error: nothing is done.
func trashIDs(cat *library.Catalog, keys []trashKey) ([]int64, error) {
	var out []int64
	for _, k := range keys {
		found := false
		for _, d := range cat.Deletions {
			if d.FileID == k.FileID && d.DeletedAt.Equal(k.DeletedAt) && d.EmptiedAt.IsZero() {
				out = append(out, d.ID)
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New("a track in the Trash changed since the Trash was shown; look again and retry")
		}
	}
	return out, nil
}

// errSyncStopped is a Sync that rule 1 stopped: nothing was changed.
var errSyncStopped = errors.New("the Sync stopped")

// errNoHash: a track whose file MediaLayer has not read can't be deleted
// yet, as its copies could not be found again.
var errNoHash = errors.New("MediaLayer hasn't read this file yet; try again after the next sync")

// engineSync is one Sync of the Library by the rules: the Primary f and
// the checked Secondaries. It returns whether it wrote to the Primary.
func (c *Core) engineSync(ctx context.Context, f fs.Fs, repo *repoRecord, targets []target) (_ bool, syncErr error) {
	c.mu.Lock()
	primary := source{ID: c.primaryID(), Remote: c.primaryRemote(), Folder: c.settings.Folder}
	device := c.settings.DeviceID
	op := c.pendingOp
	c.pendingOp = nil
	approved := c.approvedPause
	c.approvedPause = ""
	// Kept in requests.json until this Sync is over, so a quit during it
	// forgets neither.
	c.opInFlight, c.pauseInFlight = op, approved
	answered := c.answeredLocked() // the move answers this Sync uses
	outside := 0
	recent, _ := recentSince(c.settings.OutsideRecent, time.Now().Add(-massWindow))
	for _, r := range recent {
		outside += r.Changes
	}
	c.mu.Unlock()
	if primary.Remote == localPrimary {
		primary.Remote = ""
	}
	// A Trash view action waits for the next Sync if this one ends before
	// it is begun, or is stopped (a quit) before its Catalog is saved.
	// So does the yes to a pause, when the Sync is stopped.
	opBegun, opDone := false, false
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		stopped := ctx.Err() != nil
		if op != nil && c.pendingOp == nil && (!opBegun || stopped && !opDone) {
			c.pendingOp = op
			c.notice = "What you asked in the Trash waits for the next sync, as this one didn't get to it."
		}
		if stopped && approved != "" && c.approvedPause == "" {
			c.approvedPause = approved
		}
		if syncErr == nil {
			c.movesKeptLocked(answered) // their facts are kept: no need to keep the answers
		}
		c.opInFlight, c.pauseInFlight = nil, ""
		c.keepRequestsLocked()
	}()
	cat, err := c.loadCatalog(ctx, f, repo.LibraryID)
	if err != nil {
		return false, fmt.Errorf("open the Catalog: %w", err)
	}
	facts := openFacts(filepath.Join(c.dataDir, factsFile))
	settle := c.loadSettle()
	settle.Window = c.settleWindow
	cfg := func(s source, fsys fs.Fs) library.SourceConfig {
		folder := fsKey(s)
		inv := chainFacts{folderFacts{facts, folder}}
		// The helper's inventory, where one runs: a share, or a disk of
		// this Mac (an external drive it ran on), so that a folder isn't
		// read whole again for hashes the helper made.
		if t := s.sourceType(); t == smbType || t == "local" {
			if h := HostFacts(ctx, fsys, ""); h != nil {
				inv = chainFacts{h, inv[0]}
			}
		}
		return library.SourceConfig{ID: s.ID, Fs: fsys, Rules: s.pathRules(), Writable: true, Rank: sourceRank(s.sourceType()),
			ClockOK: true, Inventory: inv, TrustListedSHA1: s.sourceType() != protonType, LibraryID: repo.LibraryID}
	}
	// What a read cut short by a quit left behind: only a sync reads
	// there, and one runs at a time.
	tmp := filepath.Join(c.dataDir, "tmp")
	if old, err := filepath.Glob(filepath.Join(tmp, "read-*")); err == nil {
		for _, p := range old {
			_ = os.Remove(p)
		}
	}
	// Imports go a batch a sync, except while the user reviews an added
	// folder: the card lists them all.
	batch := importBatch
	c.mu.Lock()
	for _, s := range c.settings.Secondaries {
		if s.Adopt == adoptReview {
			batch = 0
		}
	}
	c.mu.Unlock()
	syncer := &library.Syncer{Catalog: cat, Primary: cfg(primary, f), Prober: coreProber{tmp: tmp},
		Settle: settle, Device: device, Writer: true, OutsideChanges: outside, ProbeBudget: probeBudget,
		MusicDir: library.MusicDir, ImportBatch: batch}
	syncer.Primary.Rank = 100 // copies come from a Secondary when one has the file
	syncer.BeforeWrite = checkLease
	syncer.Recovered = func(src string, n int) {
		c.mu.Lock()
		name := c.sourceLabelLocked(src)
		c.mu.Unlock()
		c.logActivity(ActivityRecover, fmt.Sprintf("Put back %d %s on %s that a sync cut short had left half moved",
			n, plural(n, "file", "files"), name))
	}
	folders := map[string]string{primary.ID: fsKey(primary)}
	skip := map[string][]string{} // kinds an added folder leaves out (adoptpart.go)
	for _, t := range targets {
		sc := cfg(t.s, t.dst)
		// The first Sync of a Secondary has no import limit; after it,
		// 100 a day, unless the user said yes today.
		sc.FirstSync = t.member.SyncedAt.IsZero()
		c.mu.Lock()
		imported, _ := recentSince(c.settings.ImportsRecent[t.s.ID], time.Now().Add(-massWindow))
		for _, r := range imported {
			sc.ImportsToday += r.Changes
		}
		sc.ImportsApproved = time.Since(c.settings.ImportsYes[t.s.ID]) < massWindow
		c.mu.Unlock()
		if t.s.Adopt == adoptApproved && len(t.s.AdoptSkip) > 0 {
			// Applied in part (adoptpart.go): as the settings were when
			// this Sync began, as a yes during it is for the next one.
			skip[t.s.ID] = slices.Clone(t.s.AdoptSkip)
			sc.ImportsOff = slices.Contains(t.s.AdoptSkip, ListImport)
		}
		syncer.Secondaries = append(syncer.Secondaries, sc)
		folders[t.s.ID] = fsKey(t.s)
	}
	db := c.currentDB()
	probed := 0
	onRead := c.onRead
	syncer.Probed = func(src string, fl library.File) {
		facts.record(folders[src], fl) // kept at once: a quit loses none
		if onRead != nil {
			onRead(fl.Path) // tests: once it is kept
		}
		// The store is saved as it goes too, so the journal stays short.
		if probed++; probed%factsSaveEvery == 0 {
			if err := facts.save(false); err != nil {
				fs.Errorf(nil, "%s: %v", factsFile, err)
			}
		}
		// The Primary's hashes go into the index too, as the hash pass
		// would put them (audiohash.go): its audio hash, and the file's
		// own SHA-256, which Proton doesn't list.
		if src == primary.ID && db != nil && !storeProbed(db, fl) && library.InMusic(fl.Path) {
			c.rememberChecked(fl) // no row yet: the index pass that lists it takes them
		}
	}
	movesRan := false
	syncer.BeforeReads = c.beforeReads(facts, folders[primary.ID], &movesRan)
	syncer.Reading = func(done, total int, p string) {
		c.setJob(func(j *jobStatus) {
			if done >= total { // back to listing the Sources
				j.Step, j.Done, j.Total, j.Current = "listing", 0, 0, ""
				return
			}
			j.Step, j.Done, j.Total, j.Current = "checking", int64(done), int64(total), path.Base(p)
		})
	}
	defer func() {
		if err := facts.save(true); err != nil {
			fs.Errorf(nil, "%s: %v", factsFile, err)
		}
	}()

	// plan lists the Sources and plans. The user's yes to a pause (and
	// not to another one that came up since) decides again with the yes.
	plan := func() (*library.Plan, library.Input, error) {
		c.setJob(func(j *jobStatus) { j.Step, j.Done, j.Total, j.Current = "listing", 0, 0, "" })
		movesRan = false
		pl, in, err := syncer.Plan(ctx)
		if err != nil {
			return nil, in, err
		}
		if key := pauseKey(pl); key != "" && key == approved {
			in.AcceptChanges, in.ContinueFewer = !pl.Stopped, pl.Stopped
			if pl, in, err = syncer.Decide(ctx, in); err != nil {
				return nil, in, err
			}
		}
		if err := c.saveSettle(settle); err != nil {
			fs.Errorf(nil, "%s: %v", settleFile, err)
		}
		if !movesRan {
			c.clearMovesQuestion() // nothing read, so nothing to ask
		}
		return pl, in, nil
	}
	pl, in, err := plan()
	if err != nil {
		return false, err
	}
	if pl.Stopped {
		if op != nil {
			opBegun = true // not kept: it would stop again
			c.mu.Lock()
			c.notice = "The sync stopped before it could do what you asked in the Trash, so nothing changed. Try again once the sync goes on."
			c.mu.Unlock()
		}
		c.reportPlan(pl, in, targets)
		return false, fmt.Errorf("%w: %s", errSyncStopped, pl.Reason)
	}
	c.mu.Lock()
	transfers := c.transfersLocked()
	c.mu.Unlock()
	var prog *applyProgress // the plan Apply is doing (newApplyProgress)
	env := library.Env{Fs: map[string]fs.Fs{primary.ID: f}, Prober: syncer.Prober, Transfers: transfers, Settle: settle,
		Moved: func(src string, from, to fs.Object) {
			had := facts.moved(folders[src], from.Remote(), from.Size(), from.ModTime(ctx), to.Remote(), to.Size(), to.ModTime(ctx))
			if src == primary.ID {
				c.movedChecked(from.Remote(), to.Remote())
				if had && library.InMusic(to.Remote()) {
					c.factsPendingSet() // a file read before: its facts moved
				}
			}
		},
		Before: func(ctx context.Context, a library.Action) error {
			if err := checkLease(ctx); err != nil {
				return err
			}
			if fileOp(a.Op) && a.Source != primary.ID {
				// It is changing: streams stop choosing it until it is synced.
				c.setMirror(a.Source, func(m *mirrorState) { m.wasSynced = false })
			}
			// The status line moves on to the next kind of work as it
			// starts, once the kind before it is done.
			if k := stepOf(a.Op); k != "" {
				c.setJob(func(j *jobStatus) {
					prog.started[k]++
					prog.at(j, k)
				})
			}
			return nil
		},
		Checked: func(src string, fl library.File) {
			// Kept at once, so the next Sync knows the files this one
			// uploaded even if the app quits before it saves anything.
			facts.record(folders[src], fl)
			if onRead != nil {
				onRead(fl.Path) // tests: once it is kept
			}
			if src == primary.ID {
				c.rememberChecked(fl) // for the index, once it lists the file
			}
		},
		Done: func(a library.Action) {
			c.setJob(func(j *jobStatus) {
				if k := stepOf(a.Op); k != "" {
					prog.done[k]++
					prog.at(j, k)
				}
				j.Current = path.Base(a.Path)
			})
		}}
	for _, t := range targets {
		env.Fs[t.s.ID] = t.dst
	}
	wrote := false
	// A Trash view action asked for since the last Sync: done on its own
	// first, from the saved Catalog, and the Sync then lists again and
	// plans from what it did.
	if op != nil {
		opBegun = true
		if op.Kind == "split" {
			// The tracks are written first; each file whose tracks all
			// are is then deleted, as Delete from Library does.
			// Only files that can be deleted after: their hashes known.
			var ids []string
			for _, id := range op.IDs {
				if t := c.catalogTrack(cat, id); t == nil || !t.Hashes.Known() {
					c.mu.Lock()
					c.notice = "Split into Tracks waits for a file MediaLayer hasn't read yet; try again after the next sync."
					c.mu.Unlock()
					continue
				}
				ids = append(ids, id)
			}
			done, err := c.splitFiles(ctx, f, ids)
			if len(ids) > 0 {
				wrote = true // tracks, if only some; the Sync lists again
			}
			if ctx.Err() != nil {
				// Stopped: nothing is deleted, and the split waits for the
				// next Sync, which keeps the tracks already written.
				opBegun = false
				return wrote, ctx.Err()
			}
			if err != nil {
				fs.Errorf(nil, "split: %v", err)
				c.mu.Lock()
				c.notice = "Split into Tracks stopped: " + err.Error()
				c.mu.Unlock()
			}
			op = &pendingOp{Kind: "delete", IDs: done}
		}
		extra, err := c.trashOp(cat, in, op, device)
		// Only a stop while its actions are done or saved keeps it for
		// the next Sync; one that failed or had nothing to do is over.
		opDone = err != nil || len(extra) == 0
		if err != nil {
			c.mu.Lock()
			c.notice = err.Error()
			c.mu.Unlock()
		} else if len(extra) > 0 {
			for _, a := range extra {
				if a.Source == primary.ID && fileOp(a.Op) {
					wrote = true
				}
			}
			p, step := newApplyProgress(extra)
			prog = p
			c.setJob(func(j *jobStatus) { p.show(j, step); j.Current, j.Waiting = "", 0 })
			r, err := library.Apply(ctx, env, &library.Plan{Actions: extra, Catalog: cat}, primary.ID)
			if r != nil {
				c.logApplied(r.Done)
			}
			if err != nil {
				c.mu.Lock()
				c.notice = "What you asked in the Trash couldn't be finished, so the next sync puts back anything it moved. Try again then. (" + err.Error() + ")"
				c.mu.Unlock()
				return wrote, err
			}
			for id, err := range r.Failed {
				fs.Errorf(nil, "%s: %v", id, err)
				c.mu.Lock()
				c.notice = "Part of what you asked in the Trash failed on one source; the next sync tries again there. (" + err.Error() + ")"
				c.mu.Unlock()
			}
			if err := c.saveCatalog(ctx, f, cat); err != nil {
				return wrote, fmt.Errorf("save the Catalog: %w", err)
			}
			opDone = true
			syncer.Catalog = cat
			if pl, in, err = plan(); err != nil {
				return wrote, err
			}
			if pl.Stopped {
				c.reportPlan(pl, in, targets)
				return wrote, fmt.Errorf("%w: %s", errSyncStopped, pl.Reason)
			}
		}
	}
	// A folder added with files in it (Adopt): until the user says yes,
	// nothing changes on it and nothing is imported from it. The plan is
	// made again as if it were empty, so nothing is imported or taken
	// from it, and its own actions are dropped; the card shows the first
	// plan. While files there are still to be read,
	// it waits without asking: a file not yet read may be a copy that a
	// rename puts in place, where the plan would otherwise upload.
	c.mu.Lock()
	adopting := map[string]bool{}
	for _, s := range c.settings.Secondaries {
		if s.Adopt == adoptReview {
			adopting[s.ID] = true
		}
	}
	c.mu.Unlock()
	empty := map[string]bool{} // added empty: filled as any new copy
	for _, s := range in.Secondaries {
		if adopting[s.ID] && s.Online && s.ListErr == nil && len(s.Files) == 0 {
			delete(adopting, s.ID)
			empty[s.ID] = true
		}
	}
	report := *pl                   // what reportPlan shows: the held actions too
	adoptHeld := map[string]bool{}  // paused for the user's yes
	adoptWaits := map[string]bool{} // waits for reads
	if len(adopting) > 0 {
		occupied := map[string]bool{} // source and path key of each file there
		for _, s := range in.Secondaries {
			if adopting[s.ID] {
				for _, f := range s.Files {
					occupied[s.ID+"\x00"+s.Rules.Key(f.Path)] = true
				}
			}
		}
		rules := map[string]library.PathRules{}
		for _, s := range in.Secondaries {
			rules[s.ID] = s.Rules
		}
		for _, a := range pl.Actions {
			id := a.Source
			if a.Op == library.OpImport || a.Op == library.OpRestore {
				id = a.From.Source
			}
			if !adopting[id] {
				continue
			}
			// A copy to a free path changes nothing the folder held. A
			// file not yet read, or not yet settled (rule 3: new files
			// all are, at first), may be one a rename puts in place.
			switch {
			case a.Op == library.OpNeedFacts || a.Op == library.OpWait && a.Rule == 3:
				adoptWaits[id] = true
			case a.Op == library.OpRestore:
				adoptHeld[id] = true
			case a.Op == library.OpImport || a.Op == library.OpTrash || a.Op == library.OpMove ||
				a.Op == library.OpCopy && occupied[id+"\x00"+rules[id].Key(a.To)]:
				adoptHeld[id] = true
			}
		}
		if len(adoptHeld)+len(adoptWaits) > 0 {
			again := in
			again.Secondaries = nil
			for _, s := range in.Secondaries {
				if adoptHeld[s.ID] || adoptWaits[s.ID] {
					cp := *s
					cp.Files, cp.Trash, cp.ImportsOff = nil, nil, true
					s = &cp
				}
				again.Secondaries = append(again.Secondaries, s)
			}
			if pl, _, err = syncer.Decide(ctx, again); err != nil {
				return wrote, err
			}
			var keep []library.Action
			for _, a := range pl.Actions {
				if !adoptHeld[a.Source] && !adoptWaits[a.Source] {
					keep = append(keep, a)
				}
			}
			pl.Actions = keep
			// The card shows the first plan for the held folders, and
			// what this one does for every other source.
			var shown []library.Action
			for _, a := range report.Actions {
				id := a.Source
				if a.Op == library.OpImport || a.Op == library.OpRestore {
					id = a.From.Source
				}
				if adoptHeld[id] || adoptWaits[id] {
					shown = append(shown, a)
				}
			}
			for _, a := range keep {
				if a.Op == library.OpImport || a.Op == library.OpRestore {
					if adoptHeld[a.From.Source] || adoptWaits[a.From.Source] {
						continue
					}
				}
				shown = append(shown, a)
			}
			report.Actions = shown
			for id := range adoptWaits {
				pl.States[id] = library.StateIncomplete // read, then asked
			}
			for id := range adoptHeld {
				if !adoptWaits[id] {
					pl.States[id] = library.StatePaused
				}
			}
		}
	}
	// An added folder applied in part: the kinds the user left out wait
	// for the card again (adoptpart.go).
	leftOut := leaveOut(pl, &report, in, skip)
	for _, s := range in.Secondaries {
		if skip[s.ID] != nil && s.Online && s.ListErr == nil {
			// Imports left out show only as not imported: whatever is
			// left, a folder this Sync reached is reviewed again, and with
			// nothing left it syncs on as any other.
			leftOut[s.ID] = true
		}
	}
	// A demoted primary (ReviewFirst): anything the Sync would remove or
	// replace there was changed on it since the last check, so its
	// actions wait for the user's yes (Approve).
	c.mu.Lock()
	strict := c.settings.ReviewFirst
	c.mu.Unlock()
	held := false
	if strict != "" {
		occupied := map[string]bool{} // the paths that hold a file there
		for _, s := range in.Secondaries {
			if s.ID == strict {
				for _, f := range s.Files {
					occupied[s.Rules.Key(f.Path)] = true
				}
				for _, a := range pl.Actions {
					if a.Source == strict && (a.Op == library.OpTrash || a.Op == library.OpMove ||
						(a.Op == library.OpCopy && occupied[s.Rules.Key(a.To)])) {
						held = true
					}
				}
			}
		}
		var keep []library.Action
		for _, a := range pl.Actions {
			if !held || a.Source != strict {
				keep = append(keep, a)
			}
		}
		pl.Actions = keep
		if held {
			pl.States[strict] = library.StatePaused
		}
	}
	p, step := newApplyProgress(pl.Actions)
	prog = p
	waiting := 0
	for _, a := range pl.Actions {
		if a.Op == library.OpWait && a.Rule == 18 {
			waiting++ // the next batches' imports
		}
	}
	c.setJob(func(j *jobStatus) {
		p.show(j, step)
		j.Current, j.Waiting = "", int64(waiting)
	})
	for _, a := range pl.Actions {
		if a.Source == primary.ID && fileOp(a.Op) {
			wrote = true
		}
	}
	if len(pl.Of(library.OpImport)) > 0 {
		// The Sync at the end of a Move or Promote job too: its import
		// is tried again if it fails.
		c.mu.Lock()
		c.syncing = true
		c.mu.Unlock()
	}
	res, err := library.Apply(ctx, env, pl, primary.ID)
	if err := c.saveSettle(settle); err != nil { // what Apply wrote is Settled
		fs.Errorf(nil, "%s: %v", settleFile, err)
	}
	if res != nil {
		c.logApplied(res.Done)
		c.mu.Lock()
		if c.activityFailed == nil {
			c.activityFailed = map[string]string{}
		}
		for id, ferr := range res.Failed {
			// Once for a source that keeps failing the same way.
			msg := fmt.Sprintf("Couldn't finish syncing %s: %v", c.sourceLabelLocked(id), ferr)
			if c.activityFailed[id] != msg {
				c.activityFailed[id] = msg
				c.logActivity(ActivityError, msg)
			}
		}
		for id := range c.activityFailed {
			if res.Failed[id] == nil {
				delete(c.activityFailed, id)
			}
		}
		c.mu.Unlock()
	}
	if err != nil {
		// A lost lock stops Apply: err wraps both ErrStopped and the
		// lock's error, which the job's end looks for.
		return wrote, err
	}
	c.setJob(func(j *jobStatus) { j.Step, j.Done, j.Total, j.Current = "saving", 0, 0, "" })
	if err := c.saveCatalog(ctx, f, pl.Catalog); err != nil {
		return wrote, fmt.Errorf("save the Catalog: %w", err)
	}
	// What copies cut short left behind goes, under the lock.
	for _, src := range append([]*library.Source{in.Primary}, in.Secondaries...) {
		fsys := env.Fs[src.ID]
		if fsys == nil || res.Failed[src.ID] != nil || adoptHeld[src.ID] || adoptWaits[src.ID] {
			continue
		}
		for _, p := range src.Leftovers {
			if err := checkLease(ctx); err != nil {
				return wrote, err
			}
			if o, err := fsys.NewObject(ctx, p); err == nil {
				if err := o.Remove(ctx); err != nil {
					fs.Errorf(o, "remove a copy cut short: %v", err)
				}
			}
		}
	}
	c.mu.Lock()
	c.lastPlan = &lastSync{cat: pl.Catalog, in: in, at: time.Now(), pl: pl}
	if strict != "" && !held && res.Failed[strict] == nil && pl.States[strict] == library.StateSynced &&
		c.settings.ReviewFirst == strict {
		// The demoted primary is a copy of the Library again: from now on
		// it syncs as any Secondary.
		c.settings.ReviewFirst = ""
		_ = c.saveSettings()
	}
	for i := range c.settings.Secondaries {
		// An added folder that is a synced copy now syncs as any other.
		s := &c.settings.Secondaries[i]
		if leftOut[s.ID] && res.Failed[s.ID] == nil {
			// The rest was applied: what was left out is reviewed again.
			s.Adopt, s.AdoptSkip = adoptReview, nil
			_ = c.saveSettings()
			continue
		}
		if s.Adopt != "" && (empty[s.ID] || !adoptHeld[s.ID] && !adoptWaits[s.ID] && res.Failed[s.ID] == nil &&
			pl.States[s.ID] == library.StateSynced) {
			s.Adopt, s.AdoptSkip = "", nil
			_ = c.saveSettings()
		}
	}
	if syncer.OutOfTime {
		c.settleAgain = true // more to read: the next Sync goes on soon
	}
	// Outside changes count once, in the Sync that takes them; while
	// they wait for the user, they are not counted again.
	if pl.OutsideChanges > 0 && pl.States[primary.ID] != library.StatePaused {
		c.settings.OutsideRecent = append(recent, recentChange{At: time.Now().UTC(), Changes: pl.OutsideChanges})
		_ = c.saveSettings()
	}
	imports := map[string]int{}
	for _, a := range res.Done {
		if a.Op == library.OpImport {
			imports[a.From.Source]++
		}
	}
	for id, n := range imports {
		if c.settings.ImportsRecent == nil {
			c.settings.ImportsRecent = map[string][]recentChange{}
		}
		kept, _ := recentSince(c.settings.ImportsRecent[id], time.Now().Add(-massWindow))
		c.settings.ImportsRecent[id] = append(kept, recentChange{At: time.Now().UTC(), Changes: n})
	}
	if len(imports) > 0 {
		_ = c.saveSettings()
	}
	if pl.MoreImports && len(imports) > 0 {
		c.moreImports = true // the next batch
	}
	for _, a := range pl.Actions {
		if a.Op == library.OpWait && a.Rule == 3 {
			c.settleAgain = true // a file to look at again once Settled
		}
	}
	if len(adoptWaits) > 0 {
		c.settleAgain = true // an added folder's files, read or settled next
	}
	c.mu.Unlock()
	report.States = pl.States
	c.mu.Lock()
	c.adoptHeld = adoptHeld
	c.mu.Unlock()
	c.reportPlan(&report, in, targets, res)
	c.mu.Lock()
	c.adoptHeld = nil
	c.mu.Unlock()
	return wrote, nil
}

// applyProgress counts the file changes of a plan by kind (stepOf), so
// the status line names the kind of work going on and counts only it,
// each from 0 to its own total, and not every change the sync makes.
// Its counts change only inside setJob, under Core.mu.
type applyProgress struct {
	total, done map[string]int64
	started     map[string]int64 // transfers begun (Before), by kind
}

// newApplyProgress counts actions' file changes; first is the kind the
// plan starts with.
func newApplyProgress(actions []library.Action) (p *applyProgress, first string) {
	p = &applyProgress{total: map[string]int64{}, done: map[string]int64{}, started: map[string]int64{}}
	for _, a := range actions {
		if k := stepOf(a.Op); k != "" {
			p.total[k]++
			if first == "" {
				first = k
			}
		}
	}
	return p, first
}

// show puts kind k's counts in j.
func (p *applyProgress) show(j *jobStatus, k string) {
	j.Step, j.Done, j.Total = k, p.done[k], p.total[k]
}

// at shows kind k, work of which starts or ends. Imports and copies
// overlap where one kind's run ends and the other's begins: while
// transfers of the kind shown are still going, the line keeps it, so it
// doesn't flip between the two. Any other kind runs alone, once the
// transfers before it are done, and shows at once.
func (p *applyProgress) at(j *jobStatus, k string) {
	if cur := j.Step; cur != k && transferStep(cur) && transferStep(k) && p.started[cur] > p.done[cur] {
		p.show(j, cur)
		return
	}
	p.show(j, k)
	// Its last transfer done, the other kind's under way take over.
	if o := otherTransfer(k); o != "" && p.started[k] <= p.done[k] && p.started[o] > p.done[o] {
		p.show(j, o)
	}
}

func otherTransfer(k string) string {
	switch k {
	case "importing":
		return "copying"
	case "copying":
		return "importing"
	}
	return ""
}

func transferStep(k string) bool { return k == "importing" || k == "copying" }

// stepOf is the job's Step for an action that changes a file:
// "importing" it to the Primary, "copying" it (a restore too),
// "renaming" it, "trashing" it or "purging" it from the Trash; "" for
// any other action.
func stepOf(op library.Op) string {
	switch op {
	case library.OpImport:
		return "importing"
	case library.OpCopy, library.OpRestore:
		return "copying"
	case library.OpMove:
		return "renaming"
	case library.OpTrash:
		return "trashing"
	case library.OpPurge:
		return "purging"
	}
	return ""
}

// fileOp reports an action that changes a file.
func fileOp(op library.Op) bool {
	switch op {
	case library.OpTrash, library.OpMove, library.OpCopy, library.OpImport, library.OpRestore, library.OpPurge:
		return true
	}
	return false
}

// reportPlan sets each Secondary's state from the plan.
func (c *Core) reportPlan(pl *library.Plan, in library.Input, targets []target, res ...*library.Result) {
	for _, t := range targets {
		id := t.s.ID
		// What the Secondary holds, by path, to tell a copy to an empty
		// path from a replace, and a replace that keeps the audio (a
		// retag) from one that does not.
		have := map[string]*library.File{}
		var rules library.PathRules
		for _, s := range in.Secondaries {
			if s.ID == id {
				rules = s.Rules
				for i := range s.Files {
					have[rules.Key(s.Files[i].Path)] = &s.Files[i]
				}
			}
		}
		var copies, replaces, tagOnly, trash, moves, imports, notImported, restores int
		var changes []PendingChange
		add := func(list, from, to, why string) {
			changes = append(changes, PendingChange{List: list, Path: from, To: to, Reason: why})
		}
		for _, a := range pl.Actions {
			if a.Op == library.OpImport && a.From.Source == id {
				imports++
				add(ListImport, a.From.Path, a.To, a.Reason)
			}
			if a.Op == library.OpRestore && a.From.Source == id {
				restores++
				add(ListRestore, a.From.Path, a.To, a.Reason)
			}
			if a.Source != id {
				continue
			}
			switch a.Op {
			case library.OpCopy:
				old := have[rules.Key(a.To)]
				switch {
				case old == nil:
					copies++
					add(ListCopy, "", a.To, a.Reason)
				case old.AudioHash != "" && old.AudioHash == a.Hashes.Audio:
					replaces++
					tagOnly++
					add(ListReplace, old.Path, a.To, "only retagged: "+a.Reason)
				default:
					replaces++
					add(ListReplace, old.Path, a.To, a.Reason)
				}
			case library.OpMove:
				moves++
				add(ListRename, a.Path, a.To, a.Reason)
			case library.OpTrash:
				trash++
				add(ListTrash, a.Path, "", a.Reason)
			case library.OpNotImported:
				notImported++
				add(ListNotImported, a.Path, "", a.Reason)
			}
		}
		var failed error
		if len(res) > 0 && res[0] != nil {
			failed = res[0].Failed[id]
		}
		st := pl.States[id]
		c.mu.Lock()
		pid := c.primaryID()
		primaryPaused := pl.States[pid] == library.StatePaused
		strict := c.settings.ReviewFirst == id
		adopt := c.adoptHeld[id]
		c.mu.Unlock()
		key := pauseKey(pl)
		kind, why := pauseWhy(pl, id, strict)
		if adopt && st == library.StatePaused && !pl.Stopped {
			kind, why = pauseReview, "this folder already held files when it was added, so nothing changes on it, and nothing is imported from it, until you apply the changes"
		}
		activity := waitsFor(pl, id, pid)
		c.setMirror(id, func(m *mirrorState) {
			m.pending, m.pauseKind, m.activity, m.wasSynced = key, kind, "", false
			m.copies, m.replaces, m.deletes, m.tagOnly = copies, replaces, trash, tagOnly
			m.moves, m.imports, m.notImported, m.restores, m.changes = moves, imports, notImported, restores, changes
			m.plan++
			m.err, m.limit = "", -1 // no daily limit: the rules pause instead
			switch {
			case pl.Stopped && kind == pauseLibrary:
				m.state, m.err = MirrorPaused, pl.Reason
			case pl.Stopped:
				m.state, m.err = MirrorError, "the sync stopped: "+pl.Reason
			case failed != nil:
				m.state, m.err = MirrorError, failed.Error()
			case st == library.StatePaused || primaryPaused:
				m.state, m.err = MirrorPaused, why
			case st == library.StateSynced:
				m.state, m.synced = MirrorSynced, time.Now().UTC()
			case st == library.StateIncomplete:
				m.state, m.err, m.activity = MirrorSyncing, incompleteWhy(pl, id), activity
			default:
				m.state, m.activity = MirrorSyncing, activity
			}
		})
	}
	// The Primary shows a pause of the Library too: with no Secondary,
	// it is the only place the user can see it and say yes.
	c.mu.Lock()
	pid := c.primaryID()
	c.mu.Unlock()
	kind, why := pauseWhy(pl, pid, false)
	key := pauseKey(pl)
	c.setMirror(pid, func(m *mirrorState) {
		m.pending, m.pauseKind, m.limit = key, kind, -1
		m.copies, m.replaces, m.deletes, m.tagOnly = 0, 0, 0, 0
		switch {
		case kind == pauseLibrary:
			m.state = MirrorPaused
			if pl.Stopped {
				m.err = pl.Reason
			} else {
				m.err = why
			}
		case pl.Stopped:
			m.state, m.err = MirrorError, "the sync stopped: "+pl.Reason
		default:
			m.state, m.err = "", ""
		}
	})
}

// What a pause waits for; each kind has its own yes (ApproveChanges).
const (
	pauseLibrary = "library" // rule 1's stop, or rule 10 or 11's pause
	pauseImports = "imports" // rule 18: more than a day's imports
	pauseReview  = "review"  // a demoted primary (ReviewFirst)
)

// pauseWhy says what a paused Source waits for first, and its kind.
func pauseWhy(pl *library.Plan, id string, strict bool) (kind, why string) {
	n := 0
	far := false
	for _, a := range pl.Actions {
		switch a.Op {
		case library.OpPause:
			n++
		case library.OpPrimaryRestore:
			far = true
		}
	}
	switch {
	case pl.Stopped && far:
		return pauseLibrary, pl.Reason
	case pl.Stopped:
		return "", pl.Reason
	case n > 0:
		return pauseLibrary, fmt.Sprintf("the audio of %d files on the primary changed outside MediaLayer in the last day, more than a sync takes without asking. Accept the changes to copy them", n)
	}
	for _, a := range pl.Actions {
		if a.Source == id && a.Op == library.OpPauseImports {
			return pauseImports, a.Reason
		}
	}
	if strict && pl.States[id] == library.StatePaused {
		return pauseReview, "this folder was the primary until recently, and files on it changed: the sync waits for your OK before it replaces or moves them"
	}
	return "", "the sync waits for you"
}

// incompleteWhy is the first reason a Secondary is incomplete.
func incompleteWhy(pl *library.Plan, id string) string {
	for _, a := range pl.Actions {
		if a.Source == id && (a.Op == library.OpIncomplete || a.Op == library.OpNotImported || a.Op == library.OpWait) && a.Reason != "" {
			return a.Path + ": " + a.Reason
		}
	}
	return ""
}

// waitsFor says what a Secondary not yet Synced waits for: files to read
// (ActivityChecking) or to settle (ActivitySettling), on it first, then
// on the Primary. It is "" when it waits for neither.
func waitsFor(pl *library.Plan, id, primary string) string {
	for _, src := range []string{id, primary} {
		settling := false
		for _, a := range pl.Actions {
			if a.Source != src {
				continue
			}
			if a.Op == library.OpNeedFacts {
				return ActivityChecking
			}
			if a.Op == library.OpWait && a.Rule == 3 { // rule 3: a file not yet Settled
				settling = true
			}
		}
		if settling {
			return ActivitySettling
		}
	}
	return ""
}

// pauseKey names what a plan waits for the user's yes to: rule 1's stop,
// or the files of a rule 10 or 11 pause. It is "" when nothing waits.
func pauseKey(pl *library.Plan) string {
	if pl.Stopped {
		return "stop\x00" + pl.Reason
	}
	var parts []string
	for _, a := range pl.Actions {
		if a.Op == library.OpPause {
			parts = append(parts, fmt.Sprintf("%d\x00%s\x00%s", a.Rule, a.FileID, a.Path))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x01")
}

// lastSync is the last Sync's Catalog and listings, for the Trash view.
type lastSync struct {
	pl  *library.Plan
	cat *library.Catalog
	in  library.Input
	at  time.Time
}

// trashOp does a Trash view action on the Catalog and returns the file
// actions it needs.
func (c *Core) trashOp(cat *library.Catalog, in library.Input, op *pendingOp, device string) ([]library.Action, error) {
	now := time.Now()
	switch op.Kind {
	case "delete":
		var ids []string
		for _, id := range op.IDs {
			t := c.catalogTrack(cat, id)
			if t == nil {
				return nil, fmt.Errorf("delete: no track %s in the Library", id)
			}
			if !t.Hashes.Known() {
				return nil, fmt.Errorf("delete %s: %w", t.Path, errNoHash)
			}
			ids = append(ids, t.FileID)
		}
		return library.Delete(cat, in.Primary.ID, ids, now, device)
	case "restore", "empty":
		ids, err := trashIDs(cat, op.Trash)
		if err != nil {
			return nil, err
		}
		if op.Kind == "restore" {
			return library.RestoreFromTrash(cat, in.Primary, in.Secondaries, ids, now)
		}
		in.Catalog = cat
		in.Now = now
		_, acts, err := library.EmptyTrash(in, ids, true)
		return acts, err
	}
	return nil, fmt.Errorf("unknown action %q", op.Kind)
}

// catalogTrack finds a track by the id the app knows: the index's file
// id, which is the Catalog's for a track the Catalog was made from, or
// else the path the index has for it.
func (c *Core) catalogTrack(cat *library.Catalog, id string) *library.Track {
	if t := cat.Tracks[cat.Resolve(id)]; t != nil {
		return t
	}
	db := c.currentDB()
	if db == nil {
		return nil
	}
	var p string
	if err := db.SQL().QueryRow(`SELECT path FROM file WHERE id = ?`, id).Scan(&p); err != nil {
		return nil
	}
	return cat.ByPath(p)
}

// ---- The Trash view, for the app ----

// TrashEntry is one deleted track in the Trash view.
type TrashEntry struct {
	ID        int64     `json:"id"`
	Path      string    `json:"path"`
	Title     string    `json:"title,omitempty"`
	Artist    string    `json:"artist,omitempty"`
	Album     string    `json:"album,omitempty"`
	Genre     string    `json:"genre,omitempty"`
	Composer  string    `json:"composer,omitempty"`
	DeletedAt time.Time `json:"deleted_at"`
	Device    string    `json:"device,omitempty"`
	// DaysLeft is how long the newest copy stays in a Trash.
	DaysLeft int `json:"days_left"`
	// Copies is how many Trashes hold it; Offline is set when no Source
	// with a copy can be reached, so Restore waits.
	Copies  int  `json:"copies"`
	Offline bool `json:"offline,omitempty"`
}

// Trash is the Trash view as the last Sync saw it.
func (c *Core) Trash() []TrashEntry {
	c.mu.Lock()
	last := c.lastPlan
	c.mu.Unlock()
	out := []TrashEntry{}
	if last == nil {
		return out
	}
	sources := append([]*library.Source{last.in.Primary}, last.in.Secondaries...)
	for _, it := range library.TrashView(true, last.cat, sources, time.Now()) {
		d := it.Entry
		e := TrashEntry{ID: d.ID, Path: d.Path, Title: d.Tags["title"], Artist: it.Artist(), Album: it.Album(),
			Genre: it.Genre(), Composer: it.Composer(), DeletedAt: d.DeletedAt, Device: d.Device,
			DaysLeft: it.DaysLeft, Copies: len(it.Copies), Offline: it.Offline}
		if e.Title == "" {
			e.Title = strings.TrimSuffix(path.Base(d.Path), path.Ext(d.Path))
		}
		out = append(out, e)
	}
	return out
}

// DeleteTracks deletes tracks from the Library (rule 6): each goes to
// the Trash of the Primary in the next Sync, which starts now, and of
// each Secondary as it syncs. ids are the index's file ids.
func (c *Core) DeleteTracks(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := c.queueTrashOp(&pendingOp{Kind: "delete", IDs: ids}); err != nil {
		return err
	}
	c.logActivity(ActivityUser, fmt.Sprintf("You asked to delete %d %s from the library", len(ids), plural(len(ids), "track", "tracks")))
	return nil
}

// RestoreFromTrash puts deleted tracks back (the Trash view's Restore).
func (c *Core) RestoreFromTrash(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	keys, err := c.trashKeys(ids)
	if err != nil {
		return err
	}
	if err := c.queueTrashOp(&pendingOp{Kind: "restore", Trash: keys}); err != nil {
		return err
	}
	c.logActivity(ActivityUser, fmt.Sprintf("You asked to restore %d %s from the Trash", len(keys), plural(len(keys), "track", "tracks")))
	return nil
}

// EmptyTrash deletes the copies of these deleted tracks from every
// Trash for good. The app asks the user first.
func (c *Core) EmptyTrash(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	keys, err := c.trashKeys(ids)
	if err != nil {
		return err
	}
	if err := c.queueTrashOp(&pendingOp{Kind: "empty", Trash: keys}); err != nil {
		return err
	}
	c.logActivity(ActivityUser, fmt.Sprintf("You asked to delete %d %s from the Trash for good", len(keys), plural(len(keys), "track", "tracks")))
	return nil
}

// trashKeys names the Trash view's entries ids for a later Sync.
func (c *Core) trashKeys(ids []int64) ([]trashKey, error) {
	c.mu.Lock()
	last := c.lastPlan
	c.mu.Unlock()
	if last == nil {
		return nil, errors.New("the Trash isn't known until a sync ends")
	}
	var keys []trashKey
	for _, id := range ids {
		found := false
		for _, d := range last.cat.Deletions {
			if d.ID == id {
				keys = append(keys, trashKey{d.FileID, d.DeletedAt})
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("no entry %d in the Trash", id)
		}
	}
	return keys, nil
}

// queueTrashOp keeps op for the next Sync and starts one.
func (c *Core) queueTrashOp(op *pendingOp) error {
	c.mu.Lock()
	if c.pendingOp != nil {
		c.mu.Unlock()
		return errors.New("another Trash action is waiting for the sync; try again when it is done")
	}
	c.pendingOp = op
	c.keepRequestsLocked()
	running := c.jobDone != nil
	c.mu.Unlock()
	if running {
		return nil // the job's end starts a Sync for it (sync.go)
	}
	return c.StartSync()
}
