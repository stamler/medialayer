package library

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
		if !settled {
			// It may be the track's own file being put back: rule 3 waits,
			// and the copy on the Secondary is not imported.
			if !hasAct(pl, 3, OpWait, "proton", "A/01.flac") || len(pl.Of(OpImport)) > 0 || len(pl.Catalog.Tracks) != 1 {
				t.Errorf("unsettled: %s", dump(pl))
			}
			continue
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
	// A file another Secondary moves to its Trash is not a source: s1
	// trashes its extra copy (rule 15), and s2 copies from the one s1
	// keeps. The Primary's file is not Settled, so a Secondary is the
	// source.
	c = catalog(track("T", "B/01.flac", "v1", "a"))
	pr = primaryOf(unsettled(file("B/01.flac", "v1", "a")))
	s1 = secondaryOf("s1", PosixRules, 1, file("0/dup.flac", "v1", "a"), file("B/01.flac", "v1", "a"))
	s2 = secondaryOf("s2", PosixRules, 2)
	pl = MakePlan(input(c, pr, s1, s2))
	expectActs(t, pl, []string{"15 trash s1:0/dup.flac", "12 copy s2:B/01.flac<-s1:B/01.flac"}, fileOps...)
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

// A file retagged on a Secondary at a Library Path, and a copy of the
// Library file elsewhere on it: the copy moves to the path, the retag
// goes to the Trash first, and both stay in the Trash folder.
func TestRetagAndCopyElsewhereKeepsBothInTheTrash(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v1", "a"))
	ssd := secondaryOf("ssd", PosixRules, 1, file("A/01.flac", "retag", "a"), file("X/dup.flac", "v1", "a"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"17 trash ssd:A/01.flac", "15 move ssd:X/dup.flac->A/01.flac"}, fileOps...)

	w := newWorld(t, "ssd")
	one := song("one", "One")
	w.write("proton", "A/01.flac", one)
	w.sync()
	w.write("ssd", "A/01.flac", song("one", "One (retag)"))
	w.write("ssd", "X/dup.flac", one)
	w.one()
	w.one()
	expectFiles(t, w.files("ssd"), map[string]string{"A/01.flac": one})
	if w.trash("ssd")["A/01.flac"] != song("one", "One (retag)") {
		t.Errorf("trash %v", w.trash("ssd"))
	}
}

// Rule 2: nothing is read from a folder that is not this Secondary: no
// restore from it, no purge of its Trash, no copy of its Trash in the
// Trash view.
func TestNothingIsReadFromAFolderThatIsNotTheSecondary(t *testing.T) {
	c := catalog(track("T", "A/01.flac", "v1", "a"))
	other := secondaryOf("s1", PosixRules, 1, file("X/01.flac", "v1", "a"))
	other.LibraryID = "OTHER"
	other.Trash = []TrashFile{trashFile("Z/9.flac", "z", "z", t0.Add(-40*24*time.Hour))}
	pl := MakePlan(input(c, primaryOf(), other))
	expectActs(t, pl, nil, fileOps...)
	if pl.Catalog.Tracks["T"].State != Missing {
		t.Errorf("track %+v", pl.Catalog.Tracks["T"])
	}
	_, _ = Delete(c, "proton", []string{"T"}, t0, "Mac 1")
	other.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0)}
	if v := TrashView(true, c, []*Source{primaryOf(), other}, t0); len(v) != 0 {
		t.Errorf("view %+v", v)
	}
}

// A restore from the Primary's own Trash whose file is not the expected
// one leaves it in the Trash.
func TestWrongFileStaysInTheTrash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	tp := TrashPath(t0, "x", "A/01.flac")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, tp)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tp), []byte("other bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := fs.NewFs(ctx, dir)
	pl := &Plan{Catalog: NewCatalog("LIB"), Actions: []Action{{Op: OpRestore, Source: "p", Path: "A/01.flac",
		To: "A/01.flac", From: Loc{"p", tp}, Hashes: Hashes{MD5: "00000000000000000000000000000000"}}}}
	_, err := Apply(ctx, Env{Fs: map[string]fs.Fs{"p": f}, Prober: fakeProber{}, Now: func() time.Time { return t0 }}, pl, "p")
	if err == nil {
		t.Fatal("no error")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, tp)); string(b) != "other bytes" {
		t.Errorf("the Trash file is gone")
	}
}

// No purge, and no Empty Trash, while a track is paused or must be read
// first: its Trash copy may be the one the user restores.
func TestNoPurgeWhilePausedOrUnread(t *testing.T) {
	var tracks []*Track
	var pf []File
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("A/%02d.flac", i)
		tracks = append(tracks, track(fmt.Sprint("T", i), p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		if i < 10 {
			pf = append(pf, file(p, fmt.Sprint("w", i), fmt.Sprint("new", i)))
		} else {
			pf = append(pf, file(p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		}
	}
	tracks = append(tracks, track("D", "Gone/x.flac", "d", "d"))
	c := catalog(tracks...)
	_, _ = Delete(c, "proton", []string{"D"}, t0.Add(-40*24*time.Hour), "Mac 1")
	pr := primaryOf(pf...)
	pr.Trash = []TrashFile{trashFile("A/00.flac", "v0", "a0", t0.Add(-31*24*time.Hour)),
		trashFile("Gone/x.flac", "d", "d", t0.Add(-1*time.Hour))}
	in := input(c, pr)
	pl := MakePlan(in)
	if len(pl.Of(OpPause)) == 0 {
		t.Fatalf("no pause: %s", dump(pl))
	}
	expectActs(t, pl, nil, OpPurge)
	if _, _, err := EmptyTrash(in, []int64{c.Deletions[0].ID}, true); err == nil {
		t.Error("Empty Trash while tracks are paused")
	}
	// A track whose file must be read first.
	c = catalog(track("T", "A/01.flac", "v1", "a"))
	pr = primaryOf(File{Path: "A/01.flac", Size: 1, Settled: true})
	pr.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0.Add(-31*24*time.Hour))}
	pl = MakePlan(input(c, pr))
	if len(pl.Of(OpNeedFacts)) == 0 {
		t.Fatalf("no need-facts: %s", dump(pl))
	}
	expectActs(t, pl, nil, OpPurge)
}

// Two tracks with the same bytes gone from the Primary, one copy on a
// Secondary: the Secondary moves that copy for one track, and copies
// the other from the Primary, never from the path it moved away from.
func TestOwnCopySourceAfterOwnMove(t *testing.T) {
	c := catalog(track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v1", "a"))
	s1 := secondaryOf("s1", PosixRules, 1, file("X/old.flac", "v1", "a"))
	pl := MakePlan(input(c, primaryOf(), s1))
	for _, a := range pl.Actions {
		if a.Source == "s1" && a.Op == OpCopy && a.From.Source == "s1" {
			t.Errorf("copies from its own moved file: %s\n  %s", a, dump(pl))
		}
	}
}

// Third review. A copy of a Missing lossless track whose decode is not
// known yet is read, then restored; one at another track's Library Path
// is never imported as a new track.
func TestMissingTrackCopiesAreReadAndKept(t *testing.T) {
	m := track("M", "A/01.flac", "v2", "m", "v1")
	m.State = Missing
	c := catalog(m)
	cp := file("X/old.flac", "v1", "m")
	cp.Decodes = Unknown
	pl := MakePlan(input(c, primaryOf(), secondaryOf("s1", PosixRules, 1, cp)))
	if !hasAct(pl, 3, OpNeedFacts, "s1", "X/old.flac") {
		t.Errorf("not read: %s", dump(pl))
	}
	cp.Decodes = Yes
	pl = MakePlan(input(c, primaryOf(), secondaryOf("s1", PosixRules, 1, cp)))
	if !hasAct(pl, 9, OpRestore, "proton", "A/01.flac") {
		t.Errorf("not restored: %s", dump(pl))
	}

	m = track("M", "A/01.flac", "m1", "m")
	m.State = Missing
	c = catalog(m, track("B", "B/02.flac", "b1", "b"))
	pr := primaryOf(unsettled(file("A/01.flac", "m1", "m")), file("B/02.flac", "b1", "b"))
	pl = MakePlan(input(c, pr, secondaryOf("s1", PosixRules, 1, file("B/02.flac", "m1", "m"))))
	expectActs(t, pl, nil, fileOps...)
	if len(pl.Catalog.Tracks) != 2 {
		t.Errorf("tracks %d: %s", len(pl.Catalog.Tracks), dump(pl))
	}
}

// A retag at a Library Path and an older version elsewhere whose
// replacement waits: the retag stays, nothing leaves the path empty.
func TestRetagStaysWhileTheOlderCopyWaits(t *testing.T) {
	tr := track("T", "A/01.flac", "v2", "a", "v1")
	tr.Verified = false
	c := catalog(tr)
	ssd := secondaryOf("ssd", PosixRules, 1, file("A/01.flac", "retag", "a"), file("X/dup.flac", "v1", "a"))
	pl := MakePlan(input(c, primaryOf(stale(filesOf(c)[0])), ssd))
	expectActs(t, pl, nil, fileOps...)
}

// Two gone tracks with the same bytes and one copy in the Primary's
// Trash: one restore moves it, the other copies it from there.
func TestTwoRestoresFromOnePrimaryTrashCopy(t *testing.T) {
	c := catalog(track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v1", "a"))
	pr := primaryOf()
	pr.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0.Add(-time.Hour))}
	pl := MakePlan(input(c, pr))
	expectActs(t, pl, []string{"9 restore proton:A/01.flac<-proton:" + pr.Trash[0].Path,
		"9 restore proton:B/01.flac<-proton:A/01.flac"}, fileOps...)
}

// One copy in the Primary's Trash for a gone track and a damaged one:
// the first restore moves it, the second copies it from there.
func TestRestoreAndRepairShareOnePrimaryTrashCopy(t *testing.T) {
	c := catalog(track("A", "A/01.flac", "v1", "a"), track("B", "B/01.flac", "v1", "a"))
	pr := primaryOf(damaged("B/01.flac", "junk"))
	pr.Trash = []TrashFile{trashFile("A/01.flac", "v1", "a", t0.Add(-time.Hour))}
	pl := MakePlan(input(c, pr))
	n := 0
	for _, a := range pl.Actions {
		if a.Op == OpRestore && a.From.Path == pr.Trash[0].Path {
			n++
		}
	}
	if n != 1 || len(pl.Of(OpRestore)) != 2 {
		t.Errorf("restores from the one Trash file: %d\n  %s", n, dump(pl))
	}
}

// An older copy of a Missing Track that does not decode, at another
// track's Library Path: rule 9 can't use it, so rule 17 replaces it (it
// goes to the Trash, where the Missing Track keeps it from a purge).
func TestUnusableMissingCopyIsReplaced(t *testing.T) {
	m := track("M", "A/01.flac", "m2", "m", "m1")
	m.State = Missing
	c := catalog(m, track("B", "B/02.flac", "b1", "b"))
	bad := file("B/02.flac", "m1", "")
	bad.Decodes = No
	pl := MakePlan(input(c, primaryOf(file("B/02.flac", "b1", "b")), secondaryOf("s1", PosixRules, 1, bad)))
	expectActs(t, pl, []string{"17 copy s1:B/02.flac<-proton:B/02.flac"}, fileOps...)
}

// A Catalog made from an index has no File Hashes: the file on the
// Primary is the track's first known version, and is copied to a
// Secondary that lacks it; a Secondary's copy is matched once read.
func TestTrackWithoutHashesTakesThePrimarysFile(t *testing.T) {
	tr := track("T", "A/01.flac", "x", "a")
	tr.Hashes = Hashes{}
	c := catalog(tr)
	pl := MakePlan(input(c, primaryOf(file("A/01.flac", "v1", "a")), secondaryOf("s1", PosixRules, 1)))
	if got := pl.Catalog.Tracks["T"]; got.Hashes.SHA256 != "sha-v1" || len(got.History) != 0 {
		t.Errorf("track %+v", got)
	}
	expectActs(t, pl, []string{"12 copy s1:A/01.flac<-proton:A/01.flac"}, fileOps...)
}

// A group of moves tells Env.Done of each move as it is done, not all
// of them once the last is: a group of thousands shows its progress.
func TestMovesReportEachAsItIsDone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, n := range []string{"a.flac", "b.flac", "c.flac"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(song(n, n)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := fs.NewFs(ctx, dir)
	pl := &Plan{Catalog: NewCatalog("LIB")}
	for _, n := range []string{"a.flac", "b.flac", "c.flac"} {
		pl.Actions = append(pl.Actions, Action{Rule: 15, Op: OpMove, Source: "s", Path: n, To: "new/" + n})
	}
	var left []int // files not yet moved as each move is reported
	env := Env{Fs: map[string]fs.Fs{"s": f}, Prober: fakeProber{}, Now: func() time.Time { return t0 },
		Done: func(a Action) {
			n := 0
			for _, x := range []string{"a.flac", "b.flac", "c.flac"} {
				if _, err := os.Stat(filepath.Join(dir, x)); err == nil {
					n++
				}
			}
			left = append(left, n)
		}}
	if _, err := Apply(ctx, env, pl, "p"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []int{2, 1, 0}) {
		t.Errorf("files left as each move was reported = %v, want [2 1 0]", left)
	}
}
