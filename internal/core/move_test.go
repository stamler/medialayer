package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMoveTarget(t *testing.T) {
	for _, tc := range []struct {
		typ, folder, into, name, want, err string
	}{
		{"drive", "Music", "Media", "", "Media/Music", ""},
		{"drive", "Old/Music", "", "", "Music", ""},
		{"drive", "Music", "Music/Sub", "", "", "into itself"},
		{"drive", "Music", "Music", "", "", "into itself"},
		{"drive", "Old/Music", "Old", "", "", "there already"},
		{"drive", "Music", "MusicB", "", "MusicB/Music", ""},
		{"protondrive", "Music", "A/B", "", "A/B/Music", ""},
		{"smb", "share/Music", "share/Media", "", "share/Media/Music", ""},
		{"smb", "share/Music", "other/Media", "", "", "another share"},
		{"smb", "share/Music", "", "", "", "inside a share"},
		{"local", "/Volumes/D/Music", "/Volumes/D/Media", "", "/Volumes/D/Media/Music", ""},
		{"local", "/Volumes/D/Music", "relative", "", "", "not a folder path"},
		{"local", "/Volumes/D/Music", "/Volumes/D/Music/x", "", "", "into itself"},
		{"s3", "bucket/Music", "bucket/Media", "", "", "can't be moved"},
		{"drive", "Music", "Media", "Tunes", "Media/Tunes", ""},
		{"drive", "Old/Music", "Old", "Tunes", "Old/Tunes", ""},
		{"drive", "Music", "", "  ", "", "there already"},
		{"drive", "Music", "Media", "a/b", "", "can't be a folder's name"},
		{"drive", "Music", "Media", "..", "", "can't be a folder's name"},
		{"smb", "share/Music", "share/Media", "a:b", "", "can't be a folder's name"},
		{"local", "/Volumes/D/Music", "/Volumes/D", "Tunes", "/Volumes/D/Tunes", ""},
	} {
		got, err := moveTarget(tc.typ, tc.folder, tc.into, tc.name)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s %s into %q: err = %v, want %q", tc.typ, tc.folder, tc.into, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s %s into %q = %q, %v; want %q", tc.typ, tc.folder, tc.into, got, err, tc.want)
		}
	}
}

func moveJob(t *testing.T, c *Core, id, into, name string) {
	t.Helper()
	if err := c.MoveSource(id, into, name); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	done := c.jobDone
	c.mu.Unlock()
	<-done
	if j := c.Status().Job; j.Phase == PhaseError {
		t.Fatalf("move failed: %s", j.Error)
	}
}

// Moving a secondary and then the primary keeps every file id, reads
// nothing again, and leaves each folder synced in its new place.
func TestMoveSources(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for range 2 { // the second reads the secondary's new copies
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	before := fileIDs(t, c)
	reads := readsUnder(c, "")

	into := t.TempDir()
	moveJob(t, c, "sec1", into, "Renamed copy")
	sec2 := filepath.Join(into, "Renamed copy")
	if _, err := os.Stat(filepath.Join(sec2, "audio/music/A/Album/01.flac")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sec); !os.IsNotExist(err) {
		t.Errorf("the old folder is still there (%v)", err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Folder != sec2 || s.Copies != 0 {
		t.Errorf("secondary = %+v, want synced in %s with nothing copied", s, sec2)
	}

	lib2 := filepath.Join(t.TempDir(), filepath.Base(lib))
	id := c.Status().Sources[0].ID
	moveJob(t, c, id, filepath.Dir(lib2), "")
	if c.Status().Folder != lib2 {
		t.Errorf("library folder = %s, want %s", c.Status().Folder, lib2)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies != 0 {
		t.Errorf("secondary after the primary moved = %+v", s)
	}
	if r := reads(); len(r) != 0 {
		t.Errorf("read %v again", r)
	}
	after := fileIDs(t, c)
	for p, id := range before {
		if after[p] != id {
			t.Errorf("%s: id %q, was %q", p, after[p], id)
		}
	}
	repo := readRepoFile(t, lib2)
	if repo.Primary.Folder != lib2 || len(repo.Members) != 2 || repo.Members[0].Folder != lib2 || repo.Members[1].Folder != sec2 {
		t.Errorf("repo.json = %+v", repo)
	}
	if theirs := readRepoFile(t, sec2); theirs.Primary.Folder != lib2 {
		t.Errorf("the secondary's repo.json names %s", theirs.Primary.Folder)
	}
	claims, _ := filepath.Glob(filepath.Join(lib2, ".medialayer/lease-*.json"))
	for _, p := range claims {
		b, _ := os.ReadFile(p)
		var rec leaseRecord
		if json.Unmarshal(b, &rec) != nil || rec.State != claimReleased {
			t.Errorf("%s: %s, want released", p, b)
		}
	}
	if len(claims) == 0 {
		t.Error("the claim didn't move with the folder")
	}
	if _, err := os.Stat(lib); !os.IsNotExist(err) {
		t.Errorf("the old primary folder is there again (%v)", err)
	}
}

// A move onto an existing folder, or around another source, is refused
// and changes nothing.
func TestMoveSourceRefusals(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.MoveSource("sec1", lib, ""); err == nil || !strings.Contains(err.Error(), "another of the library's folders") {
		t.Errorf("into the primary: err = %v", err)
	}
	if err := c.MoveSource("nope", t.TempDir(), ""); err == nil {
		t.Error("moved an unknown source")
	}
	into := t.TempDir()
	write(t, filepath.Join(into, filepath.Base(sec), "x"), []byte("x"))
	if err := c.MoveSource("sec1", into, ""); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	done := c.jobDone
	c.mu.Unlock()
	<-done
	if j := c.Status().Job; j.Phase != PhaseError || !strings.Contains(j.Error, "already exists") {
		t.Errorf("job = %+v, want already exists", j)
	}
	if s := mirrorOf(t, c, "sec1"); s.Folder != sec {
		t.Errorf("secondary folder = %s, want %s", s.Folder, sec)
	}
	if _, err := os.Stat(filepath.Join(sec, ".medialayer/member.json")); err != nil {
		t.Error(err)
	}
}

// A known library whose folder was moved elsewhere is not made again,
// empty, at its old place.
func TestSyncRefusesAGoneFolder(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(lib, lib+"-moved"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.fsys = nil
	c.mu.Unlock()
	if err := c.sync(ctx); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("err = %v, want the folder is gone", err)
	}
	if _, err := os.Stat(lib); !os.IsNotExist(err) {
		t.Errorf("the old folder was made again (%v)", err)
	}
	if n := len(c.Status().Sources); n != 2 {
		t.Errorf("%d sources, want the secondary kept", n)
	}
}

// A move cut short by a quit after the folder moved, but before the
// settings followed, is finished by the next sync; one cut short before
// the folder moved changes nothing.
func TestFolderMoveCutShortByAQuit(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for range 2 {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reads := readsUnder(c, "")

	// The secondary's folder moved; the quit came before the settings.
	sec2 := filepath.Join(t.TempDir(), "Moved copy")
	if err := os.Rename(sec, sec2); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.settings.Moving = &folderMove{ID: "sec1", From: sec, To: sec2}
	_ = c.saveSettings()
	c.mu.Unlock()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Folder != sec2 || s.Copies != 0 {
		t.Errorf("secondary = %+v, want synced in %s with nothing copied", s, sec2)
	}
	if r := reads(); len(r) != 0 {
		t.Errorf("read %v again", r)
	}

	// The primary's move kept, then the quit before it began.
	c.mu.Lock()
	c.settings.Moving = &folderMove{ID: c.primaryID(), From: lib, To: filepath.Join(t.TempDir(), "never")}
	_ = c.saveSettings()
	c.mu.Unlock()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	folder, moving := c.settings.Folder, c.settings.Moving
	c.mu.Unlock()
	if folder != lib || moving != nil {
		t.Errorf("folder %s, moving %+v; want %s and nothing", folder, moving, lib)
	}
}
