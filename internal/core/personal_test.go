package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/personal"
)

func personalList(t *testing.T, c *Core) map[string]PersonalPlaylist {
	t.Helper()
	lists, err := c.PersonalPlaylists()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]PersonalPlaylist{}
	for _, p := range lists {
		out[p.Name] = p
	}
	return out
}

// Playlists are kept in this device's file in the Personal Folder, and
// come back after a restart.
func TestPersonalFolderKeepsPlaylists(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	ids := fileIDs(t, c)
	one, two, three := ids["audio/music/A/Album/01.flac"], ids["audio/music/A/Album/02.flac"], ids["audio/music/B/Other/01.flac"]
	if _, err := c.PersonalPlaylists(); err == nil {
		t.Fatal("playlists read from a Personal Folder before one was picked")
	}
	folder := t.TempDir()
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	mix, err := c.CreatePlaylist("Mix")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddToPlaylist(mix, []string{three, one, two}, -1); err != nil {
		t.Fatal(err)
	}
	got := personalList(t, c)
	if p := got["Mix"]; p.ID != mix || !slices.Equal(p.Items, []string{three, one, two}) {
		t.Fatalf("playlist = %+v", got)
	}
	c.mu.Lock()
	inst := c.settings.InstallationID
	c.mu.Unlock()
	if _, err := os.Stat(filepath.Join(folder, personal.FileName(inst))); err != nil {
		t.Errorf("no file in the Personal Folder: %v", err)
	}

	// Changes go to the Personal Database.
	if err := c.MovePlaylistItems(mix, []int{0}, -1); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveFromPlaylist(mix, []int{0}); err != nil {
		t.Fatal(err)
	}
	if err := c.RenamePlaylist(mix, "Mix 2"); err != nil {
		t.Fatal(err)
	}
	other, err := c.CreatePlaylist("Other")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddToPlaylist(other, []string{two}, 0); err != nil {
		t.Fatal(err)
	}
	got = personalList(t, c)
	if p := got["Mix 2"]; p.ID != mix || !slices.Equal(p.Items, []string{two, three}) {
		t.Errorf("after edits: %+v", got)
	}
	if p := got["Other"]; !slices.Equal(p.Items, []string{two}) {
		t.Errorf("new playlist: %+v", got)
	}
	if err := c.DeletePlaylist(other); err != nil {
		t.Fatal(err)
	}
	if _, ok := personalList(t, c)["Other"]; ok {
		t.Error("a deleted playlist is still shown")
	}
	// A restart reads the folder's file.
	c.playlistMu.Lock()
	c.pers = nil
	c.playlistMu.Unlock()
	if p := personalList(t, c)["Mix 2"]; !slices.Equal(p.Items, []string{two, three}) {
		t.Errorf("after a restart: %+v", p)
	}
}

// Another device's file in the same folder is joined, read-only; a newer
// version of a playlist there wins.
func TestPersonalFolderJoinsOtherDevices(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	ids := fileIDs(t, c)
	one := ids["audio/music/A/Album/01.flac"]
	lib, err := c.currentDB().Meta("library_id")
	if err != nil {
		t.Fatal(err)
	}
	theirs := personal.New(library.NewID(), "iPhone")
	theirs.WrittenAt = time.Now()
	theirs.Playlists["p1"] = personal.Playlist{ID: "p1", Name: "From the phone",
		Items: []library.Ref{{LibraryID: lib, FileID: one}}, UpdatedAt: time.Now()}
	p := filepath.Join(folder, personal.FileName(theirs.InstallationID))
	if err := theirs.Write(p); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p)
	if got := personalList(t, c)["From the phone"]; !slices.Equal(got.Items, []string{one}) {
		t.Fatalf("other device's playlist = %+v", got)
	}
	// Changing it writes a new version to this device's file only.
	if err := c.RenamePlaylist("p1", "Phone mix"); err != nil {
		t.Fatal(err)
	}
	if _, ok := personalList(t, c)["Phone mix"]; !ok {
		t.Error("the rename isn't shown")
	}
	if after, _ := os.ReadFile(p); !slices.Equal(before, after) {
		t.Error("another device's file was written")
	}
}

// A Personal Folder in a Source is refused; a new folder takes this
// device's file, and the old folder loses it.
func TestPersonalFolderPlace(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.SetPersonalFolder(filepath.Join(lib, "audio/music/A")); err == nil {
		t.Error("a folder in the primary was taken")
	}
	first, second := t.TempDir(), t.TempDir()
	if err := c.SetPersonalFolder(first); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePlaylist("Kept"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	inst := c.settings.InstallationID
	c.mu.Unlock()
	if err := c.SetPersonalFolder(second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(second, personal.FileName(inst))); err != nil {
		t.Errorf("not in the new folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(first, personal.FileName(inst))); err == nil {
		t.Error("still in the old folder")
	}
	if _, ok := personalList(t, c)["Kept"]; !ok {
		t.Error("the playlist didn't move with the folder")
	}
}

// Picking the same folder again, by another path, keeps this device's
// file there.
func TestPersonalFolderSameFolderByALink(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePlaylist("Kept"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	if err := c.SetPersonalFolder(link); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	inst := c.settings.InstallationID
	c.mu.Unlock()
	if _, err := os.Stat(filepath.Join(folder, personal.FileName(inst))); err != nil {
		t.Errorf("this device's file is gone from the folder: %v", err)
	}
}
