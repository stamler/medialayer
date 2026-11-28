package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// Regression tests for the findings of the independent review.

// Rule 9 never restores over a file on the Primary: a person's new file
// at a Missing Track's path stays (rule 12 adds it), and the restored
// file takes a free path. The same when the file there is not Settled.
func TestRule9NeverRestoresOverAFileOnThePrimary(t *testing.T) {
	for _, settled := range []bool{true, false} {
		m := track("M", "A/01.flac", "m1", "m")
		m.State = Missing
		c := catalog(m)
		nf := file("A/01.flac", "new1", "new")
		if !settled {
			nf = unsettled(nf)
		}
		ssd := secondaryOf("ssd", PosixRules, 1, file("Old/01.flac", "m1", "m"))
		pl := MakePlan(input(c, primaryOf(nf), ssd))
		for _, a := range pl.Actions {
			if a.Source == "proton" && (a.Op == OpTrash || a.Op == OpRestore) && a.To == "A/01.flac" ||
				a.Source == "proton" && a.Op == OpTrash {
				t.Errorf("settled=%v: %s over the person's file\n  %s", settled, a, dump(pl))
			}
		}
		if !hasAct(pl, 9, OpRestore, "proton", "A/01 (2).flac") {
			t.Errorf("settled=%v: not restored next to it:\n  %s", settled, dump(pl))
		}
		if got := pl.Catalog.Tracks["M"].Path; got != "A/01 (2).flac" {
			t.Errorf("settled=%v: the track is at %s", settled, got)
		}
		n := 0
		for _, tr := range pl.Catalog.Tracks {
			if tr.Path == "A/01.flac" {
				n++
			}
		}
		if settled && n != 1 || !settled && n != 0 {
			t.Errorf("settled=%v: %d tracks at A/01.flac", settled, n)
		}
	}
}

// A replacement of an older version (rule 15) never goes over another
// file that the pass keeps at the Library Path: one not Settled, one to
// be read again, a different recording that is not imported.
func TestRule15ReplacementStopsAtAKeptFile(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v2", "a", "v1"))
	pr := primaryOf(filesOf(c)...)
	for name, occupant := range map[string]File{
		"unsettled":    unsettled(file("A/01.flac", "zz", "zz")),
		"stale":        stale(file("A/01.flac", "zz", "a")),
		"not imported": file("A/01.flac", "zz", "zz"),
	} {
		ssd := secondaryOf("ssd", PosixRules, 1, file("X/old.flac", "v1", "a"), occupant)
		ssd.ImportsOff = true
		pl := MakePlan(input(c, pr, ssd))
		expectActs(t, pl, nil, fileOps...)
		if pl.States["ssd"] == StateSynced {
			t.Errorf("%s: synced", name)
		}
	}
}

// Rule 2: a folder with another Library's .medialayer, or with none after
// the first Sync, is not the Secondary: nothing is read from it or
// written to it. The first Sync marks the Secondary.
func TestRule2SecondaryIdentity(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v1", "a"))
	pr := primaryOf(filesOf(c)...)
	other := secondaryOf("s1", PosixRules, 1, file("A/01.flac", "zz", "zz"), file("Z/9.flac", "q", "q"))
	other.LibraryID = "OTHER"
	empty := secondaryOf("s2", PosixRules, 2)
	empty.HasRepo, empty.LibraryID = false, ""
	pl := MakePlan(input(c, pr, other, empty))
	expectActs(t, pl, nil, append(fileOps, OpWriteRepo)...)
	if pl.States["s1"] != StateOffline || pl.States["s2"] != StateOffline {
		t.Errorf("states %v", pl.States)
	}
	empty.FirstSync = true
	pl = MakePlan(input(c, pr, empty))
	expectActs(t, pl, []string{"2 write-repo s2:.medialayer/repo.json", "12 copy s2:A/01.flac<-proton:A/01.flac"},
		append(fileOps, OpWriteRepo)...)
	if pl.Actions[0].Op != OpWriteRepo && pl.Actions[len(pl.Of(OpWriteRepo))-1].Op != OpWriteRepo {
		t.Errorf("not marked first: %s", dump(pl))
	}
}

// A copy from another Secondary uses where that Secondary's own actions
// put the file: after a rule 17 import, s1 moves its file to the suffixed
// path, and s2 copies it from there.
func TestCopySourceFollowsAnotherSecondarysMoves(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v1", "a"))
	pr := primaryOf(filesOf(c)...)
	s1 := secondaryOf("s1", PosixRules, 1, file("A/01.flac", "other", "other"))
	s2 := secondaryOf("s2", PosixRules, 2, file("A/01.flac", "v1", "a"))
	pl := MakePlan(input(c, pr, s1, s2))
	expectActs(t, pl, []string{
		"17 import proton:A/01 (2).flac<-s1:A/01.flac",
		"17 move s1:A/01.flac->A/01 (2).flac",
		"12 copy s1:A/01.flac<-proton:A/01.flac",
		"18 copy s2:A/01 (2).flac<-s1:A/01 (2).flac",
	}, fileOps...)
	// A file another Secondary moves to its Trash is not a source.
	c = catalog(track("T", "A/01.flac", "v1", "a"))
	c2 := catalog(track("T", "A/01.flac", "v1", "a"))
	_, _ = Delete(c2, "proton", []string{"T"}, t0, "Mac 1")
	c.Deletions = c2.Deletions // T's old path was deleted; T is at B/01.flac now
	c.Tracks["T"].Path = "B/01.flac"
	pr = primaryOf() // gone from the Primary: rule 9 restores from s1's copy
	s1 = secondaryOf("s1", PosixRules, 1, file("A/01.flac", "v1", "a"))
	pl = MakePlan(input(c, pr, s1))
	for _, a := range pl.Actions {
		if a.From.Source == "s1" && a.From.Path == "A/01.flac" && a.Source != "proton" {
			t.Errorf("copies from a file s1 moves to its Trash: %s\n  %s", a, dump(pl))
		}
	}
}

// A file MediaLayer wrote to the Primary that failed the Check is never
// taken as a new version (rule 11): it is written again from the copy.
// One whose Check did not run, and that is the expected file, is
// Verified.
func TestFailedCheckIsWrittenAgain(t *testing.T) {
	tr := track("T", "A/01.flac", "v1", "a")
	tr.Verified = false
	c := catalog(tr)
	ssd := secondaryOf("ssd", PosixRules, 1, file("A/01.flac", "v1", "a"))
	pl := MakePlan(input(c, primaryOf(file("A/01.flac", "bad", "a")), ssd))
	expectActs(t, pl, []string{"9 trash proton:A/01.flac", "9 restore proton:A/01.flac<-ssd:A/01.flac"}, fileOps...)
	if got := pl.Catalog.Tracks["T"]; got.Hashes.SHA256 != "sha-v1" || got.Verified {
		t.Errorf("track %+v", got)
	}
	pl = MakePlan(input(c, primaryOf(file("A/01.flac", "v1", "a")), ssd))
	if !pl.Catalog.Tracks["T"].Verified {
		t.Error("not Verified")
	}
	// No copy anywhere: the track is damaged, and no Secondary gets the file.
	pl = MakePlan(input(c, primaryOf(file("A/01.flac", "bad", "a")), secondaryOf("srv", PosixRules, 2)))
	expectActs(t, pl, nil, fileOps...)
	if pl.Catalog.Tracks["T"].State != Damaged {
		t.Errorf("state %q", pl.Catalog.Tracks["T"].State)
	}
}

// No purge while a Library file is gone from the Primary for less than 2
// minutes: its Trash copy may be the only one.
func TestNoPurgeWhileAGoneFileWaits(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v1", "a"))
	pr := primaryOf()
	pr.Absent = map[string]bool{"A/01.flac": true}
	pr.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0.Add(-31*24*time.Hour))}
	pl := MakePlan(input(c, pr))
	expectActs(t, pl, nil, fileOps...)
}

// One Trash copy for two tracks: one move, and the second track is
// copied (Restore from Trash, and the Secondaries' fill).
func TestOneTrashCopyForTwoTracks(t *testing.T) {
	a, b := track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v1", "a")
	a.FromTrash, b.FromTrash = true, true
	c := catalog(a, b)
	s1 := secondaryOf("s1", PosixRules, 1)
	s1.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0.Add(-24*time.Hour))}
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), s1))
	if n := len(pl.Of(OpMove)); n != 1 || len(pl.Of(OpCopy)) != 1 {
		t.Errorf("moves %d:\n  %s", n, dump(pl))
	}

	c = catalog(track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v1", "a"))
	_, _ = Delete(c, "proton", []string{"A", "B"}, t0, "Mac 1")
	pr := primaryOf()
	pr.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0)}
	acts, err := RestoreFromTrash(c, pr, nil, []int64{c.Deletions[0].ID, c.Deletions[1].ID}, t0)
	if err != nil {
		t.Fatal(err)
	}
	moves, fromTrash := 0, 0
	for _, x := range acts {
		if x.Op == OpMove {
			moves++
		}
		if x.Op == OpRestore && x.From.Path == pr.Trash[0].Path {
			fromTrash++
		}
	}
	if moves != 1 || fromTrash != 0 || len(c.Tracks) != 2 {
		t.Errorf("actions %v tracks %d", acts, len(c.Tracks))
	}
	// An entry that can't be restored changes nothing.
	c = catalog(track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v2", "b"))
	_, _ = Delete(c, "proton", []string{"A", "B"}, t0, "Mac 1")
	if _, err := RestoreFromTrash(c, pr, nil, []int64{c.Deletions[0].ID, c.Deletions[1].ID}, t0); err == nil ||
		len(c.Tracks) != 0 || len(c.Deletions) != 2 {
		t.Errorf("err %v, tracks %d, deletions %d", err, len(c.Tracks), len(c.Deletions))
	}
}

// The executor checks a copy's hash before it puts the copy at a path,
// and leaves nothing behind when it is not the expected file.
func TestCopyWithTheWrongBytesIsRefused(t *testing.T) {
	ctx := context.Background()
	a, b := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(a, "x.flac"), []byte(song("x", "X")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "x.flac"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	fa, _ := fs.NewFs(ctx, a)
	fb, _ := fs.NewFs(ctx, b)
	want := Hashes{MD5: "00000000000000000000000000000000"}
	pl := &Plan{Catalog: NewCatalog("LIB"), Actions: []Action{{Rule: 12, Op: OpCopy, Source: "b", Path: "x.flac",
		To: "x.flac", From: Loc{"a", "x.flac"}, Hashes: want}}}
	res, err := Apply(ctx, Env{Fs: map[string]fs.Fs{"a": fa, "b": fb}, Prober: fakeProber{}, Now: func() time.Time { return t0 }},
		pl, "a")
	if err != nil || res.Failed["b"] == nil {
		t.Fatalf("err %v failed %v", err, res.Failed)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "x.flac")); string(got) != "keep me" {
		t.Errorf("the file at the path is %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(b, ".medialayer", "tmp", "*"))
	if len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// one is one Sync, with no Source failing.
func (w *world) one() *Plan {
	w.t.Helper()
	pl, res, err := w.s.Sync(context.Background())
	if err != nil {
		w.t.Fatalf("sync: %v", err)
	}
	if res != nil {
		for id, e := range res.Failed {
			w.t.Errorf("%s failed: %v", id, e)
		}
		if len(res.CheckFailed) > 0 {
			w.t.Errorf("check failed: %v", res.CheckFailed)
		}
	}
	if !pl.Stopped {
		w.s.Catalog = pl.Catalog
	}
	for i, sc := range w.s.Secondaries {
		if _, err := os.Stat(filepath.Join(w.dirs[sc.ID], ".medialayer", "repo.json")); err == nil {
			w.s.Secondaries[i].FirstSync = false
		}
	}
	w.now = w.now.Add(3 * time.Minute)
	return pl
}

// A different recording at a Library Path on one Secondary, Sync by
// Sync: the first Sync that sees it Settled imports it, and every
// Source is right at once, with nothing failing.
func TestEndToEndDifferentRecordingEachSync(t *testing.T) {
	w := newWorld(t, "s1", "s2")
	one := song("one", "One")
	w.write("proton", "A/01.flac", one)
	w.sync()
	other := song("other", "Other")
	w.write("s1", "A/01.flac", other)
	w.one() // seen once: not Settled
	if w.files("s1")["A/01.flac"] != other || len(w.files("proton")) != 1 {
		t.Fatalf("changed before the file was Settled: %v %v", w.files("proton"), w.files("s1"))
	}
	w.one()
	want := map[string]string{"A/01.flac": one, "A/01 (2).flac": other}
	expectFiles(t, w.files("proton"), want)
	expectFiles(t, w.files("s1"), want)
	expectFiles(t, w.files("s2"), want)
}

// Rule 2 on real folders: once marked, a Secondary whose folder lost its
// .medialayer (an empty mount point at the same path) gets nothing.
func TestEndToEndUnmarkedFolderIsNotTheSecondary(t *testing.T) {
	w := newWorld(t, "ssd")
	w.write("proton", "A/01.flac", song("one", "One"))
	w.sync()
	if _, err := os.Stat(filepath.Join(w.dirs["ssd"], ".medialayer", "repo.json")); err != nil {
		t.Fatal("the first Sync did not mark the Secondary")
	}
	if err := os.RemoveAll(w.dirs["ssd"]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(w.dirs["ssd"], 0o755); err != nil {
		t.Fatal(err)
	}
	w.write("proton", "B/01.flac", song("two", "Two"))
	w.one()
	pl := w.one()
	if len(w.files("ssd")) != 0 || pl.States["ssd"] != StateOffline {
		t.Errorf("state %s files %v", pl.States["ssd"], w.files("ssd"))
	}
}
