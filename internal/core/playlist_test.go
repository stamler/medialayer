package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func usePersonalFolder(t *testing.T, c *Core) {
	t.Helper()
	if err := c.SetPersonalFolder(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func playlistItems(t *testing.T, c *Core, id string) []string {
	t.Helper()
	lists, err := c.PersonalPlaylists()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range lists {
		if p.ID == id {
			return p.Items
		}
	}
	t.Fatalf("no playlist %s", id)
	return nil
}

// Playlists wait for a Personal Folder.
func TestPlaylistNeedsAFolder(t *testing.T) {
	ctx := context.Background()
	c := newTestCore(t, writeLibrary(t, nil))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePlaylist("x"); err == nil {
		t.Error("made a playlist with no Personal Folder")
	}
	if c.PersonalOn() {
		t.Error("on with no folder")
	}
}

// A moved or renamed file keeps its id, so it stays in its playlists.
func TestPlaylistKeepsMovedFiles(t *testing.T) {
	ctx := context.Background()
	lib := writeLibrary(t, nil)
	c := newTestCore(t, lib)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	usePersonalFolder(t, c)
	before := fileIDs(t, c)
	pl, err := c.CreatePlaylist("P")
	if err != nil {
		t.Fatal(err)
	}
	items := []string{before["A/Album/01.flac"], before["B/Other/01.flac"]}
	if err := c.AddToPlaylist(pl, items, -1); err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{
		"A/Album/01.flac": "A/Album/01 One.flac", // renamed
		"B/Other/01.flac": "Moved/01.flac",       // moved
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(lib, to)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(lib, from), filepath.Join(lib, to)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	after := fileIDs(t, c)
	if after["A/Album/01 One.flac"] != items[0] || after["Moved/01.flac"] != items[1] {
		t.Errorf("ids after the moves: %v, want %v kept", after, items)
	}
	if _, ok := after["A/Album/01.flac"]; ok {
		t.Error("the old path is still indexed")
	}
	if n := c.Status().Tracks; n != 3 {
		t.Errorf("tracks = %d, want 3", n)
	}
	if got := playlistItems(t, c, pl); !slices.Equal(got, items) {
		t.Errorf("playlist items = %v, want %v", got, items)
	}
	// Two copies of one file can't both be the moved one: neither takes
	// the old id.
	data, err := os.ReadFile(filepath.Join(lib, "A/Album/02.flac"))
	if err != nil {
		t.Fatal(err)
	}
	old := after["A/Album/02.flac"]
	if err := os.Remove(filepath.Join(lib, "A/Album/02.flac")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(lib, "X/02.flac"), data)
	write(t, filepath.Join(lib, "Y/02.flac"), data)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	ids := fileIDs(t, c)
	if ids["X/02.flac"] == old || ids["Y/02.flac"] == old {
		t.Errorf("an ambiguous copy took the old id: %v", ids)
	}
}

// Hidden items whose file is missing can be removed.
func TestRemoveMissingFromPlaylist(t *testing.T) {
	ctx := context.Background()
	lib := writeLibrary(t, nil)
	c := newTestCore(t, lib)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	usePersonalFolder(t, c)
	ids := fileIDs(t, c)
	pl, _ := c.CreatePlaylist("P")
	items := []string{ids["A/Album/01.flac"], ids["B/Other/01.flac"], ids["A/Album/02.flac"]}
	if err := c.AddToPlaylist(pl, items, -1); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lib, "B/Other/01.flac")); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveMissingFromPlaylist(pl); err != nil {
		t.Fatal(err)
	}
	if got, want := playlistItems(t, c, pl), []string{items[0], items[2]}; !slices.Equal(got, want) {
		t.Errorf("items = %v, want %v", got, want)
	}
}
