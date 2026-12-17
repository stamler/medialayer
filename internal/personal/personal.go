// Package personal is the Personal Database of an Installation and the
// Personal Folder that holds it (docs/library-spec.md, R12, R13, R16 and
// R23; Part 5, "Personal Databases").
//
// The Library holds no personal data. Each Installation writes only its
// own file, <installation id>.sqlite, in the Personal Folder its user
// selected, and reads the files of the other Installations there
// read-only, joining their data without changing any file.
package personal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the SQLite driver

	"github.com/stamler/medialayer/internal/library"
)

// Schema is the version of a Personal Database file.
const Schema = "1"

const schema = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE playlists (
	playlist_id TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	items       TEXT NOT NULL,
	updated_at  INTEGER NOT NULL,
	removed     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE ratings (
	library_id TEXT NOT NULL,
	file_id    TEXT NOT NULL,
	ref        TEXT NOT NULL,
	stars      INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	removed    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, file_id)
);
CREATE TABLE plays (play_id TEXT PRIMARY KEY, ref TEXT NOT NULL, played_at INTEGER NOT NULL);
CREATE TABLE resets (library_id TEXT NOT NULL, file_id TEXT NOT NULL, ref TEXT NOT NULL, at INTEGER NOT NULL,
	PRIMARY KEY (library_id, file_id));
`

// Playlist is one version of a playlist: its name and the full ordered
// list of items, with one time. A removed playlist is a version too.
type Playlist struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Items     []library.Ref `json:"items"`
	UpdatedAt time.Time     `json:"updated_at"`
	Removed   bool          `json:"removed"`
}

// Rating is one rating of a track, or a mark that the user removed it.
type Rating struct {
	Ref       library.Ref `json:"ref"`
	Stars     int         `json:"stars"`
	UpdatedAt time.Time   `json:"updated_at"`
	Removed   bool        `json:"removed"`
}

// Play is one play. Its id is unique across Installations: the
// Installation id that counted it and a number, so the join never counts
// one play twice, even after a device restored from a backup copied the
// plays into a new file.
type Play struct {
	ID  string      `json:"id"`
	Ref library.Ref `json:"ref"`
	At  time.Time   `json:"at"`
}

// Reset is a play count reset for a track.
type Reset struct {
	Ref library.Ref `json:"ref"`
	At  time.Time   `json:"at"`
}

// DB is one Personal Database.
type DB struct {
	InstallationID string
	Device         string
	WrittenAt      time.Time
	Playlists      map[string]Playlist
	Ratings        map[[2]string]Rating // by library id and file id
	Plays          map[string]Play
	Resets         map[[2]string]Reset
	nextPlay       int64
}

// New is an empty Personal Database.
func New(installation, device string) *DB {
	return &DB{InstallationID: installation, Device: device, Playlists: map[string]Playlist{},
		Ratings: map[[2]string]Rating{}, Plays: map[string]Play{}, Resets: map[[2]string]Reset{}}
}

func refKey(r library.Ref) [2]string { return [2]string{r.LibraryID, r.TrackID(r.FileID)} }

// FileName is the name of an Installation's file in the Personal Folder.
func FileName(installation string) string { return installation + ".sqlite" }

// validID: an Installation id is a name of letters and digits.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Write writes db to p as a whole file, through a temporary name that
// does not end in .sqlite, so a storage service never copies a file that
// is not complete, and a join never reads one.
func (db *DB) Write(p string) error {
	tmp := filepath.Join(filepath.Dir(p), "."+filepath.Base(p)+"."+library.NewID()+".tmp")
	sq, err := sql.Open("sqlite", tmp)
	if err != nil {
		return err
	}
	err = func() error {
		if _, err := sq.Exec(schema); err != nil {
			return err
		}
		tx, err := sq.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for k, v := range map[string]string{"schema": Schema, "installation_id": db.InstallationID,
			"device": db.Device, "written_at": fmt.Sprint(db.WrittenAt.UnixMilli()),
			"next_play": fmt.Sprint(db.nextPlay)} {
			if _, err := tx.Exec(`INSERT INTO meta VALUES (?,?)`, k, v); err != nil {
				return err
			}
		}
		for _, pl := range db.Playlists {
			items, _ := json.Marshal(pl.Items)
			if _, err := tx.Exec(`INSERT INTO playlists VALUES (?,?,?,?,?)`, pl.ID, pl.Name, string(items),
				pl.UpdatedAt.UnixMilli(), pl.Removed); err != nil {
				return err
			}
		}
		for k, r := range db.Ratings {
			ref, _ := json.Marshal(r.Ref)
			if _, err := tx.Exec(`INSERT INTO ratings VALUES (?,?,?,?,?,?)`, k[0], k[1], string(ref), r.Stars,
				r.UpdatedAt.UnixMilli(), r.Removed); err != nil {
				return err
			}
		}
		for _, pl := range db.Plays {
			ref, _ := json.Marshal(pl.Ref)
			if _, err := tx.Exec(`INSERT INTO plays VALUES (?,?,?)`, pl.ID, string(ref), pl.At.UnixMilli()); err != nil {
				return err
			}
		}
		for k, r := range db.Resets {
			ref, _ := json.Marshal(r.Ref)
			if _, err := tx.Exec(`INSERT INTO resets VALUES (?,?,?,?)`, k[0], k[1], string(ref), r.At.UnixMilli()); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if cerr := sq.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, p)
}

// Read reads a Personal Database file, read-only.
func Read(p string) (*DB, error) {
	if _, err := os.Stat(p); err != nil {
		return nil, err
	}
	sq, err := sql.Open("sqlite", "file:"+p+"?mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	defer func() { _ = sq.Close() }()
	meta := map[string]string{}
	rows, err := sq.Query(`SELECT key, value FROM meta`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		meta[k] = v
	}
	_ = rows.Close()
	if meta["schema"] != Schema {
		return nil, fmt.Errorf("personal database schema %q, want %s", meta["schema"], Schema)
	}
	db := New(meta["installation_id"], meta["device"])
	var ms int64
	_, _ = fmt.Sscan(meta["written_at"], &ms)
	db.WrittenAt = time.UnixMilli(ms).UTC()
	_, _ = fmt.Sscan(meta["next_play"], &db.nextPlay)
	ts := func(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
	q := func(query string, scan func(*sql.Rows) error) error {
		rows, err := sq.Query(query)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	if err := q(`SELECT playlist_id, name, items, updated_at, removed FROM playlists`, func(r *sql.Rows) error {
		var pl Playlist
		var items string
		var at int64
		if err := r.Scan(&pl.ID, &pl.Name, &items, &at, &pl.Removed); err != nil {
			return err
		}
		pl.UpdatedAt = ts(at)
		if err := json.Unmarshal([]byte(items), &pl.Items); err != nil {
			return err
		}
		db.Playlists[pl.ID] = pl
		return nil
	}); err != nil {
		return nil, err
	}
	if err := q(`SELECT ref, stars, updated_at, removed FROM ratings`, func(r *sql.Rows) error {
		var rt Rating
		var ref string
		var at int64
		if err := r.Scan(&ref, &rt.Stars, &at, &rt.Removed); err != nil {
			return err
		}
		rt.UpdatedAt = ts(at)
		if err := json.Unmarshal([]byte(ref), &rt.Ref); err != nil {
			return err
		}
		db.Ratings[refKey(rt.Ref)] = rt
		return nil
	}); err != nil {
		return nil, err
	}
	if err := q(`SELECT play_id, ref, played_at FROM plays`, func(r *sql.Rows) error {
		var pl Play
		var ref string
		var at int64
		if err := r.Scan(&pl.ID, &ref, &at); err != nil {
			return err
		}
		pl.At = ts(at)
		if err := json.Unmarshal([]byte(ref), &pl.Ref); err != nil {
			return err
		}
		db.Plays[pl.ID] = pl
		return nil
	}); err != nil {
		return nil, err
	}
	if err := q(`SELECT ref, at FROM resets`, func(r *sql.Rows) error {
		var rs Reset
		var ref string
		var at int64
		if err := r.Scan(&ref, &at); err != nil {
			return err
		}
		rs.At = ts(at)
		if err := json.Unmarshal([]byte(ref), &rs.Ref); err != nil {
			return err
		}
		db.Resets[refKey(rs.Ref)] = rs
		return nil
	}); err != nil {
		return nil, err
	}
	return db, nil
}

// ---- The Personal Folder ----

// ErrSourceInside: the folder is, holds or is in a Source (R23).
var ErrSourceInside = errors.New("a Personal Folder is never in a Source, and never holds a Source")

// maxScanDepth bounds the search for a Source below a Personal Folder.
const maxScanDepth = 6

// CheckFolder refuses a Personal Folder when it, a folder above it, or a
// folder in it has a .medialayer folder of a Source, or it overlaps one
// of the local Source folders given (R23).
func CheckFolder(dir string, sources []string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", abs)
	}
	for _, s := range sources {
		if overlap(abs, s) {
			return fmt.Errorf("%w: %s and the Source %s", ErrSourceInside, abs, s)
		}
	}
	for d := abs; ; d = filepath.Dir(d) {
		if isSourceDir(d) {
			return fmt.Errorf("%w: %s is in the Source %s", ErrSourceInside, abs, d)
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	found := ""
	_ = filepath.WalkDir(abs, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !e.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(abs, p)
		if rel != "." && strings.Count(rel, string(filepath.Separator)) >= maxScanDepth {
			return filepath.SkipDir
		}
		if e.Name() == ".medialayer" && isSourceDir(filepath.Dir(p)) {
			found = filepath.Dir(p)
			return filepath.SkipAll
		}
		return nil
	})
	if found != "" {
		return fmt.Errorf("%w: %s holds the Source %s", ErrSourceInside, abs, found)
	}
	return nil
}

// CheckSource refuses a new local Source that is the Personal Folder,
// holds it or is in it (R23).
func CheckSource(source, personalFolder string) error {
	if personalFolder != "" && overlap(source, personalFolder) {
		return fmt.Errorf("%w: %s and the Personal Folder %s", ErrSourceInside, source, personalFolder)
	}
	return nil
}

// isSourceDir: d has a .medialayer folder of a Source, one with
// repo.json (a folder with only .medialayer/host, primed by the Host
// Helper, is not a Source: R19).
func isSourceDir(d string) bool {
	st, err := os.Stat(filepath.Join(d, ".medialayer", "repo.json"))
	return err == nil && st.Mode().IsRegular()
}

func overlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(a, strings.TrimSuffix(b, sep)+sep) || strings.HasPrefix(b, strings.TrimSuffix(a, sep)+sep)
}

// ---- The Installation ----

// Installation is this Installation's Personal Database: the working
// copy on the device and the file in the Personal Folder.
type Installation struct {
	DB      *DB
	Folder  string // the Personal Folder
	Work    string // the working copy, on the device
	Pending bool   // the Personal Folder could not be written; the working copy has the changes
	// lastGood are the other Installations' files last read correctly,
	// kept on the device, not in this Installation's Personal Database.
	lastGood map[string]*DB
	now      func() time.Time
	newID    func() string
}

// Open opens this Installation's Personal Database. id is the
// Installation id from settings.json. When the file with that id in the
// Personal Folder is newer than the working copy, or names another
// device, the device was restored from a backup: Open makes a new
// Installation id and a new file, and never writes the older file again.
// The returned id is the one to keep in settings.json.
func Open(folder, work, id, device string, now func() time.Time) (*Installation, string, error) {
	if now == nil {
		now = time.Now
	}
	in := &Installation{Folder: folder, Work: work, lastGood: map[string]*DB{}, now: now, newID: library.NewID}
	if !validID(id) {
		id = in.newID()
	}
	firstID := id
	local, err := Read(work)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	loaded := local != nil
	theirs, err := Read(filepath.Join(folder, FileName(id)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// The file is there but can't be read now (not downloaded,
		// locked): it may be newer than the working copy, so this
		// Installation must not write over it. It goes on under a new id.
		if local == nil {
			local = New(id, device)
		}
		id = in.newID()
		local.InstallationID = id
		theirs = nil
	}
	switch {
	case local == nil && theirs == nil:
		local = New(id, device)
	case local == nil,
		theirs != nil && (theirs.WrittenAt.After(local.WrittenAt) || theirs.Device != local.Device):
		// The file in the folder is newer than the working copy, or of
		// another device: this device was restored from a backup (or lost
		// its working copy). It goes on under a new id; the older file is
		// another Installation's now. Plays keep their ids, so the join
		// counts each once.
		id = in.newID()
		if local == nil {
			local = New(id, device)
		}
		local.InstallationID = id
	}
	local.Device = device
	in.DB = local
	// What a write cut short by a quit left of this Installation's file.
	// Only this Installation's: firstID may be another device's now.
	removeTemps(folder, FileName(id))
	removeTemps(filepath.Dir(work), filepath.Base(work))
	// A quit between the working copy and the file in the folder left
	// the folder behind: it gets the changes now, not with the next one.
	if loaded && (theirs == nil || id != firstID || local.WrittenAt.After(theirs.WrittenAt)) {
		if err := local.Write(filepath.Join(folder, FileName(id))); err != nil {
			in.Pending = true
		}
	}
	return in, id, nil
}

// removeTemps removes the temporary files that Write leaves when it is
// cut short, for the file named name in dir.
func removeTemps(dir, name string) {
	for _, pat := range []string{"." + name + ".*.tmp", "." + name + ".*.tmp-*"} {
		old, _ := filepath.Glob(filepath.Join(dir, pat))
		for _, p := range old {
			_ = os.Remove(p)
		}
	}
}

// Save writes the working copy, then the file in the Personal Folder.
// When the folder can't be written, the changes stay in the working
// copy and Save reports it; the next Save writes them.
func (in *Installation) Save() error {
	in.DB.WrittenAt = in.now().UTC()
	if err := in.DB.Write(in.Work); err != nil {
		return err
	}
	if err := in.DB.Write(filepath.Join(in.Folder, FileName(in.DB.InstallationID))); err != nil {
		in.Pending = true
		return fmt.Errorf("the Personal Folder can't be written now; the changes are kept on this device: %w", err)
	}
	in.Pending = false
	return nil
}

// Others reads each other Installation's file in the Personal Folder:
// each file whose name is an Installation id and ".sqlite", and whose
// contents hold that id. Other files (a storage service's conflict
// copies, temporary files) are ignored. A file that can't be read now
// gives its last good copy, with a warning.
func (in *Installation) Others() ([]*DB, []string) {
	var out []*DB
	var warn []string
	entries, err := os.ReadDir(in.Folder)
	if err != nil {
		warn = append(warn, fmt.Sprintf("the Personal Folder can't be read: %v", err))
	}
	seen := map[string]bool{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".sqlite")
		if !ok || !validID(id) || id == in.DB.InstallationID || e.IsDir() {
			continue
		}
		seen[id] = true
		db, err := Read(filepath.Join(in.Folder, e.Name()))
		if err == nil && db.InstallationID != id {
			continue // a copy under another name: not that Installation's file
		}
		if err != nil {
			if g := in.lastGood[id]; g != nil {
				out = append(out, g)
				warn = append(warn, fmt.Sprintf("%s can't be read now; showing its last good copy", e.Name()))
			} else {
				warn = append(warn, fmt.Sprintf("%s can't be read: %v", e.Name(), err))
			}
			continue
		}
		in.lastGood[id] = db
		out = append(out, db)
	}
	for id, g := range in.lastGood {
		if !seen[id] && err != nil {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstallationID < out[j].InstallationID })
	return out, warn
}

// ---- Changes, with the join's times ----

// stamp is the time of a new version: the later of the clock and one
// second after the newest time read for that item (R23, "Times").
func stamp(now, newest time.Time) time.Time {
	if !newest.IsZero() && !now.After(newest) {
		return newest.Add(time.Second)
	}
	return now
}

// SetPlaylist writes a full new version of a playlist, starting from the
// newest version in any file (the caller passes the joined view).
func (in *Installation) SetPlaylist(j *Joined, id, name string, items []library.Ref, removed bool) Playlist {
	var newest time.Time
	if cur, ok := j.playlistVersion(id); ok {
		newest = cur.UpdatedAt
	}
	if id == "" {
		id = in.newID()
	}
	pl := Playlist{ID: id, Name: name, Items: append([]library.Ref(nil), items...),
		UpdatedAt: stamp(in.now().UTC(), newest), Removed: removed}
	in.DB.Playlists[id] = pl
	j.add(in.DB.InstallationID, pl)
	return pl
}

// Rate sets (or, with removed, removes) the rating of a track.
func (in *Installation) Rate(j *Joined, ref library.Ref, stars int, removed bool) Rating {
	var newest time.Time
	if cur, ok := j.ratings[j.trackKey(ref)]; ok {
		newest = cur.r.UpdatedAt
	}
	r := Rating{Ref: ref, Stars: stars, UpdatedAt: stamp(in.now().UTC(), newest), Removed: removed}
	in.DB.Ratings[refKey(ref)] = r
	j.addRating(in.DB.InstallationID, r)
	return r
}

// CountPlay records a play of this Installation.
func (in *Installation) CountPlay(ref library.Ref) Play {
	in.DB.nextPlay++
	p := Play{ID: fmt.Sprintf("%s:%d", in.DB.InstallationID, in.DB.nextPlay), Ref: ref, At: in.now().UTC()}
	in.DB.Plays[p.ID] = p
	return p
}

// ResetCount writes a reset mark for a track's play count.
func (in *Installation) ResetCount(ref library.Ref) {
	in.DB.Resets[refKey(ref)] = Reset{Ref: ref, At: in.now().UTC()}
}

// UpdateRefs updates the references of this Installation's own file
// after R16 steps 1 and 2 found the track (R16: an Installation updates
// only its own references). It returns how many changed.
func (in *Installation) UpdateRefs(c *library.Catalog) int {
	n := 0
	fix := func(r library.Ref) library.Ref {
		m := c.Find(r)
		if m.Exact && !m.NotAvailable {
			nr := c.RefOf(m.Track)
			nr.Part = r.Part // R16 finds the file; the track in it stays
			if nr != r {
				n++
			}
			return nr
		}
		return r
	}
	for id, pl := range in.DB.Playlists {
		for i := range pl.Items {
			pl.Items[i] = fix(pl.Items[i])
		}
		in.DB.Playlists[id] = pl
	}
	// Two ratings that now name one track: the newer stays (R13).
	ratings := map[[2]string]Rating{}
	for _, r := range in.DB.Ratings {
		r.Ref = fix(r.Ref)
		k := refKey(r.Ref)
		if o, ok := ratings[k]; ok && !r.UpdatedAt.After(o.UpdatedAt) {
			continue
		}
		ratings[k] = r
	}
	in.DB.Ratings = ratings
	// Two resets: the later one counts.
	resets := map[[2]string]Reset{}
	for _, rs := range in.DB.Resets {
		rs.Ref = fix(rs.Ref)
		k := refKey(rs.Ref)
		if o, ok := resets[k]; ok && !rs.At.After(o.At) {
			continue
		}
		resets[k] = rs
	}
	in.DB.Resets = resets
	for id, p := range in.DB.Plays {
		p.Ref = fix(p.Ref)
		in.DB.Plays[id] = p
	}
	return n
}

// ---- The join ----

// Joined is the data of all the Personal Databases in one Personal
// Folder shown together, without a change to any file.
type Joined struct {
	cat       map[string]*library.Catalog // by library id
	playlists map[string]joinedPlaylist
	ratings   map[[2]string]joinedRating
	plays     map[string]Play
	resets    map[[2]string]Reset
}

type joinedPlaylist struct {
	pl   Playlist
	from string // the Installation id
}

type joinedRating struct {
	r    Rating
	from string
	// possible: found only by R16 steps 3 to 5 from another
	// Installation's file; shown as a possible match.
	possible bool
}

// newer reports whether version a (from installation ia) wins over b:
// the newest time, then the larger Installation id.
func newer(a time.Time, ia string, b time.Time, ib string) bool {
	if !a.Equal(b) {
		return a.After(b)
	}
	return ia > ib
}

// Join joins this Installation's data with the other files. cats are
// the Catalogs of the Libraries open on this device, for R16.
func Join(self *DB, others []*DB, cats ...*library.Catalog) *Joined {
	j := &Joined{cat: map[string]*library.Catalog{}, playlists: map[string]joinedPlaylist{},
		ratings: map[[2]string]joinedRating{}, plays: map[string]Play{}, resets: map[[2]string]Reset{}}
	for _, c := range cats {
		j.cat[c.LibraryID] = c
	}
	for _, db := range append([]*DB{self}, others...) {
		own := db == self
		for _, pl := range db.Playlists {
			j.add(db.InstallationID, pl)
		}
		for _, r := range db.Ratings {
			k, exact := j.resolve(r.Ref)
			jr := joinedRating{r: r, from: db.InstallationID, possible: !exact && !own}
			if cur, ok := j.ratings[k]; !ok || newer(r.UpdatedAt, db.InstallationID, cur.r.UpdatedAt, cur.from) {
				j.ratings[k] = jr
			}
		}
		for id, p := range db.Plays {
			j.plays[id] = p
		}
		for _, rs := range db.Resets {
			k, _ := j.resolve(rs.Ref)
			if cur, ok := j.resets[k]; !ok || rs.At.After(cur.At) {
				j.resets[k] = rs
			}
		}
	}
	return j
}

// resolve is the key of the track a reference finds (R16), and whether
// the match is exact.
func (j *Joined) resolve(r library.Ref) ([2]string, bool) {
	if c := j.cat[r.LibraryID]; c != nil {
		if m := c.Find(r); m.Track != nil {
			return [2]string{r.LibraryID, r.TrackID(m.Track.FileID)}, m.Exact
		}
	}
	return refKey(r), true
}

func (j *Joined) trackKey(r library.Ref) [2]string { k, _ := j.resolve(r); return k }

func (j *Joined) add(from string, pl Playlist) {
	if cur, ok := j.playlists[pl.ID]; !ok || newer(pl.UpdatedAt, from, cur.pl.UpdatedAt, cur.from) {
		j.playlists[pl.ID] = joinedPlaylist{pl, from}
	}
}

func (j *Joined) addRating(from string, r Rating) {
	k, _ := j.resolve(r.Ref)
	if cur, ok := j.ratings[k]; !ok || newer(r.UpdatedAt, from, cur.r.UpdatedAt, cur.from) {
		j.ratings[k] = joinedRating{r: r, from: from}
	}
}

func (j *Joined) playlistVersion(id string) (Playlist, bool) {
	p, ok := j.playlists[id]
	return p.pl, ok
}

// Playlists are the playlists shown: the newest version of each, less
// the removed ones, by name.
func (j *Joined) Playlists() []Playlist {
	var out []Playlist
	for _, p := range j.playlists {
		if !p.pl.Removed {
			out = append(out, p.pl)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Name != out[b].Name {
			return out[a].Name < out[b].Name
		}
		return out[a].ID < out[b].ID
	})
	return out
}

// Rating is the rating shown for a track; possible says it came from
// another Installation through a possible match only.
func (j *Joined) Rating(r library.Ref) (stars int, possible, ok bool) {
	jr, found := j.ratings[j.trackKey(r)]
	if !found || jr.r.Removed {
		return 0, false, false
	}
	return jr.r.Stars, jr.possible, true
}

// PlayCount is the number of plays of a track in all the files, after
// the newest reset mark for it.
func (j *Joined) PlayCount(r library.Ref) int {
	k := j.trackKey(r)
	reset := j.resets[k].At
	n := 0
	for _, p := range j.plays {
		if j.trackKey(p.Ref) == k && p.At.After(reset) {
			n++
		}
	}
	return n
}

// History are the plays in all the files, newest first.
func (j *Joined) History() []Play {
	var out []Play
	for _, p := range j.plays {
		out = append(out, p)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].At.Equal(out[b].At) {
			return out[a].At.After(out[b].At)
		}
		return out[a].ID < out[b].ID
	})
	return out
}

// CopyFrom is "Copy the playlists and ratings from the other devices in
// the old folder": the newest version of each playlist and rating goes
// into this Installation's own file. Plays are not copied.
func (in *Installation) CopyFrom(j *Joined) {
	for id, p := range j.playlists {
		if p.from != in.DB.InstallationID {
			in.DB.Playlists[id] = p.pl
		}
	}
	for _, r := range j.ratings {
		if r.from != in.DB.InstallationID && !r.possible {
			in.DB.Ratings[refKey(r.r.Ref)] = r.r
		}
	}
}
