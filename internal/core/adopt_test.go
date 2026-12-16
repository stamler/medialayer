package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder that already holds music, added as a source: its first sync
// changes nothing there and imports nothing from it until the user says
// yes. Then the files the library has are renamed into place on the
// folder's own disk (the same inode: nothing copied), the one the
// library lacks is imported under audio/music/, only the rest of the
// library is copied in, and nothing of the folder's goes to its trash.
func TestAdoptFolderWithMusic(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries[0].Adopt = adoptReview
	c.mu.Unlock()
	same := map[string]string{ // on the folder -> its Library Path
		"A/Album/01.flac": "audio/music/A/Album/01.flac",
		"B/Other/01.flac": "audio/music/B/Other/01.flac",
		"Old/dupe.flac":   "audio/music/A/Album/02.flac",
	}
	before := map[string]os.FileInfo{}
	for p, lp := range same {
		b, err := os.ReadFile(filepath.Join(lib, lp))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(sec, p), b)
		before[p], _ = os.Stat(filepath.Join(sec, p))
	}
	write(t, filepath.Join(sec, "New/Album/01.flac"), encodedFLAC(t, "New", 7, 4096))
	write(t, filepath.Join(sec, "readme.doc"), []byte("not music"))

	// New files settle first (rule 3): until then the folder waits,
	// unchanged, and isn't shown as synced.
	c.mu.Lock()
	c.settleWindow = 50 * time.Millisecond
	c.mu.Unlock()
	for i := 0; ; i++ {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
		s := mirrorOf(t, c, "sec1")
		if s.State == MirrorPaused || i == 5 {
			if i == 0 {
				t.Fatal("asked before the new files settled")
			}
			break
		}
		if s.State != MirrorSyncing {
			t.Fatalf("sync %d = %+v, want waiting", i, s)
		}
		if _, err := os.Stat(filepath.Join(sec, "audio/music/Extras/01.txt")); !os.IsNotExist(err) {
			t.Fatalf("sync %d copied before the card (%v)", i, err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	s := mirrorOf(t, c, "sec1")
	if s.State != MirrorPaused || s.Moves != 4 || s.Imports != 1 || s.Copies != 61 || s.Deletes != 0 ||
		!strings.Contains(s.Error, "already held files") {
		t.Fatalf("first sync = %+v, want a pause for 4 renames, 1 import and 61 copies", s)
	}
	if s.NotImported != 1 {
		t.Errorf("not imported = %d, want 1 (readme.doc)", s.NotImported)
	}
	changes, _, err := c.PendingChanges("sec1")
	if err != nil {
		t.Fatal(err)
	}
	lists := map[string][]string{}
	for _, ch := range changes {
		lists[ch.List] = append(lists[ch.List], ch.Path+">"+ch.To)
	}
	if len(lists[ListRename]) != 4 || len(lists[ListCopy]) != 61 || len(lists[ListTrash]) != 0 ||
		len(lists[ListImport]) != 1 || lists[ListImport][0] != "New/Album/01.flac>audio/music/New/Album/01.flac" ||
		len(lists[ListNotImported]) != 1 || lists[ListNotImported][0] != "readme.doc>" {
		t.Errorf("lists = renames %v, imports %v, not imported %v, %d copies, %d trashed", lists[ListRename],
			lists[ListImport], lists[ListNotImported], len(lists[ListCopy]), len(lists[ListTrash]))
	}
	for p := range same {
		if _, err := os.Stat(filepath.Join(sec, p)); err != nil {
			t.Errorf("%s changed before the yes: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/New/Album/01.flac")); !os.IsNotExist(err) {
		t.Errorf("imported before the yes (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(sec, "audio/music/Extras/01.txt")); !os.IsNotExist(err) {
		t.Errorf("copied before the yes (%v)", err)
	}

	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	for range 3 { // the import's Check, then its copy is in place
		if mirrorOf(t, c, "sec1").State == MirrorSynced {
			break
		}
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after the yes = %+v", s)
	}
	for p, lp := range same {
		got, err := os.Stat(filepath.Join(sec, lp))
		if err != nil {
			t.Errorf("%s: %v", lp, err)
			continue
		}
		if !os.SameFile(before[p], got) {
			t.Errorf("%s was copied to %s, not renamed", p, lp)
		}
		if _, err := os.Stat(filepath.Join(sec, p)); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/New/Album/01.flac")); err != nil {
		t.Errorf("the new album wasn't imported under audio/music: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sec, "audio/music/New/Album/01.flac")); err != nil {
		t.Errorf("the new album wasn't moved into place on the folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sec, "readme.doc")); err != nil {
		t.Errorf("a file that isn't music went: %v", err)
	}
	if tr := trashed(t, sec); len(tr) != 0 {
		t.Errorf("trashed %v", tr)
	}
	c.mu.Lock()
	adopt := c.settings.Secondaries[0].Adopt
	c.mu.Unlock()
	if adopt != "" {
		t.Errorf("Adopt = %q once synced", adopt)
	}
}

// An empty folder added as a source is filled without asking.
func TestAdoptEmptyFolderAsksNothing(t *testing.T) {
	c, _, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries[0].Adopt = adoptReview
	c.mu.Unlock()
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies != 64 {
		t.Fatalf("secondary = %+v, want synced with 64 copies", s)
	}
	c.mu.Lock()
	adopt := c.settings.Secondaries[0].Adopt
	c.mu.Unlock()
	if adopt != "" {
		t.Errorf("Adopt = %q once synced", adopt)
	}
}

// The card's changes applied in part: renames only. The sync renames
// the files into place, imports and copies nothing, and the card comes
// back with what was left out; applying that finishes the folder.
func TestAdoptFolderInPart(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries[0].Adopt = adoptReview
	c.settleWindow = 50 * time.Millisecond
	c.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(lib, "audio/music/A/Album/01.flac"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(sec, "A/Album/01.flac"), b)
	before, _ := os.Stat(filepath.Join(sec, "A/Album/01.flac"))
	write(t, filepath.Join(sec, "New/Album/01.flac"), encodedFLAC(t, "New", 7, 4096))
	untilPaused := func(what string) SourceStatus {
		t.Helper()
		for range 6 {
			if err := c.sync(ctx); err != nil {
				t.Fatal(err)
			}
			if s := mirrorOf(t, c, "sec1"); s.State == MirrorPaused {
				return s
			}
			time.Sleep(60 * time.Millisecond)
		}
		t.Fatalf("%s: no card", what)
		return SourceStatus{}
	}
	s := untilPaused("first")
	// Two renames: the copy into place, and the import's own file.
	if s.Moves != 2 || s.Imports != 1 || s.Copies == 0 || !s.Choose {
		t.Fatalf("first card = %+v", s)
	}
	if err := c.ApproveChangesExcept("sec1", []string{ListRestore}); err == nil {
		t.Error("restores were left out")
	}
	if err := c.ApproveChangesExcept("sec1", adoptKinds); err == nil {
		t.Error("everything was left out")
	}
	if err := c.ApproveChangesExcept("sec1", []string{ListImport, ListCopy}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	got, err := os.Stat(filepath.Join(sec, "audio/music/A/Album/01.flac"))
	if err != nil || !os.SameFile(before, got) {
		t.Errorf("not renamed into place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/New/Album/01.flac")); !os.IsNotExist(err) {
		t.Errorf("imported though left out (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(sec, "audio/music/Extras/01.txt")); !os.IsNotExist(err) {
		t.Errorf("copied though left out (%v)", err)
	}
	c.mu.Lock()
	adopt, skip := c.settings.Secondaries[0].Adopt, c.settings.Secondaries[0].AdoptSkip
	c.mu.Unlock()
	if adopt != adoptReview || skip != nil {
		t.Fatalf("after the part = %q %v, want review again", adopt, skip)
	}
	s = untilPaused("second")
	if s.Moves != 1 || s.Imports != 1 || s.Copies == 0 || !s.Choose {
		t.Fatalf("second card = %+v, want the import (and its rename) and copies only", s)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	for range 3 {
		if mirrorOf(t, c, "sec1").State == MirrorSynced {
			break
		}
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after the rest = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(lib, "audio/music/New/Album/01.flac")); err != nil {
		t.Errorf("not imported at last: %v", err)
	}
}
