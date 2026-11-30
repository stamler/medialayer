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

// Picking a Personal Folder moves the index's playlists there once, with
// their ids, names and order; later changes go to the folder's file, and
// the index's playlists stay as they were.
func TestPlaylistsMoveToThePersonalFolder(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	ids := fileIDs(t, c)
	one, two, three := ids["A/Album/01.flac"], ids["A/Album/02.flac"], ids["B/Other/01.flac"]
	mix, err := c.CreatePlaylist("Mix")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddToPlaylist(mix, []string{three, one, two}, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PersonalPlaylists(); err == nil {
		t.Fatal("playlists read from a Personal Folder before one was picked")
	}

	folder := t.TempDir()
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	got := personalList(t, c)
	if p := got["Mix"]; p.ID != mix || !slices.Equal(p.Items, []string{three, one, two}) {
		t.Fatalf("moved playlist = %+v", got)
	}
	c.mu.Lock()
	inst, moved := c.settings.InstallationID, c.settings.PlaylistsMoved
	c.mu.Unlock()
	if !moved {
		t.Error("the move isn't marked done")
	}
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
	// The index's playlist is as it was before the move.
	if items, err := c.currentDB().PlaylistItems(mix); err != nil || !slices.Equal(items, []string{three, one, two}) {
		t.Errorf("index playlist = %v (%v)", items, err)
	}

	// A restart reads the folder's file; no second move.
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
	one := ids["A/Album/01.flac"]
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
	if err := c.SetPersonalFolder(filepath.Join(lib, "A")); err == nil {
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

// A second device that picks a folder another device already moved the
// shared index's playlists to doesn't move its older copies: a later
// change or delete on the first device stays.
func TestPersonalFolderSecondDeviceKeepsTheFirstsChanges(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	kept, err := c.CreatePlaylist("Kept")
	if err != nil {
		t.Fatal(err)
	}
	gone, err := c.CreatePlaylist("Gone")
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	first := personal.New(library.NewID(), "Other Mac")
	first.WrittenAt = time.Now()
	first.Playlists[kept] = personal.Playlist{ID: kept, Name: "Renamed there", UpdatedAt: time.Now()}
	first.Playlists[gone] = personal.Playlist{ID: gone, Name: "Gone", Removed: true, UpdatedAt: time.Now()}
	if err := first.Write(filepath.Join(folder, personal.FileName(first.InstallationID))); err != nil {
		t.Fatal(err)
	}
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	got := personalList(t, c)
	if _, ok := got["Renamed there"]; !ok {
		t.Errorf("the other device's rename was undone: %+v", got)
	}
	if _, ok := got["Gone"]; ok {
		t.Errorf("a playlist deleted on the other device came back: %+v", got)
	}
}

// Another device's file that can't be read yet (not downloaded) holds
// the move back until it can be read.
func TestPersonalFolderMoveWaitsForUnreadableFiles(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	gone, err := c.CreatePlaylist("Gone")
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	first := personal.New(library.NewID(), "Other Mac")
	p := filepath.Join(folder, personal.FileName(first.InstallationID))
	write(t, p, []byte("not downloaded yet"))
	if err := c.SetPersonalFolder(folder); err != nil {
		t.Fatal(err)
	}
	if got := personalList(t, c); len(got) != 0 {
		t.Errorf("moved while another device's file couldn't be read: %+v", got)
	}
	if c.PersonalOn() {
		t.Error("the index's playlists aren't shown while the move waits")
	}
	c.mu.Lock()
	moved := c.settings.PlaylistsMoved
	c.mu.Unlock()
	if moved {
		t.Fatal("the move is marked done")
	}
	first.WrittenAt = time.Now()
	first.Playlists[gone] = personal.Playlist{ID: gone, Name: "Gone", Removed: true, UpdatedAt: time.Now()}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := first.Write(p); err != nil {
		t.Fatal(err)
	}
	if !c.PersonalOn() {
		t.Error("still on the index once the file could be read")
	}
	if got := personalList(t, c); len(got) != 0 {
		t.Errorf("a playlist deleted on the other device came back: %+v", got)
	}
	c.mu.Lock()
	moved = c.settings.PlaylistsMoved
	c.mu.Unlock()
	if !moved {
		t.Error("the move wasn't done once the file could be read")
	}
}
