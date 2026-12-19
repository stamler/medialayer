package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mewkiz/flac"
	"github.com/mewkiz/flac/frame"
	"github.com/mewkiz/flac/meta"

	"github.com/stamler/medialayer/internal/index"
)

// newMirrorCore is a test core with a primary library of 64 files (so one
// change stays under the 5% limit) and one empty local secondary.
func newMirrorCore(t *testing.T) (c *Core, lib, sec string) {
	t.Helper()
	lib = writeLibrary(t, nil)
	for i := range 60 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Extras/%02d.txt", i)), []byte(fmt.Sprint("extra ", i)))
	}
	sec = filepath.Join(t.TempDir(), "Backup")
	c = newTestCore(t, lib)
	c.mu.Lock()
	c.settings.PrimaryRemote, c.settings.Folder = localPrimary, lib
	c.settings.Secondaries = []source{{ID: "sec1", Folder: sec}}
	c.mu.Unlock()
	return c, lib, sec
}

func write(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mirrorOf(t *testing.T, c *Core, id string) SourceStatus {
	t.Helper()
	for _, s := range c.Status().Sources {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no source %s", id)
	return SourceStatus{}
}

// trashed lists the paths under the secondary's trash, without the
// per-sync time folder.
func trashed(t *testing.T, sec string) []string {
	t.Helper()
	var out []string
	root := filepath.Join(sec, ".medialayer", "trash")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(root, p)
			_, rest, _ := strings.Cut(filepath.ToSlash(rel), "/")
			out = append(out, rest)
		}
		return nil
	})
	return out
}

func TestMirrorCopiesLibraryAndRepository(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies != 64 || s.Error != "" {
		t.Fatalf("secondary = %+v, want synced with 64 copies", s)
	}
	for _, p := range []string{"audio/music/A/Album/01.flac", "audio/music/notes.txt", "audio/music/Extras/59.txt", ".medialayer/repo.json", ".medialayer/snapshots/000001.sqlite"} {
		want, _ := os.ReadFile(filepath.Join(lib, p))
		got, err := os.ReadFile(filepath.Join(sec, p))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s not copied (%v)", p, err)
		}
	}
	var repo repoRecord
	b, _ := os.ReadFile(filepath.Join(sec, ".medialayer/repo.json"))
	if err := json.Unmarshal(b, &repo); err != nil {
		t.Fatal(err)
	}
	if len(repo.Members) != 2 || repo.Members[1].Replica != "sec1" || repo.Members[1].Type != "local" {
		t.Errorf("members = %+v", repo.Members)
	}
	if repo.Primary.Replica != replica {
		t.Errorf("primary = %+v", repo.Primary)
	}
	var m memberRecord
	b, _ = os.ReadFile(filepath.Join(sec, ".medialayer/member.json"))
	if err := json.Unmarshal(b, &m); err != nil || m.State != "synced" || m.Snapshot != "000001.sqlite" || m.LibraryID != repo.LibraryID {
		t.Errorf("member.json = %s (%v)", b, err)
	}

	// Nothing changed: nothing copied.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies+s.Replaces+s.Deletes != 0 {
		t.Errorf("unchanged sync = %+v", s)
	}
}

// A file removed from the Primary by hand comes back (rule 9: only a
// delete in MediaLayer removes a track), and a file edited on the
// Secondary is replaced, its edit kept in the Trash.
func TestMirrorRestoresRemovedAndReplacesEditedFiles(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lib, "audio/music/notes.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(sec, "audio/music/Extras/01.txt"), []byte("edited on the secondary"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Deletes != 0 || s.Replaces != 1 {
		t.Fatalf("secondary = %+v, want 1 replace and no deletes", s)
	}
	for _, dir := range []string{lib, sec} {
		if _, err := os.Stat(filepath.Join(dir, "audio/music/notes.txt")); err != nil {
			t.Errorf("notes.txt: %v", err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(sec, "audio/music/Extras/01.txt")); string(b) != "extra 1" {
		t.Errorf("audio/music/Extras/01.txt = %q, want the primary's copy", b)
	}
	if got := strings.Join(trashed(t, sec), ","); got != "audio/music/Extras/01.txt" {
		t.Errorf("trash holds %q", got)
	}
	b, _ := os.ReadFile(filepath.Join(sec, ".medialayer/trash", firstDir(t, filepath.Join(sec, ".medialayer/trash")), "audio/music/Extras/01.txt"))
	if string(b) != "edited on the secondary" {
		t.Errorf("trash has %q, want the secondary's edit", b)
	}
}

func firstDir(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no folders in %s (%v)", dir, err)
	}
	return entries[0].Name()
}

// Most of the Library gone from the Primary stops the Sync (rule 1):
// nothing changes until the user says the Primary is right, and then
// the files come back from the Secondary (rule 9).
func TestMirrorStopsOnMassChange(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(lib, "audio/music/Extras")); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	s := mirrorOf(t, c, "sec1")
	if s.State != MirrorPaused || !strings.Contains(s.Error, "far fewer files") {
		t.Fatalf("secondary = %+v, want paused: far fewer files", s)
	}
	if _, err := os.Stat(filepath.Join(sec, "audio/music/Extras/00.txt")); err != nil {
		t.Error("a stopped sync removed files")
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/Extras/00.txt")); err == nil {
		t.Error("a stopped sync restored files")
	}
	if b, _ := os.ReadFile(filepath.Join(sec, ".medialayer/member.json")); !strings.Contains(string(b), `"state":"synced"`) {
		t.Errorf("member.json = %s, want it as it was", b)
	}
	// A sync without a yes stays stopped.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused {
		t.Fatalf("secondary = %+v, want still paused", s)
	}
	// A yes to another stop does not go ahead.
	c.mu.Lock()
	c.approvedPause = "stop\x00not this one"
	c.mu.Unlock()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused {
		t.Fatalf("a yes to another stop went ahead: %+v", s)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Deletes != 0 {
		t.Fatalf("secondary = %+v, want synced with no deletes", s)
	}
	for i := range 60 {
		if _, err := os.Stat(filepath.Join(lib, fmt.Sprintf("audio/music/Extras/%02d.txt", i))); err != nil {
			t.Fatalf("not restored to the Primary: %v", err)
		}
	}
	if n := len(trashed(t, sec)); n != 0 {
		t.Errorf("trash holds %d files, want none", n)
	}
}

func TestMirrorRefusesOtherLibraryAndNewerGeneration(t *testing.T) {
	ctx := context.Background()
	for name, repo := range map[string]repoRecord{
		"other library":    {Format: repoFormat, LibraryID: "someone-else", Generation: 1},
		"newer generation": {Format: repoFormat, Generation: 2}, // library id filled in below
	} {
		t.Run(name, func(t *testing.T) {
			c, lib, sec := newMirrorCore(t)
			c.mu.Lock()
			c.settings.Secondaries = nil
			c.mu.Unlock()
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			primary, err := readRepo(ctx, c.fsys)
			if err != nil {
				t.Fatal(err)
			}
			if repo.LibraryID == "" {
				repo.LibraryID = primary.LibraryID
			}
			b, _ := json.Marshal(repo)
			write(t, filepath.Join(sec, ".medialayer/repo.json"), b)
			write(t, filepath.Join(sec, "mine.txt"), []byte("keep me"))
			c.mu.Lock()
			c.settings.Secondaries = []source{{ID: "sec1", Folder: sec}}
			c.mu.Unlock()
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			if s := mirrorOf(t, c, "sec1"); s.State != MirrorError || s.Error == "" {
				t.Errorf("secondary = %+v, want an error", s)
			}
			if _, err := os.Stat(filepath.Join(sec, "mine.txt")); err != nil {
				t.Error("the secondary was changed")
			}
			if _, err := os.Stat(filepath.Join(sec, "audio/music/notes.txt")); err == nil {
				t.Error("files were copied to the secondary")
			}
			_ = lib
		})
	}
}

// The Sync empties what has been in a Trash for 30 days, the Trash
// folders of older versions of MediaLayer too.
func TestEmptyTrashAfter30Days(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := now.Add(-31 * 24 * time.Hour).Format(trashStamp)
	recent := now.Add(-29*24*time.Hour).Format(trashStamp) + "-abc-1"
	for _, dir := range []string{lib, sec} {
		for _, d := range []string{old, recent, "not-a-time"} {
			write(t, filepath.Join(dir, ".medialayer/trash", d, "audio/music/a/b.flac"), []byte("x"))
		}
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lib, sec} {
		for d, want := range map[string]bool{old: false, recent: true, "not-a-time": true} {
			_, err := os.Stat(filepath.Join(dir, ".medialayer/trash", d, "audio/music/a/b.flac"))
			if (err == nil) != want {
				t.Errorf("%s: %s kept = %v, want %v", dir, d, err == nil, want)
			}
		}
	}
}

func TestAddSecondaryRefusesOverlaps(t *testing.T) {
	c, _, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Folder = "Music"
	c.mu.Unlock()
	for _, tc := range []struct{ remote, folder string }{
		{"", "relative/path"},
		{"", sec},             // already a secondary
		{"", sec + "/Inside"}, // inside one
		{"nosuch", "Backup"},  // not connected
		{remoteName, ""},      // top of the drive
		{remoteName, "Music/.."},
	} {
		if err := c.AddSecondary(tc.remote, tc.folder); err == nil {
			t.Errorf("AddSecondary(%q, %q) was allowed", tc.remote, tc.folder)
		}
	}
	for _, tc := range [][2]string{{"Music", "Music"}, {"Music/Backup", "Music"}, {"Music", "Music/Backup"}} {
		if !overlaps(tc[0], tc[1]) {
			t.Errorf("overlaps(%q, %q) = false", tc[0], tc[1])
		}
	}
	if overlaps("Music", "Music Backup") {
		t.Error(`"Music" and "Music Backup" overlap`)
	}
}

func TestMirrorRefusesUnsafeFolders(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(lib, sec string) string{
		"not empty, not a library": func(lib, sec string) string {
			write(t, filepath.Join(sec, "taxes/2025.pdf"), []byte("keep me"))
			return sec
		},
		"the primary itself": func(lib, sec string) string { return lib },
		"inside the primary": func(lib, sec string) string { return filepath.Join(lib, "Backup") },
		"holds the primary":  func(lib, sec string) string { return filepath.Dir(lib) },
	} {
		t.Run(name, func(t *testing.T) {
			c, lib, sec := newMirrorCore(t)
			folder := setup(lib, sec)
			c.mu.Lock()
			c.settings.Secondaries = []source{{ID: "sec1", Folder: folder}}
			c.mu.Unlock()
			// The core's own data folder sits beside the library in tests.
			data, _ := filepath.Rel(filepath.Dir(lib), c.dataDir)
			tree := func() map[string]bool {
				m := snapshotTree(t, filepath.Dir(lib))
				for p := range m {
					if strings.HasPrefix(p, filepath.ToSlash(data)+"/") {
						delete(m, p)
					}
				}
				return m
			}
			before := tree()
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			if s := mirrorOf(t, c, "sec1"); s.State != MirrorError || s.Error == "" {
				t.Errorf("secondary = %+v, want an error", s)
			}
			// Nothing outside the primary's own .medialayer changed.
			after := tree()
			for p := range after {
				if !before[p] && !strings.Contains(p, ".medialayer/") {
					t.Errorf("%s appeared", p)
				}
			}
			for p := range before {
				if !after[p] && !strings.Contains(p, ".medialayer/") {
					t.Errorf("%s disappeared", p)
				}
			}
			if _, err := os.Stat(filepath.Join(sec, "taxes/2025.pdf")); name == "not empty, not a library" && err != nil {
				t.Error("the folder's own file was moved")
			}
		})
	}
}

// snapshotTree lists every file under dir.
func snapshotTree(t *testing.T, dir string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	return out
}

func TestMirrorIgnoresSystemFiles(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(sec, ".DS_Store"), []byte("finder"))
	write(t, filepath.Join(sec, "audio/music/A/._01.flac"), []byte("appledouble"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Deletes != 0 {
		t.Errorf("secondary = %+v, want no deletes", s)
	}
	if _, err := os.Stat(filepath.Join(sec, ".DS_Store")); err != nil {
		t.Error(".DS_Store was moved")
	}
}

func TestCheckLocalFolder(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, bad := range []string{"/", "/Volumes/Music", home, filepath.Join(home, "Library/CloudStorage/GoogleDrive-x/My Drive")} {
		if checkLocalFolder(bad) == nil {
			t.Errorf("%s was allowed", bad)
		}
	}
	for _, ok := range []string{"/Volumes/Music/Backup", filepath.Join(home, "Music/Backup")} {
		if err := checkLocalFolder(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

func TestMirrorResumesCutShortFirstCopy(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	// As if the first copy stopped before repo.json was written.
	if err := os.Remove(filepath.Join(sec, ".medialayer/repo.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(sec, "audio/music/notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies != 1 {
		t.Errorf("secondary = %+v, want synced with 1 copy", s)
	}
	if _, err := os.Stat(filepath.Join(sec, ".medialayer/repo.json")); err != nil {
		t.Error("repo.json was not written")
	}
}

func TestMirrorMatchesDecomposedNames(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	composed, decomposed := "audio/music/Extras/Caf\u00e9.txt", "audio/music/Extras/Cafe\u0301.txt"
	write(t, filepath.Join(lib, composed), []byte("same"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	// As an HFS+ disk keeps the name.
	if err := os.Rename(filepath.Join(sec, composed), filepath.Join(sec, decomposed)); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies+s.Deletes+s.Replaces != 0 {
		t.Errorf("secondary = %+v, want nothing to do", s)
	}
}

func TestIsFull(t *testing.T) {
	for err, want := range map[error]bool{
		fmt.Errorf("googleapi: Error 403: The user's Drive storage quota has been exceeded., storageQuotaExceeded"): true,
		fmt.Errorf("write: %w", syscall.ENOSPC):                                              true,
		fmt.Errorf("googleapi: Error 403: User rate limit exceeded., userRateLimitExceeded"): false,
		nil: false,
	} {
		if got := isFull(err); got != want {
			t.Errorf("isFull(%v) = %v", err, got)
		}
	}
}

func TestMirrorCarriesEachIndexVersion(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(lib, "audio/music/C/New/01.flac"), testFLAC([]string{"TITLE=New"}, nil, 1000))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	var m memberRecord
	b, _ := os.ReadFile(filepath.Join(sec, ".medialayer/member.json"))
	if err := json.Unmarshal(b, &m); err != nil || m.State != "synced" || m.Version != 2 || m.Snapshot != "000002.sqlite" || m.Generation != 1 {
		t.Fatalf("member.json = %s (%v)", b, err)
	}
	snaps, _ := os.ReadDir(filepath.Join(sec, ".medialayer/snapshots"))
	// The status names the version the secondary matches, for the app's
	// Clouds column.
	if st := c.Status().Sources; len(st) != 2 || st[1].State != MirrorSynced || st[1].Version != 2 {
		t.Errorf("secondary status = %+v, want synced at version 2", st)
	}
	if len(snaps) != 1 || snaps[0].Name() != "000002.sqlite" {
		t.Errorf("secondary snapshots = %v, want only 000002.sqlite", snaps)
	}
	// The secondary's snapshot is that version of the index, with the
	// new track in it.
	sdb, err := index.Open(filepath.Join(sec, ".medialayer/snapshots/000002.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sdb.Close() }()
	if v, _ := sdb.Meta("version"); v != "2" {
		t.Errorf("snapshot version = %q", v)
	}
	if n, _ := sdb.TrackCount(); n != 4 {
		t.Errorf("snapshot has %d tracks, want 4", n)
	}
}

// promote runs Promote and waits for its job.
func promote(t *testing.T, c *Core, id string) error {
	t.Helper()
	if err := c.Promote(id); err != nil {
		return err
	}
	c.mu.Lock()
	done := c.jobDone
	c.mu.Unlock()
	<-done
	if st := c.Status(); st.Job.Phase == PhaseError {
		return errors.New(st.Job.Error)
	}
	return nil
}

func readRepoFile(t *testing.T, dir string) repoRecord {
	t.Helper()
	var r repoRecord
	b, _ := os.ReadFile(filepath.Join(dir, ".medialayer/repo.json"))
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPromoteAndBack(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := promote(t, c, "sec1"); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{sec, lib} {
		if r := readRepoFile(t, dir); r.Generation != 2 || r.Primary.Replica != "sec1" || r.Primary.Folder != sec {
			t.Errorf("%s repo.json = %+v", dir, r)
		}
	}
	st := c.Status()
	if len(st.Sources) != 2 || !st.Sources[0].Primary || st.Sources[0].Folder != sec || st.Sources[1].Folder != lib || st.Sources[1].ID != replica {
		t.Fatalf("sources = %+v", st.Sources)
	}
	// The promotion's own second sync makes the old primary a synced
	// secondary, so going back works straight away.
	if s := mirrorOf(t, c, replica); s.State != MirrorSynced || s.Copies+s.Replaces+s.Deletes != 0 {
		t.Fatalf("old primary as a secondary = %+v", s)
	}
	if err := promote(t, c, replica); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{sec, lib} {
		if r := readRepoFile(t, dir); r.Generation != 3 || r.Primary.Replica != replica || r.Primary.Folder != lib {
			t.Errorf("%s repo.json = %+v", dir, r)
		}
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("secondary after going back = %+v", s)
	}
	var m memberRecord
	b, _ := os.ReadFile(filepath.Join(sec, ".medialayer/member.json"))
	if err := json.Unmarshal(b, &m); err != nil || m.Generation != 3 || m.State != "synced" {
		t.Errorf("member.json = %s", b)
	}
	if _, err := os.Stat(filepath.Join(lib, trashDir)); !os.IsNotExist(err) {
		t.Errorf("the old primary has a trash folder (%v)", err)
	}
}

// Changes made since the last sync, on either side, are caught up before
// the switch, so nothing is lost from the old primary.
func TestPromoteCatchesUpFirst(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(lib, "audio/music/New/added.txt"), []byte("added after the sync"))
	if err := os.Remove(filepath.Join(sec, "audio/music/Extras/00.txt")); err != nil {
		t.Fatal(err)
	}
	if err := promote(t, c, "sec1"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"audio/music/New/added.txt", "audio/music/Extras/00.txt"} {
		for _, dir := range []string{lib, sec} {
			if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
				t.Errorf("%s: %v", filepath.Join(dir, p), err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(lib, trashDir)); !os.IsNotExist(err) {
		t.Errorf("the old primary has a trash folder (%v)", err)
	}
}

// A file that changed on the demoted primary is not replaced without
// asking, however few there are. A new file there is imported.
func TestDemotedPrimaryAsksFirst(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.settings.ReviewFirst = "sec1"
	c.mu.Unlock()
	write(t, filepath.Join(sec, "audio/music/Extras/01.txt"), []byte("edited on the secondary"))
	write(t, filepath.Join(sec, "audio/music/Stray/one.flac"), encodedFLAC(t, "New", 9, 4096))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused || s.Replaces != 1 || !strings.Contains(s.Error, "was the primary") {
		t.Fatalf("secondary = %+v, want a pause for one replace", s)
	}
	if b, _ := os.ReadFile(filepath.Join(sec, "audio/music/Extras/01.txt")); string(b) != "edited on the secondary" {
		t.Errorf("the edit went: %q", b)
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/Stray/one.flac")); err != nil {
		t.Errorf("the new file wasn't imported: %v", err)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after approval = %+v", s)
	}
	if b, _ := os.ReadFile(filepath.Join(sec, "audio/music/Extras/01.txt")); string(b) != "extra 1" {
		t.Errorf("audio/music/Extras/01.txt = %q after approval", b)
	}
	c.mu.Lock()
	left := c.settings.ReviewFirst
	c.mu.Unlock()
	if left != "" {
		t.Errorf("ReviewFirst = %q after a synced sync", left)
	}
}

func TestPromoteRefusesForeignFolder(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	r := readRepoFile(t, sec)
	r.LibraryID = "other"
	b, _ := json.Marshal(r)
	write(t, filepath.Join(sec, ".medialayer/repo.json"), b)
	if err := promote(t, c, "sec1"); err == nil {
		t.Error("promoted a folder holding another library")
	}
	if r := readRepoFile(t, lib); r.Generation != 1 || r.Primary.Replica != replica {
		t.Errorf("primary repo.json changed: %+v", r)
	}
}

// Another device, or this one after picking the folder again, opens a
// promoted primary directly.
func TestOpenPromotedPrimary(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := promote(t, c, "sec1"); err != nil {
		t.Fatal(err)
	}
	b := newTestCore(t, sec)
	b.mu.Lock()
	b.settings.PrimaryRemote, b.settings.Folder, b.settings.Picked = localPrimary, sec, true
	b.mu.Unlock()
	if err := b.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.sync(ctx); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	id := b.settings.PrimaryID
	b.mu.Unlock()
	if id != "sec1" {
		t.Errorf("PrimaryID = %q, want sec1", id)
	}
}

// A device still set up for the old primary stops, and so does one that
// picks the demoted primary, even at the same path as the new one.
func TestOldPrimaryRefusedAfterPromotion(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := promote(t, c, "sec1"); err != nil {
		t.Fatal(err)
	}
	for _, picked := range []bool{false, true} {
		b := newTestCore(t, lib)
		b.mu.Lock()
		b.settings.PrimaryRemote, b.settings.Folder, b.settings.Picked = localPrimary, lib, picked
		b.mu.Unlock()
		if err := b.sync(ctx); err == nil || !strings.Contains(err.Error(), "moved") && !strings.Contains(err.Error(), "secondary") {
			t.Errorf("picked=%v: sync = %v, want a refusal", picked, err)
		}
	}
}

// Picking a secondary as the library folder is refused.
func TestPickedSecondaryRefused(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	b := newTestCore(t, sec)
	b.mu.Lock()
	b.settings.PrimaryRemote, b.settings.Folder, b.settings.Picked = localPrimary, sec, true
	b.mu.Unlock()
	if err := b.sync(ctx); err == nil || !strings.Contains(err.Error(), "secondary") {
		t.Errorf("sync = %v, want a refusal", err)
	}
}

func readMember(t *testing.T, sec string) memberRecord {
	t.Helper()
	var m memberRecord
	b, err := os.ReadFile(filepath.Join(sec, ".medialayer/member.json"))
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Outside audio changes count over a day (rule 11): three in one Sync
// go ahead, two more the same day pause, and a day later they go.
func TestMirrorCountsChangesOverADay(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for i := range 8 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "Old", int64(i), 4096))
	}
	if err := c.sync(ctx); err != nil { // 72 files: 4 a day go ahead
		t.Fatal(err)
	}
	newAudio := func(from, to int) {
		for i := from; i < to; i++ {
			write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "Old", int64(100+i), 4096))
		}
	}
	same := func(p string) bool {
		a, _ := os.ReadFile(filepath.Join(lib, p))
		b, _ := os.ReadFile(filepath.Join(sec, p))
		return bytes.Equal(a, b)
	}
	newAudio(0, 3)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Replaces != 3 || !same("audio/music/Rip/02.flac") {
		t.Fatalf("secondary = %+v, want synced with 3 replaces", s)
	}
	newAudio(3, 5)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused || same("audio/music/Rip/03.flac") {
		t.Fatalf("secondary = %+v, want paused, 3 + 2 changes in a day", s)
	}
	// Waiting does not count them again.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	n := 0
	for _, r := range c.settings.OutsideRecent {
		n += r.Changes
	}
	// A day later, the first three no longer count.
	for i := range c.settings.OutsideRecent {
		c.settings.OutsideRecent[i].At = c.settings.OutsideRecent[i].At.Add(-25 * time.Hour)
	}
	c.mu.Unlock()
	if n != 3 {
		t.Fatalf("%d outside changes counted, want 3", n)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || !same("audio/music/Rip/04.flac") {
		t.Fatalf("secondary = %+v, want synced a day later", s)
	}
}

func TestMirrorDoesNotCountTagEdits(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for i := range 8 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "Old", int64(i), 4096))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Retagging all eight changes no audio, and neither does encoding
	// the same audio another way, as a re-encode at another level would.
	for i := range 8 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "A new, longer title", int64(i), 1024))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Replaces != 8 || s.TagOnly != 8 {
		t.Fatalf("secondary = %+v, want synced with 8 tag-only replaces", s)
	}
	got, _ := os.ReadFile(filepath.Join(sec, "audio/music/Rip/03.flac"))
	if want, _ := os.ReadFile(filepath.Join(lib, "audio/music/Rip/03.flac")); !bytes.Equal(got, want) {
		t.Error("the retagged file wasn't copied")
	}
	if m := readMember(t, sec); len(m.Recent) != 0 {
		t.Errorf("member.json recent = %+v, want tag edits not counted", m.Recent)
	}
	// The primary's hashes are in the index, and on this device.
	var n int
	if err := c.currentDB().SQL().QueryRow(
		`SELECT count(*) FROM file WHERE path LIKE 'audio/music/Rip/%' AND length(audio_sha256) = 32`).Scan(&n); err != nil || n != 8 {
		t.Errorf("%d retagged files have audio_sha256 in the index (%v), want 8", n, err)
	}
	if _, err := os.Stat(filepath.Join(c.dataDir, factsFile)); err != nil {
		t.Errorf("no %s: %v", factsFile, err)
	}

	// New audio in five files is a real change: past the limit (4 of 72
	// files), it pauses, and those five are not copied.
	for i := range 5 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "A new, longer title", int64(100+i), 1024))
	}
	// And a tag edit in another, which is not counted, and is copied
	// during the pause.
	write(t, filepath.Join(lib, "audio/music/Rip/07.flac"), encodedFLAC(t, "Again", 7, 1024))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused || s.Replaces != 1 || s.TagOnly != 1 {
		t.Fatalf("secondary = %+v, want paused with 1 tag-only replace", s)
	}
	for i, p := range []string{"audio/music/Rip/00.flac", "audio/music/Rip/07.flac"} {
		got, _ := os.ReadFile(filepath.Join(sec, p))
		want, _ := os.ReadFile(filepath.Join(lib, p))
		if bytes.Equal(got, want) != (i == 1) {
			t.Errorf("%s copied = %v, want %v", p, bytes.Equal(got, want), i == 1)
		}
	}
	// Accepting the changes copies them.
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after accepting = %+v (job %+v)", s, c.Status().Job)
	}
	got, _ = os.ReadFile(filepath.Join(sec, "audio/music/Rip/00.flac"))
	if want, _ := os.ReadFile(filepath.Join(lib, "audio/music/Rip/00.flac")); !bytes.Equal(got, want) {
		t.Error("an accepted change wasn't copied")
	}
}

func waitJob(c *Core) {
	for {
		c.mu.Lock()
		done := c.jobDone
		c.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// encodedFLAC is a real FLAC file, 16-bit stereo at 44.1 kHz, of 5,000
// samples of noise from seed, with a TITLE tag; blockSize changes how
// the same audio is encoded.
func encodedFLAC(t *testing.T, title string, seed int64, blockSize int) []byte {
	t.Helper()
	return longFLAC(t, title, seed, blockSize, 5000)
}

// longFLAC is encodedFLAC with n samples.
func longFLAC(t *testing.T, title string, seed int64, blockSize, n int) []byte {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	audio := [2][]int32{make([]int32, n), make([]int32, n)}
	for i := range n {
		audio[0][i], audio[1][i] = int32(r.Intn(1<<16)-1<<15), int32(r.Intn(1<<16)-1<<15)
	}
	info := &meta.StreamInfo{BlockSizeMin: uint16(blockSize), BlockSizeMax: uint16(blockSize),
		SampleRate: 44100, NChannels: 2, BitsPerSample: 16, NSamples: uint64(n)}
	tags := &meta.Block{Header: meta.Header{Type: meta.TypeVorbisComment, Length: 1}, // any length: the encoder works it out
		Body: &meta.VorbisComment{Vendor: "test", Tags: [][2]string{{"TITLE", title}}}}
	var b bytes.Buffer
	enc, err := flac.NewEncoder(&b, info, tags)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < n; off += blockSize {
		size := min(blockSize, n-off)
		f := &frame.Frame{Header: frame.Header{HasFixedBlockSize: true, BlockSize: uint16(size),
			SampleRate: 44100, Channels: frame.ChannelsLR, BitsPerSample: 16}}
		for c := range 2 {
			f.Subframes = append(f.Subframes, &frame.Subframe{SubHeader: frame.SubHeader{Pred: frame.PredVerbatim},
				Samples: append([]int32(nil), audio[c][off:off+size]...), NSamples: size})
		}
		if err := enc.WriteFrame(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A switch of the primary cut short after its new repo.json reached the
// target (and, in the second case, the old primary too), but before this
// device saved its settings, is finished by the next sync rather than
// leaving the library stuck.
func TestInterruptedSwitchIsFinished(t *testing.T) {
	for _, bothWritten := range []bool{false, true} {
		t.Run(fmt.Sprint("old primary written ", bothWritten), func(t *testing.T) {
			ctx := context.Background()
			c, lib, sec := newMirrorCore(t)
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			next := readRepoFile(t, lib)
			next.Generation++
			next.Primary = member{Replica: "sec1", Type: "local", Folder: sec}
			next.ChangedBy = c.deviceID()
			next.Members = []member{next.Primary, {Replica: replica, Type: "local", Folder: lib}}
			b, _ := json.Marshal(next)
			dirs := []string{sec}
			if bothWritten {
				dirs = append(dirs, lib)
			}
			for _, d := range dirs {
				write(t, filepath.Join(d, ".medialayer/repo.json"), b)
			}
			if err := c.sync(ctx); !errors.Is(err, errSwitchFinished) {
				t.Fatalf("sync = %v, want the switch finished", err)
			}
			for _, dir := range []string{sec, lib} {
				if r := readRepoFile(t, dir); r.Generation != next.Generation || r.Primary.Replica != "sec1" {
					t.Errorf("%s repo.json = %+v", dir, r)
				}
			}
			st := c.Status()
			if len(st.Sources) != 2 || !st.Sources[0].Primary || st.Sources[0].Folder != sec || st.Sources[1].ID != replica {
				t.Fatalf("sources = %+v", st.Sources)
			}
			// The sync that follows runs from the new primary.
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			if s := mirrorOf(t, c, replica); s.State != MirrorSynced {
				t.Fatalf("old primary as a secondary = %+v", s)
			}
		})
	}
}

// The sync that finds an interrupted switch starts the sync from the new
// primary by itself.
func TestInterruptedSwitchSyncsAgain(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	next := readRepoFile(t, lib)
	next.Generation++
	next.Primary = member{Replica: "sec1", Type: "local", Folder: sec}
	next.ChangedBy = c.deviceID()
	next.Members = []member{next.Primary, {Replica: replica, Type: "local", Folder: lib}}
	b, _ := json.Marshal(next)
	write(t, filepath.Join(sec, ".medialayer/repo.json"), b)
	if err := c.StartSync(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		done := c.jobDone
		c.mu.Unlock()
		if done == nil {
			break
		}
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			t.Fatal("syncs didn't end")
		}
	}
	if st := c.Status(); st.Job.Phase != PhaseDone || !strings.Contains(st.Notice, "cut short") {
		t.Fatalf("job = %+v, notice %q", st.Job, st.Notice)
	}
	if s := mirrorOf(t, c, replica); s.State != MirrorSynced {
		t.Fatalf("old primary as a secondary = %+v", s)
	}
	if r := readRepoFile(t, lib); r.Primary.Replica != "sec1" {
		t.Fatalf("old primary's repo.json = %+v", r)
	}
}

// A copy that was written to and is now gone, or emptied, is not filled
// again from scratch, and a copy on a disk that isn't connected is
// offline, not an error; both sync again once they are back.
func TestMirrorNeverRefillsAGoneCopy(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	written := c.settings.Secondaries[0].Written
	c.mu.Unlock()
	if !written {
		t.Fatal("a synced secondary isn't recorded as written to")
	}
	aside := sec + "-aside"
	if err := os.Rename(sec, aside); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorError || !strings.Contains(s.Error, "won't make it again") {
		t.Errorf("gone copy = %+v", s)
	}
	if _, err := os.Stat(sec); err == nil {
		t.Error("the gone copy's folder was made again")
	}
	if err := os.Rename(aside, sec); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Errorf("back again = %+v", s)
	}
	// Emptied of its .medialayer, the music still there: not taken over.
	if err := os.Rename(filepath.Join(sec, ".medialayer"), aside); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorError {
		t.Errorf("emptied copy = %+v", s)
	}
	if err := os.Rename(aside, filepath.Join(sec, ".medialayer")); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}

	// On a disk: offline while its volume isn't mounted. (Here the
	// "volumes" folder is on the same device as its parent, so nothing
	// under it is a mount point.)
	vols := t.TempDir()
	old := volumesDir
	volumesDir = vols
	t.Cleanup(func() { volumesDir = old })
	c.mu.Lock()
	c.settings.Secondaries = append(c.settings.Secondaries, source{ID: "disk", Folder: filepath.Join(vols, "Disk", "Music")})
	c.mu.Unlock()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "disk"); s.State != MirrorOffline {
		t.Errorf("unmounted disk = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(vols, "Disk")); err == nil {
		t.Error("wrote to an unmounted disk's folder")
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Errorf("the other copy = %+v", s)
	}
}

// A copy synced before Written was kept is recorded by check() when it
// finds the library there, even in a sync that then refuses it.
func TestMirrorRecordsOlderCopiesAsWritten(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.settings.Secondaries[0].Written = false
	c.mu.Unlock()
	// A newer generation there: refused after check, before any write.
	p := filepath.Join(sec, ".medialayer", "repo.json")
	var repo map[string]any
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &repo); err != nil {
		t.Fatal(err)
	}
	repo["generation"] = repo["generation"].(float64) + 5
	b, _ = json.Marshal(repo)
	write(t, p, b)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorError {
		t.Fatalf("secondary = %+v, want refused", s)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.settings.Secondaries[0].Written {
		t.Error("not recorded")
	}
}

// Settings from before Written was kept take every secondary as written
// to; new ones keep the flags as they are.
func TestSettingsFromBeforeTakeSecondariesAsWritten(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "settings.json"), []byte(`{"folder":"Music","device_id":"d","secondaries":[{"id":"s","folder":"/x"}]}`))
	c, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !c.settings.Secondaries[0].Written || !c.settings.WrittenKept {
		t.Errorf("settings = %+v", c.settings)
	}
	_ = c.Close()
	c2, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if !c2.settings.WrittenKept {
		t.Error("new settings don't keep the flags")
	}
}

func TestDiskOffline(t *testing.T) {
	vols := t.TempDir()
	old := volumesDir
	volumesDir = vols
	t.Cleanup(func() { volumesDir = old })
	if err := os.Mkdir(filepath.Join(vols, "Left over"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(vols, "Macintosh HD")); err != nil {
		t.Fatal(err)
	}
	for folder, want := range map[string]bool{
		filepath.Join(vols, "Gone", "Music"):         true,  // not there at all
		filepath.Join(vols, "Left over", "Music"):    true,  // a folder, not a mounted disk
		filepath.Join(vols, "Macintosh HD", "Music"): false, // the startup disk's link
		"/Users/me/Music":                            false,
	} {
		if got := diskOffline(folder); got != want {
			t.Errorf("diskOffline(%s) = %v", folder, got)
		}
	}
	if _, err := os.Stat("/proc/self"); err == nil && !isMountPoint("/proc") {
		t.Error("/proc isn't taken for a mount point")
	}
}

// A disk unplugged after its check, whose write then failed, shows as
// offline, so plugging it in again syncs it; a folder still there keeps
// its error.
func TestMirrorUnpluggedAfterCheckIsOffline(t *testing.T) {
	vols := t.TempDir() // nothing under it is a mount point
	old := volumesDir
	volumesDir = vols
	t.Cleanup(func() { volumesDir = old })
	c := &Core{}
	secs := []source{{ID: "disk", Folder: filepath.Join(vols, "Disk", "Music")}, {ID: "here", Folder: t.TempDir()}}
	for _, s := range secs {
		c.setMirror(s.ID, func(m *mirrorState) { m.state, m.err, m.version = MirrorError, "mkdir: permission denied", 3 })
	}
	c.markUnplugged(secs)
	if m := c.mirrors["disk"]; m.state != MirrorOffline || m.version != 3 || m.err != errOffline.Error() {
		t.Errorf("unplugged disk = %+v", m)
	}
	if m := c.mirrors["here"]; m.state != MirrorError {
		t.Errorf("folder still there = %+v", m)
	}
}
