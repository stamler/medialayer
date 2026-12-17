package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/personal"
)

// Playlists live in this Installation's Personal Database, in the
// Personal Folder the user picks (docs/library-spec.md, R12 and R23): the
// file <installation id>.sqlite there, written whole after each change,
// with a working copy in the data folder. Other Installations' files in
// the folder are joined, read-only. Until a folder is picked there are
// no playlists: the app asks for one before it shows the library.
//
// A playlist item is a reference (R16): the library id, the file id, the
// hashes and the path of its track. The index's file ids are the file ids
// here, and the index stands in for the Catalog to find a reference's
// track again (catalogFromIndex). c.playlistMu serialises the changes.

// personalWork is the working copy of the Personal Database.
const personalWork = "personal.sqlite"

var errNoPersonalFolder = errors.New("pick a folder for your playlists first")

// PersonalOn reports whether a Personal Folder is picked. The library
// waits for one: the app asks before it shows the library.
func (c *Core) PersonalOn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings.PersonalFolder != ""
}

// openPersonal opens the Personal Database. The caller holds
// c.playlistMu.
func (c *Core) openPersonal() (*personal.Installation, error) {
	if c.pers != nil {
		return c.pers, nil
	}
	c.mu.Lock()
	folder, id, device := c.settings.PersonalFolder, c.settings.InstallationID, c.settings.DeviceID
	c.mu.Unlock()
	if folder == "" {
		return nil, errNoPersonalFolder
	}
	in, newID, err := personal.Open(folder, filepath.Join(c.dataDir, personalWork), id, device, nil)
	if err != nil {
		return nil, fmt.Errorf("open your playlists in %s: %w", folder, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.settings.InstallationID != newID {
		c.settings.InstallationID = newID
		if err := c.saveSettings(); err != nil {
			return nil, err
		}
	}
	c.pers = in
	return in, nil
}

// refsOf are the references to tracks of the index, by the app's track
// id (a file id, or index.PartID's for a track a cue sheet places); an
// id the index doesn't know keeps only its id.
func refsOf(db *index.DB, lib string, ids []string) ([]library.Ref, error) {
	out := make([]library.Ref, len(ids))
	for i, track := range ids {
		id, part, err := index.SplitPartID(track)
		if err != nil {
			return nil, err
		}
		r := library.Ref{LibraryID: lib, FileID: id, Part: part}
		var p string
		var sha, audio []byte
		err = db.SQL().QueryRow(`SELECT path, sha256, audio_sha256 FROM file WHERE id = ?`, id).Scan(&p, &sha, &audio)
		switch {
		case err == nil:
			r.Path = p
			if len(sha) == sha256.Size {
				r.SHA256 = hex.EncodeToString(sha)
			}
			if len(audio) == sha256.Size {
				r.AudioHash = hex.EncodeToString(audio)
			}
		case !strings.Contains(err.Error(), "no rows"):
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

// joined joins the Personal Folder's files, finding references in the
// open library's index. The caller holds c.playlistMu.
func (c *Core) joined(in *personal.Installation, fresh bool) (*personal.Joined, *library.Catalog, error) {
	others, warn := in.Others()
	for _, w := range warn {
		fs.Errorf(nil, "playlists: %s", w)
	}
	var cats []*library.Catalog
	var cat *library.Catalog
	if db := c.currentDB(); db != nil {
		lib, err := db.Meta("library_id")
		if err != nil {
			return nil, nil, err
		}
		if lib != "" {
			if cat, err = c.playlistCatalog(lib, fresh); err != nil {
				return nil, nil, err
			}
			cats = append(cats, cat)
		}
	}
	return personal.Join(in.DB, others, cats...), cat, nil
}

// playlistCatalog is catalogFromIndex, kept until the index is replaced
// or a job ends, as each playlist read needs it; an item not in it
// keeps its file id, which is the index's. fresh makes it again, for a
// change, which must see files indexed since. The caller holds
// c.playlistMu.
func (c *Core) playlistCatalog(lib string, fresh bool) (*library.Catalog, error) {
	c.mu.Lock()
	key := fmt.Sprintf("%s\x00%d\x00%d\x00%t", lib, c.dbEpoch, c.job.Finished.UnixNano(), c.jobDone != nil)
	c.mu.Unlock()
	if !fresh && c.persCat != nil && c.persCatKey == key {
		return c.persCat, nil
	}
	cat, err := c.catalogFromIndex(lib)
	if err != nil {
		return nil, err
	}
	c.persCat, c.persCatKey = cat, key
	return cat, nil
}

// PersonalPlaylist is a playlist as the app shows it: its items are the
// index's file ids, found again by R16 (an item not found keeps the id it
// had, which the app shows as missing).
type PersonalPlaylist struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

// PersonalPlaylists are the playlists of the Personal Folder, joined.
func (c *Core) PersonalPlaylists() ([]PersonalPlaylist, error) {
	c.playlistMu.Lock()
	defer c.playlistMu.Unlock()
	in, err := c.openPersonal()
	if err != nil {
		return nil, err
	}
	j, cat, err := c.joined(in, false)
	if err != nil {
		return nil, err
	}
	var out []PersonalPlaylist
	for _, p := range j.Playlists() {
		pp := PersonalPlaylist{ID: p.ID, Name: p.Name, Items: make([]string, len(p.Items))}
		for i, r := range p.Items {
			pp.Items[i] = itemID(cat, r)
		}
		out = append(out, pp)
	}
	return out, nil
}

// itemID is the track id a reference finds in the index, by R16 steps 1
// and 2: a possible match (steps 3 to 5) waits for the user, so the item
// keeps its own id, which the app shows as missing.
func itemID(cat *library.Catalog, r library.Ref) string {
	if cat != nil {
		if m := cat.Find(r); m.Track != nil && m.Exact && !m.NotAvailable {
			return r.TrackID(m.Track.FileID)
		}
	}
	return r.TrackID(r.FileID)
}

// editPersonal writes a new version of a playlist: edit gets the current
// items and returns the new name and items. id "" makes a new playlist.
func (c *Core) editPersonal(id string, edit func(name string, items []library.Ref, cat *library.Catalog, lib string) (string, []library.Ref, bool, error)) (string, error) {
	c.playlistMu.Lock()
	defer c.playlistMu.Unlock()
	in, err := c.openPersonal()
	if err != nil {
		return "", err
	}
	j, cat, err := c.joined(in, true)
	if err != nil {
		return "", err
	}
	var name string
	var items []library.Ref
	if id != "" {
		found := false
		for _, p := range j.Playlists() {
			if p.ID == id {
				name, items, found = p.Name, slices.Clone(p.Items), true
			}
		}
		if !found {
			return "", errNoPlaylist
		}
	}
	lib := ""
	if cat != nil {
		lib = cat.LibraryID
	}
	name, items, removed, err := edit(name, items, cat, lib)
	if err != nil {
		return "", err
	}
	pl := in.SetPlaylist(j, id, name, items, removed)
	if err := in.Save(); err != nil {
		if !in.Pending {
			return "", err
		}
		c.mu.Lock()
		c.notice = "Your playlists folder can't be written now; the change is kept on this Mac and saved there later. (" + err.Error() + ")"
		if c.activityLast != ActivityNotice+c.notice {
			c.activityLast = ActivityNotice + c.notice
			c.logActivity(ActivityNotice, c.notice)
		}
		c.mu.Unlock()
	}
	return pl.ID, nil
}

func cleanPlaylistName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("a playlist needs a name")
	}
	return name, nil
}

// SetPersonalFolder picks the folder that keeps this Installation's
// playlists (R23). A change of folder moves this Installation's own file
// there from the old folder (the old file is removed).
func (c *Core) SetPersonalFolder(dir string) error {
	dir = filepath.Clean(dir)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s isn't a folder", dir)
	}
	c.mu.Lock()
	var local []string
	for _, s := range append([]source{{Remote: c.primaryRemote(), Folder: c.settings.Folder}}, c.settings.Secondaries...) {
		if s.Remote == "" || s.Remote == localPrimary {
			local = append(local, s.Folder)
		}
	}
	c.mu.Unlock()
	if err := personal.CheckFolder(dir, local); err != nil {
		return err
	}
	c.playlistMu.Lock()
	defer c.playlistMu.Unlock()
	c.mu.Lock()
	old, id := c.settings.PersonalFolder, c.settings.InstallationID
	if old != "" && sameDir(old, dir) {
		c.mu.Unlock()
		return nil // the folder it has, perhaps by another path (a link)
	}
	c.settings.PersonalFolder = dir
	if err := c.saveSettings(); err != nil {
		c.settings.PersonalFolder = old
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()
	keep := c.pers
	c.pers = nil
	in, err := c.openPersonal()
	if err != nil {
		// Back to the folder it had, which still holds this device's file.
		c.mu.Lock()
		c.settings.PersonalFolder = old
		_ = c.saveSettings()
		c.mu.Unlock()
		c.pers = keep
		return err
	}
	if old != "" && old != dir {
		// The same Installation's file moves: written in the new folder,
		// removed from the old one (R23).
		// Only once the new folder holds it: a pending save leaves the
		// old file as the copy outside this device.
		if err := in.Save(); err != nil {
			if in.Pending {
				return nil
			}
			return err
		}
		if id != "" {
			_ = os.Remove(filepath.Join(old, personal.FileName(id)))
		}
	}
	return nil
}

// sameDir reports whether two paths name one folder.
func sameDir(a, b string) bool {
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}

// The playlist changes, on the Personal Database.

func (c *Core) createPersonal(name string) (string, error) {
	name, err := cleanPlaylistName(name)
	if err != nil {
		return "", err
	}
	return c.editPersonal("", func(string, []library.Ref, *library.Catalog, string) (string, []library.Ref, bool, error) {
		return name, nil, false, nil
	})
}

func (c *Core) renamePersonal(id, name string) error {
	name, err := cleanPlaylistName(name)
	if err != nil {
		return err
	}
	_, err = c.editPersonal(id, func(_ string, items []library.Ref, _ *library.Catalog, _ string) (string, []library.Ref, bool, error) {
		return name, items, false, nil
	})
	return err
}

func (c *Core) deletePersonal(id string) error {
	_, err := c.editPersonal(id, func(name string, items []library.Ref, _ *library.Catalog, _ string) (string, []library.Ref, bool, error) {
		return name, items, true, nil
	})
	return err
}

func (c *Core) addPersonal(id string, fileIDs []string, before int) error {
	_, err := c.editPersonal(id, func(name string, items []library.Ref, cat *library.Catalog, lib string) (string, []library.Ref, bool, error) {
		db := c.currentDB()
		if db == nil || cat == nil {
			return "", nil, false, errNoLibrary
		}
		for _, t := range fileIDs {
			f, part, err := index.SplitPartID(t)
			if err != nil {
				return "", nil, false, err
			}
			if cat.Tracks[f] == nil {
				return "", nil, false, fmt.Errorf("no file with id %q in the library", f)
			}
			if part != 0 {
				if _, _, err := db.Part(f, part); err != nil {
					return "", nil, false, fmt.Errorf("track %d of file %q: %w", part, f, err)
				}
			}
		}
		refs, err := refsOf(db, lib, fileIDs)
		if err != nil {
			return "", nil, false, err
		}
		if before < 0 || before > len(items) {
			before = len(items)
		}
		return name, slices.Insert(items, before, refs...), false, nil
	})
	return err
}

func positionSet(positions []int, n int) (map[int]bool, error) {
	set := map[int]bool{}
	for _, p := range positions {
		if p < 0 || p >= n {
			return nil, fmt.Errorf("the playlist has no item at position %d", p)
		}
		set[p] = true
	}
	return set, nil
}

func (c *Core) removePersonal(id string, positions []int) error {
	_, err := c.editPersonal(id, func(name string, items []library.Ref, _ *library.Catalog, _ string) (string, []library.Ref, bool, error) {
		drop, err := positionSet(positions, len(items))
		if err != nil {
			return "", nil, false, err
		}
		var out []library.Ref
		for i, r := range items {
			if !drop[i] {
				out = append(out, r)
			}
		}
		return name, out, false, nil
	})
	return err
}

func (c *Core) movePersonal(id string, positions []int, before int) error {
	_, err := c.editPersonal(id, func(name string, items []library.Ref, _ *library.Catalog, _ string) (string, []library.Ref, bool, error) {
		move, err := positionSet(positions, len(items))
		if err != nil {
			return "", nil, false, err
		}
		if before < 0 || before > len(items) {
			before = len(items)
		}
		var moved, rest []library.Ref
		at := 0
		for i, r := range items {
			if move[i] {
				moved = append(moved, r)
				continue
			}
			if i < before {
				at++
			}
			rest = append(rest, r)
		}
		return name, slices.Insert(rest, at, moved...), false, nil
	})
	return err
}

func (c *Core) removeMissingPersonal(id string) error {
	_, err := c.editPersonal(id, func(name string, items []library.Ref, cat *library.Catalog, _ string) (string, []library.Ref, bool, error) {
		if cat == nil {
			return name, items, false, nil // no library open: nothing is known to be missing
		}
		db := c.currentDB()
		return name, slices.DeleteFunc(items, func(r library.Ref) bool {
			f, part, err := index.SplitPartID(itemID(cat, r))
			if err != nil || cat.Tracks[f] == nil {
				return true
			}
			if part == 0 || db == nil {
				return false
			}
			// A track the file's cue sheet no longer places. Without a
			// sheet the item is the whole file, as the app shows it.
			if _, _, err = db.Part(f, part); !errors.Is(err, index.ErrNoPart) {
				return false
			}
			n, err := db.PartCount(f)
			return err == nil && n > 0
		}), false, nil
	})
	return err
}
