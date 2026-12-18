package core

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stamler/medialayer/internal/library"
)

func indexID(t *testing.T, c *Core, p string) string {
	t.Helper()
	var id string
	if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, p).Scan(&id); err != nil {
		t.Fatalf("%s in the index: %v", p, err)
	}
	return id
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// A delete in MediaLayer moves the track to the Trash of every Source
// (rules 6, 7 and 16); the Trash view shows it with its tags; Restore
// puts it back everywhere; Empty Trash removes it for good.
func TestDeleteRestoreAndEmptyTrash(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	const p = "audio/music/A/Album/01.flac"
	if err := c.DeleteTracks([]string{indexID(t, c, p)}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if st := c.Status(); st.Job.Error != "" {
		t.Fatalf("job = %+v", st.Job)
	}
	for _, dir := range []string{lib, sec} {
		if exists(filepath.Join(dir, p)) {
			t.Errorf("%s is still in %s", p, dir)
		}
		if got := trashed(t, dir); len(got) != 1 || got[0] != p {
			t.Errorf("trash of %s holds %v", dir, got)
		}
	}
	// The index keeps the row, missing, so that a Restore keeps its id
	// and its place in playlists; the app does not show it.
	missing := func() bool {
		var m bool
		if err := c.currentDB().SQL().QueryRow(`SELECT missing FROM file WHERE path = ?`, p).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	id := indexID(t, c, p)
	if !missing() {
		t.Error("the index shows the deleted track")
	}
	tr := c.Trash()
	if len(tr) != 1 {
		t.Fatalf("Trash() = %+v, want one track", tr)
	}
	e := tr[0]
	if e.Path != p || e.Title != "One" || e.Artist != "A" || e.Album != "Album" || e.Genre != "Rock" ||
		e.Copies != 2 || e.DaysLeft != 30 || e.Offline {
		t.Errorf("Trash entry = %+v", e)
	}

	if err := c.RestoreFromTrash([]int64{e.ID}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	for _, dir := range []string{lib, sec} {
		if !exists(filepath.Join(dir, p)) {
			t.Errorf("%s is not back in %s", p, dir)
		}
	}
	if tr := c.Trash(); len(tr) != 0 {
		t.Errorf("Trash() after Restore = %+v", tr)
	}
	if missing() || indexID(t, c, p) != id {
		t.Errorf("the restored track is missing (%v) or has a new id", missing())
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Errorf("secondary = %+v", s)
	}

	// Deleted again, and the Trash emptied: gone from every Trash.
	if err := c.DeleteTracks([]string{indexID(t, c, p)}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	tr = c.Trash()
	if len(tr) != 1 {
		t.Fatalf("Trash() = %+v, want one track", tr)
	}
	if err := c.EmptyTrash([]int64{tr[0].ID}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	for _, dir := range []string{lib, sec} {
		if exists(filepath.Join(dir, p)) {
			t.Errorf("%s came back in %s", p, dir)
		}
		for _, got := range trashed(t, dir) {
			if got == p {
				t.Errorf("the trash of %s still holds %s", dir, p)
			}
		}
	}
	if tr := c.Trash(); len(tr) != 0 {
		t.Errorf("Trash() after Empty Trash = %+v", tr)
	}
	// And the next Sync does not bring it back from anywhere.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(lib, p)) || exists(filepath.Join(sec, p)) {
		t.Error("an emptied track came back")
	}
}

// A track the Sync has not read yet can't be deleted: the app says so,
// and nothing is removed.
func TestDeleteUnknownTrackRefused(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteTracks([]string{"01NOTATRACK0000000000000000"}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if st := c.Status(); st.Notice == "" {
		t.Errorf("no notice for a track not in the Library: %+v", st)
	}
	if got := trashed(t, lib); len(got) != 0 {
		t.Errorf("trash holds %v", got)
	}
}

// A track whose File Hash MediaLayer has not read can't be deleted: its
// copies could not be found again.
func TestDeleteUnreadTrackRefused(t *testing.T) {
	c, _, _ := newMirrorCore(t)
	cat := library.NewCatalog("LIB")
	cat.Tracks["T"] = &library.Track{FileID: "T", Path: "audio/music/A/01.flac"}
	_, err := c.trashOp(cat, library.Input{Primary: &library.Source{ID: "p"}}, &pendingOp{Kind: "delete", IDs: []string{"T"}}, "Mac")
	if !errors.Is(err, errNoHash) {
		t.Fatalf("err = %v, want errNoHash", err)
	}
	if len(cat.Deletions) != 0 || cat.Tracks["T"] == nil {
		t.Error("the Catalog changed")
	}
}

// The Catalog is the newer of the Primary's copy and this device's; a
// copy that can't be read stops the Sync.
func TestLoadCatalogTakesTheNewer(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil { // an index to make one from
		t.Fatal(err)
	}
	f, err := openSource(ctx, source{Folder: lib})
	if err != nil {
		t.Fatal(err)
	}
	save := func(p string, saves int64, path string) {
		cat := library.NewCatalog("LIB")
		cat.Saves = saves
		cat.Tracks["T"] = &library.Track{FileID: "T", Path: path}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := library.SaveCatalog(p, cat); err != nil {
			t.Fatal(err)
		}
	}
	onPrimary := filepath.Join(lib, ".medialayer", catalogFile)
	for _, tc := range []struct {
		primary, local int64
		want           string
	}{{5, 3, "primary"}, {3, 5, "local"}, {4, 4, "primary"}} {
		save(onPrimary, tc.primary, "primary")
		save(c.catalogPath(), tc.local, "local")
		cat, err := c.loadCatalog(ctx, f, "LIB")
		if err != nil {
			t.Fatal(err)
		}
		if got := cat.Tracks["T"].Path; got != tc.want {
			t.Errorf("primary %d, local %d: took the %s copy, want the %s", tc.primary, tc.local, got, tc.want)
		}
	}
	// Another Library's copy on the Primary, or one that can't be read:
	// no Sync, rather than a Catalog without its Deletions Log.
	cat := library.NewCatalog("OTHER")
	if err := library.SaveCatalog(onPrimary, cat); err != nil {
		t.Fatal(err)
	}
	if _, err := c.loadCatalog(ctx, f, "LIB"); err == nil {
		t.Error("another Library's Catalog was taken")
	}
	// A damaged copy on the Primary: this device's serves; with none,
	// no Sync.
	write(t, onPrimary, []byte("not a database"))
	if cat, err := c.loadCatalog(ctx, f, "LIB"); err != nil || cat.Tracks["T"].Path != "local" {
		t.Errorf("damaged Primary copy: %v, want this device's", err)
	}
	_ = os.Remove(c.catalogPath())
	if _, err := c.loadCatalog(ctx, f, "LIB"); err == nil {
		t.Error("a damaged Catalog was passed over with no copy on this device")
	}
	// With neither, it is made from the index.
	_ = os.Remove(onPrimary)
	_ = os.Remove(c.catalogPath())
	cat, err = c.loadCatalog(ctx, f, "LIB")
	if err != nil || len(cat.Tracks) == 0 {
		t.Fatalf("from the index: %d tracks, %v", len(cat.Tracks), err)
	}
}

// A Library with no Secondary shows rule 1's stop on the Primary, where
// the user can say yes.
func TestPrimaryOnlyStopIsShown(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(lib, "audio/music/Extras")); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	p := c.Status().Sources[0]
	if !p.Primary || p.State != MirrorPaused || !strings.Contains(p.Error, "far fewer files") {
		t.Fatalf("primary = %+v, want paused: far fewer files", p)
	}
	if err := c.ApproveChanges(p.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if p := c.Status().Sources[0]; p.State == MirrorPaused {
		t.Fatalf("after the yes = %+v", p)
	}
}

// What a copy cut short left is removed: the executor's temporary files
// on every Source.
func TestSyncRemovesLeftovers(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lib, sec} {
		write(t, filepath.Join(dir, ".medialayer/tmp/abc-1"), []byte("half"))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lib, sec} {
		if exists(filepath.Join(dir, ".medialayer/tmp/abc-1")) {
			t.Errorf("the leftover in %s is still there", dir)
		}
	}
}

// Each pause has its own yes: accepting outside changes on the Primary
// does not also let the demoted primary's changed files be replaced.
func TestOneYesForOnePause(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for i := range 8 {
		write(t, filepath.Join(lib, "audio/music/Rip", string(rune('a'+i))+".flac"), encodedFLAC(t, "Old", int64(i), 4096))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.settings.ReviewFirst = "sec1"
	c.mu.Unlock()
	write(t, filepath.Join(sec, "audio/music/Extras/01.txt"), []byte("edited on the old primary"))
	for i := range 5 { // past the limit of 4 for 72 files
		write(t, filepath.Join(lib, "audio/music/Rip", string(rune('a'+i))+".flac"), encodedFLAC(t, "Old", int64(100+i), 4096))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused || !strings.Contains(s.Error, "outside MediaLayer") {
		t.Fatalf("secondary = %+v, want the outside changes first", s)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	c.mu.Lock()
	review := c.settings.ReviewFirst
	c.mu.Unlock()
	if review != "sec1" {
		t.Fatalf("ReviewFirst = %q after accepting outside changes", review)
	}
	s := mirrorOf(t, c, "sec1")
	if s.State != MirrorPaused || !strings.Contains(s.Error, "was the primary") {
		t.Fatalf("secondary = %+v, want the old primary's hold next", s)
	}
	if b, _ := os.ReadFile(filepath.Join(sec, "audio/music/Extras/01.txt")); string(b) != "edited on the old primary" {
		t.Errorf("the old primary's edit went without a yes: %q", b)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after the second yes = %+v", s)
	}
	if b, _ := os.ReadFile(filepath.Join(sec, "audio/music/Extras/01.txt")); string(b) != "extra 1" {
		t.Errorf("audio/music/Extras/01.txt = %q", b)
	}
}

// A demoted primary that syncs with nothing to hold is a Secondary like
// any other from then on, and a new track copied to it is not held.
func TestReviewFirstEndsAfterACleanSync(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.settings.ReviewFirst = "sec1"
	c.mu.Unlock()
	write(t, filepath.Join(lib, "audio/music/New/added.txt"), []byte("new"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("secondary = %+v, want synced", s)
	}
	if !exists(filepath.Join(sec, "audio/music/New/added.txt")) {
		t.Error("the new file wasn't copied")
	}
	c.mu.Lock()
	review := c.settings.ReviewFirst
	c.mu.Unlock()
	if review != "" {
		t.Errorf("ReviewFirst = %q after a clean sync", review)
	}
}

// A secondary that waits on files to settle says so, and the job tells
// reading files from copying them.
func TestSyncingSaysWhatItWaitsFor(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	c.settleWindow = 0 // the rule's: a file seen for the first time waits
	var steps []string
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { // what the app would show, sampled
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if s := c.Status().Job.Step; s != "" && (len(steps) == 0 || steps[len(steps)-1] != s) {
				steps = append(steps, s)
			}
		}
	}()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-done
	if m := mirrorOf(t, c, "sec1"); m.State != MirrorSyncing || m.Activity != ActivitySettling {
		t.Errorf("sec1 = %+v, want syncing, settling", m)
	}
	if !slices.Contains(steps, "listing") {
		t.Errorf("steps = %v, want listing", steps)
	}

	c.settleWindow = -1 // settled now
	steps = nil
	stop, done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if s := c.Status().Job.Step; s != "" && (len(steps) == 0 || steps[len(steps)-1] != s) {
				steps = append(steps, s)
			}
		}
	}()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-done
	if m := mirrorOf(t, c, "sec1"); m.State != MirrorSynced || m.Activity != "" {
		t.Errorf("sec1 = %+v, want synced", m)
	}
	if !slices.Contains(steps, "copying") {
		t.Errorf("steps = %v, want copying", steps)
	}
}

func TestWaitsFor(t *testing.T) {
	pl := &library.Plan{Actions: []library.Action{
		{Rule: 3, Op: library.OpWait, Source: "P", Path: "a", Reason: "not Settled"},
		{Rule: 3, Op: library.OpNeedFacts, Source: "S2", Path: "b", Reason: "hash"},
		{Rule: 9, Op: library.OpWait, Source: "S3", Path: "c", Reason: "the Check"},
	}}
	for id, want := range map[string]string{"S1": ActivitySettling, "S2": ActivityChecking, "S3": ActivitySettling} {
		if got := waitsFor(pl, id, "P"); got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
	if got := waitsFor(&library.Plan{}, "S1", "P"); got != "" {
		t.Errorf("nothing waits: %q", got)
	}
}

// A file MediaLayer moves to a Trash keeps what was read of it there, so
// the next sync does not download it again.
func TestTrashKeepsWhatWasRead(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	const p = "audio/music/A/Album/01.flac"
	var mu sync.Mutex
	var readTrash []string
	c.mu.Lock()
	c.onRead = func(path string) {
		if strings.HasPrefix(path, ".medialayer/trash/") {
			mu.Lock()
			readTrash = append(readTrash, path)
			mu.Unlock()
		}
	}
	c.mu.Unlock()
	if err := c.DeleteTracks([]string{indexID(t, c, p)}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(readTrash) != 0 {
		t.Errorf("read again from the Trash: %v", readTrash)
	}
	mu.Unlock()
	facts := openFacts(filepath.Join(c.dataDir, factsFile))
	trashed := map[string]bool{}
	for k := range facts.m {
		parts := strings.Split(k, "\x00") // folder (itself remote, folder), path, size, time
		path := parts[len(parts)-3]
		if strings.HasPrefix(path, ".medialayer/trash/") && strings.HasSuffix(path, "/"+p) {
			trashed[strings.Join(parts[:len(parts)-3], "\x00")] = true
		}
	}
	if len(trashed) != 2 {
		t.Errorf("trash facts in %d folders, want the primary's and the secondary's: %v", len(trashed), trashed)
	}
}

// A yes given while a sync runs is kept, and the next sync, started when
// that one ends, goes ahead with it.
func TestApproveDuringASync(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for i := range 8 {
		write(t, filepath.Join(lib, "audio/music/Rip", string(rune('a'+i))+".flac"), encodedFLAC(t, "Old", int64(i), 4096))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 5 { // past the limit of 4 for 72 files
		write(t, filepath.Join(lib, "audio/music/Rip", string(rune('a'+i))+".flac"), encodedFLAC(t, "Old", int64(100+i), 4096))
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorPaused {
		t.Fatalf("secondary = %+v, want paused", s)
	}
	// A job runs (a sync, say) until release is closed.
	release := make(chan struct{})
	c.mu.Lock()
	err := c.startJobLocked(func(context.Context) error { <-release; return nil })
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ApproveChanges("sec1"); err != nil {
		t.Fatalf("a yes during a sync: %v", err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSyncing {
		t.Errorf("secondary = %+v after the yes, want syncing", s)
	}
	close(release)
	waitJob(c)
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("after the job = %+v, want synced by the next sync", s)
	}
	got, _ := os.ReadFile(filepath.Join(sec, "audio/music/Rip/a.flac"))
	if want, _ := os.ReadFile(filepath.Join(lib, "audio/music/Rip/a.flac")); !bytes.Equal(got, want) {
		t.Error("the approved change wasn't copied")
	}
}
