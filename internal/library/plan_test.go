package library

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// ---- Rules 1 to 6: each Sync and each file ----

func TestRule1PrimaryLooksWrongStops(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"), file("Extra/x.flac", "x1", "x"))
	cases := map[string]func(p *Source){
		"cannot list":     func(p *Source) { p.ListErr = errors.New("503") },
		"listing stopped": func(p *Source) { p.Complete = false },
		"no .medialayer":  func(p *Source) { p.HasRepo = false },
		"other library":   func(p *Source) { p.LibraryID = "OTHER" },
		"offline primary": func(p *Source) { p.Online = false },
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			pr := primaryOf(filesOf(c)...)
			spoil(pr)
			pl := MakePlan(input(c, pr, ssd))
			if !pl.Stopped || len(pl.Actions) != 1 || pl.Actions[0].Rule != 1 || pl.Actions[0].Op != OpStop {
				t.Fatalf("plan: %s", dump(pl))
			}
			// Nothing else happens: not even the import rule 18 would do.
			if len(pl.Catalog.Tracks) != 1 {
				t.Error("the Catalog changed")
			}
		})
	}
}

// S20: the Primary emptied by mistake. The Sync stops, and offers the
// restore; it does not start it.
func TestRule1FarFewerFilesStops(t *testing.T) {
	var tracks []*Track
	var ssdFiles []File
	for i := 0; i < 100; i++ {
		p := fmt.Sprintf("A/%02d.flac", i)
		tracks = append(tracks, track(fmt.Sprint("T", i), p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		ssdFiles = append(ssdFiles, file(p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
	}
	c := catalog(tracks...)
	ssd := secondaryOf("ssd", LocalRules, 1, ssdFiles...)
	all := filesOf(c)
	// 10% of 100 is 10: 9 gone files are restored (rule 9), 10 stop.
	pl := MakePlan(input(c, primaryOf(all[9:]...), ssd))
	if pl.Stopped || len(pl.Of(OpRestore)) != 9 {
		t.Errorf("9 gone: stopped %v, %d restores", pl.Stopped, len(pl.Of(OpRestore)))
	}
	pl = MakePlan(input(c, primaryOf(all[10:]...), ssd))
	if !pl.Stopped || len(pl.Of(OpRestore)) != 0 || len(pl.Of(OpPrimaryRestore)) != 1 {
		t.Errorf("10 gone: %s", dump(pl))
	}
	pl = MakePlan(input(c, primaryOf(), ssd)) // S20: 0 files
	if !pl.Stopped || !strings.Contains(pl.Reason, "far fewer") {
		t.Errorf("empty primary: %s", dump(pl))
	}
	// "This is correct, continue": rule 9 for each gone file.
	in := input(c, primaryOf(), ssd)
	in.ContinueFewer = true
	if pl := MakePlan(in); pl.Stopped || len(pl.Of(OpRestore)) != 100 {
		t.Errorf("continue: stopped %v, %d restores", pl.Stopped, len(pl.Of(OpRestore)))
	}
	// A folder moved on the Primary is not a gone file: no stop.
	var moved []File
	for _, f := range all {
		f.Path = "Jazz/" + f.Path
		moved = append(moved, f)
	}
	if pl := MakePlan(input(c, primaryOf(moved...), ssd)); pl.Stopped || len(pl.Of(OpMoveTrack)) != 100 {
		t.Errorf("a moved folder: %s", dump(pl))
	}
}

func TestFewerLimitSmallLibraries(t *testing.T) {
	for n, want := range map[int]int{1: 3, 5: 3, 29: 3, 31: 4, 100: 10, 4999: 500, 16800: 500} {
		if got := fewerLimit(n); got != want {
			t.Errorf("fewerLimit(%d) = %d, want %d", n, got, want)
		}
	}
	for n, want := range map[int]int{1: 1, 10: 1, 100: 5, 599: 30, 600: 30, 16800: 30} {
		if got := pauseLimit(n); got != want {
			t.Errorf("pauseLimit(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestRule2OfflineSecondarySkipped(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1)
	ssd.Online = false
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, nil, fileOps...)
	if !hasAct(pl, 2, OpOffline, "ssd", "") || pl.States["ssd"] != StateOffline {
		t.Errorf("plan %s states %v", dump(pl), pl.States)
	}
}

func TestRule3NotSettledWaits(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	// A new file on the Primary that is not Settled: not added.
	pr := primaryOf(append(filesOf(c), unsettled(file("New/01.flac", "n1", "n")))...)
	// A new file on a Secondary that is not Settled: not imported.
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01.flac", "a1", "a"), unsettled(file("Live/01.flac", "l1", "l")))
	pl := MakePlan(input(c, pr, srv))
	expectActs(t, pl, nil, fileOps...)
	if len(pl.Catalog.Tracks) != 1 || !hasAct(pl, 3, OpWait, "proton", "New/01.flac") ||
		!hasAct(pl, 3, OpWait, "server", "Live/01.flac") {
		t.Errorf("plan %s", dump(pl))
	}
	if pl.States["server"] != StateCopying {
		t.Errorf("state %q", pl.States["server"])
	}
}

// A file gone for less than 2 minutes, or gone while another file on the
// Primary is not Settled (it may be the same file, moved), waits: rule 3
// before rules 8 and 9.
func TestRule3GoneFileWaitsBeforeRules8And9(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	pr := primaryOf()
	pr.Absent = map[string]bool{"Blue/01.flac": true}
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, nil, OpRestore, OpMarkMissing)
	if !hasAct(pl, 3, OpWait, "proton", "Blue/01.flac") {
		t.Errorf("plan %s", dump(pl))
	}
	// Gone long enough, but a renamed copy is still being written.
	pr = primaryOf(unsettled(file("Blue/01 Song.flac", "a2", "a")))
	pl = MakePlan(input(c, pr, ssd))
	expectActs(t, pl, nil, OpRestore, OpMarkMissing)
	// The next listing: the new file is Settled; a move with a retag.
	pr = primaryOf(file("Blue/01 Song.flac", "a2", "a"))
	pl = MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{"8 move-track proton:Blue/01.flac->Blue/01 Song.flac"}, OpMoveTrack, OpRestore, OpAddTrack)
}

func TestRule5ReaderWritesNothing(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	in := input(c, primaryOf(), secondaryOf("ssd", LocalRules, 1, file("New/x.flac", "x", "x")))
	in.Writer = false
	pl := MakePlan(in)
	if !pl.Stopped || pl.Actions[0].Rule != 5 {
		t.Errorf("plan %s", dump(pl))
	}
}

// ---- Rules 7 to 12: the Primary ----

// S17: one of two identical files deleted. Rule 7 removes only the copy
// at the deleted path; rule 13 keeps the other.
func TestRule7DeleteOneOfTwoIdenticalFiles(t *testing.T) {
	c := catalog(track("A", "A/x.flac", "x1", "x"), track("B", "B/x.flac", "x1", "x"))
	acts0, err := Delete(c, "proton", []string{"B"}, t0, "Mac 1")
	if err != nil || len(acts0) != 1 || acts0[0].Op != OpTrash || acts0[0].Path != "B/x.flac" {
		t.Fatalf("delete: %v %v", acts0, err)
	}
	d := c.Deletions[0]
	if d.FileID != "B" || d.Path != "B/x.flac" || !d.Has(h("x1")) || d.Device != "Mac 1" {
		t.Errorf("entry %+v", d)
	}
	srv := secondaryOf("server", PosixRules, 2, file("A/x.flac", "x1", "x"), file("B/x.flac", "x1", "x"))
	pl := MakePlan(input(c, primaryOf(file("A/x.flac", "x1", "x")), srv))
	expectActs(t, pl, []string{"7 trash server:B/x.flac"}, fileOps...)
}

// Rule 7 looks at the path only; a Library file at that path now that
// has the same bytes is kept (rule 13 first).
func TestRule7NeverRemovesTheLibraryFileAtThatPath(t *testing.T) {
	c := catalog(track("A", "A/x.flac", "x1", "x"), track("B", "B/x.flac", "x1", "x"))
	if _, err := Delete(c, "proton", []string{"B"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	// A person moves A/x.flac to B/x.flac on the Primary (rule 8).
	srv := secondaryOf("server", PosixRules, 2, file("A/x.flac", "x1", "x"), file("B/x.flac", "x1", "x"))
	pl := MakePlan(input(c, primaryOf(file("B/x.flac", "x1", "x")), srv))
	expectActs(t, pl, []string{"8 move-track proton:A/x.flac->B/x.flac", "15 trash server:A/x.flac"},
		append(fileOps, OpMoveTrack)...)
}

// S19: a folder moved on the Primary. Rule 8 before rule 9: the moved
// files are not restored, and the Secondaries move their copies.
func TestRule8MoveBeforeRule9(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"), track("B", "Blue/02.flac", "b1", "b"))
	pr := primaryOf(file("Jazz/Blue/01.flac", "a1", "a"), file("Jazz/Blue/02.flac", "b1", "b"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"), file("Blue/02.flac", "b1", "b"))
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{
		"8 move-track proton:Blue/01.flac->Jazz/Blue/01.flac", "8 move-track proton:Blue/02.flac->Jazz/Blue/02.flac",
		"15 move ssd:Blue/01.flac->Jazz/Blue/01.flac", "15 move ssd:Blue/02.flac->Jazz/Blue/02.flac",
	}, append(fileOps, OpMoveTrack, OpAddTrack, OpMarkMissing)...)
	if pl.Catalog.Tracks["A"].Path != "Jazz/Blue/01.flac" {
		t.Error("the track did not keep its file id")
	}
}

// S14: renamed and retagged on the Primary: exactly one gone file and
// one new file with its Audio Hash is a move and a retag.
func TestRule8MoveWithRetag(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	pr := primaryOf(file("Blue/01 Song.flac", "a2", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{
		"8 move-track proton:Blue/01.flac->Blue/01 Song.flac",
		"15 move ssd:Blue/01.flac->Blue/01 Song.flac",
		"15 copy ssd:Blue/01 Song.flac<-proton:Blue/01 Song.flac",
	}, append(fileOps, OpMoveTrack, OpAddTrack)...)
	tr := pl.Catalog.Tracks["A"]
	if !tr.IsCurrent(h("a2")) || !tr.Has(h("a1")) || len(pl.Catalog.Duplicates()) != 0 {
		t.Errorf("track %+v", tr)
	}
}

// Two gone files and two new files with one Audio Hash: not "exactly
// one", so no move is guessed.
func TestRule8AmbiguousAudioIsNotAMove(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"), track("B", "Best/07.flac", "b1", "a"))
	pr := primaryOf(file("Blue/01 x.flac", "a2", "a"), file("Best/07 x.flac", "b2", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"), file("Best/07.flac", "b1", "a"))
	pl := MakePlan(input(c, pr, ssd))
	if len(pl.Of(OpMoveTrack)) != 0 || len(pl.Of(OpRestore)) != 2 || len(pl.Of(OpAddTrack)) != 2 {
		t.Errorf("plan %s", dump(pl))
	}
}

// S18: deleted outside MediaLayer: restored from a Secondary.
func TestRule9RestoresFromSecondary(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	pl := MakePlan(input(c, primaryOf(), ssd))
	expectActs(t, pl, []string{"9 restore proton:Blue/01.flac<-ssd:Blue/01.flac"}, fileOps...)
	if !hasAct(pl, 9, OpCheck, "proton", "Blue/01.flac") || pl.Catalog.Tracks["A"].Verified {
		t.Error("a restored file must pass the Check")
	}
}

// Rule 9 takes the current version from any Source before an older one
// from a faster Source.
func TestRule9PrefersTheCurrentVersion(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a2", "a", "a1"))
	fast := secondaryOf("ssd", LocalRules, 0, file("Blue/01.flac", "a1", "a"))
	slow := secondaryOf("server", PosixRules, 9, file("Blue/01.flac", "a2", "a"))
	pl := MakePlan(input(c, primaryOf(), fast, slow))
	expectActs(t, pl, []string{"9 restore proton:Blue/01.flac<-server:Blue/01.flac"}, OpRestore)
	// Only an older version anywhere: restored, and the user is told.
	pl = MakePlan(input(c, primaryOf(), fast))
	r := pl.Of(OpRestore)
	if len(r) != 1 || !strings.Contains(r[0].Reason, "older version") || !pl.Catalog.Tracks["A"].IsCurrent(h("a1")) {
		t.Errorf("plan %s", dump(pl))
	}
}

func TestRule9FromATrash(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	pr := primaryOf()
	pr.Trash = []TrashFile{{File: file(".medialayer/trash/x/Blue/01.flac", "a1", "a"), Rel: "Blue/01.flac", TrashedAt: t0}}
	pl := MakePlan(input(c, pr))
	expectActs(t, pl, []string{"9 restore proton:Blue/01.flac<-proton:.medialayer/trash/x/Blue/01.flac"}, OpRestore)
}

// S22 and S25: no copy anywhere: a Missing Track, kept with its file id;
// a Library file with its audio is offered for a relink.
func TestRule9MissingTrack(t *testing.T) {
	c := catalog(track("A", "Blue/02 Rain.flac", "r1", "rain"), track("B", "Best Of/05 Rain.flac", "r9", "rain"),
		track("C", "Blue/01.flac", "c1", "c"))
	pr := primaryOf(file("Best Of/05 Rain.flac", "r9", "rain"), file("Blue/01.flac", "c1", "c"))
	pl := MakePlan(input(c, pr))
	if !hasAct(pl, 9, OpMarkMissing, "proton", "Blue/02 Rain.flac") || pl.Catalog.Tracks["A"].State != Missing {
		t.Errorf("plan %s", dump(pl))
	}
	offers := pl.Of(OpRelinkOffer)
	if len(offers) != 1 || offers[0].To != "Best Of/05 Rain.flac" {
		t.Errorf("relink offers %v", offers)
	}
	// One week later the SSD is connected: restored with the same file id.
	c2 := pl.Catalog
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/02 Rain.flac", "r1", "rain"))
	pl = MakePlan(input(c2, pr, ssd))
	expectActs(t, pl, []string{"14 restore proton:Blue/02 Rain.flac<-ssd:Blue/02 Rain.flac"}, OpRestore)
	if pl.Catalog.Tracks["A"].State != Present {
		t.Error("not restored")
	}
}

// S31: damaged on the Primary: rule 10 before rule 11, so the damage is
// not copied; a good copy replaces it.
func TestRule10DamageBeforeRule11(t *testing.T) {
	c := catalog(track("A", "Blue/03 Sun.flac", "s1", "sun"))
	pr := primaryOf(damaged("Blue/03 Sun.flac", "junk"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/03 Sun.flac", "s1", "sun"))
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{"10 trash proton:Blue/03 Sun.flac", "10 restore proton:Blue/03 Sun.flac<-ssd:Blue/03 Sun.flac"},
		fileOps...)
	if len(pl.Of(OpUpdateTrack)) != 0 || !pl.Catalog.Tracks["A"].IsCurrent(h("s1")) {
		t.Errorf("the damage reached the Catalog: %s", dump(pl))
	}
}

// S32: no good copy: the damaged file stays, the track is marked, and
// the Secondaries keep their copies.
func TestRule10NoGoodCopy(t *testing.T) {
	c := catalog(track("A", "Blue/04 Moon.flac", "m1", "moon"))
	pr := primaryOf(damaged("Blue/04 Moon.flac", "junk"))
	srv := secondaryOf("server", PosixRules, 2, damaged("Blue/04 Moon.flac", "junk2"))
	pl := MakePlan(input(c, pr, srv))
	if !hasAct(pl, 10, OpMarkDamaged, "proton", "Blue/04 Moon.flac") || len(pl.Of(OpTrash)) != 0 ||
		len(pl.Of(OpRestore)) != 0 {
		t.Errorf("plan %s", dump(pl))
	}
	// Damage is never copied to a Secondary: the Primary's file is not
	// the Catalog's version, so it is no source.
	if len(pl.Of(OpCopy)) != 0 {
		t.Errorf("damage copied: %s", dump(pl))
	}
}

// Rule 11: changed on the Primary. A retag is copied to each Secondary
// (the old copy goes to the Trash, by rule 15: an older version).
func TestRule11RetagOnThePrimary(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	pr := primaryOf(file("Blue/01.flac", "a2", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{"11 update-track proton:Blue/01.flac", "15 copy ssd:Blue/01.flac<-proton:Blue/01.flac"},
		append(fileOps, OpUpdateTrack)...)
	if pl.OutsideChanges != 0 {
		t.Errorf("a retag was counted: %d", pl.OutsideChanges)
	}
}

// S15: the audio of many files changed outside MediaLayer: a pause.
// Files that did not change go on syncing.
func TestRule11PauseForManyAudioChanges(t *testing.T) {
	var tracks []*Track
	var pf, sf []File
	for i := 0; i < 1000; i++ {
		p := fmt.Sprintf("A/%03d.flac", i)
		tracks = append(tracks, track(fmt.Sprint("T", i), p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		sf = append(sf, file(p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		if i < 40 {
			pf = append(pf, file(p, fmt.Sprint("w", i), fmt.Sprint("new", i)))
		} else {
			pf = append(pf, file(p, fmt.Sprint("v", i), fmt.Sprint("a", i)))
		}
	}
	pf = append(pf, file("New/x.flac", "x", "x"))
	c := catalog(tracks...)
	ssd := secondaryOf("ssd", LocalRules, 1, sf...)
	pl := MakePlan(input(c, primaryOf(pf...), ssd))
	if len(pl.Of(OpPause)) != 40 || len(pl.Of(OpUpdateTrack)) != 0 || pl.States["proton"] != StatePaused {
		t.Fatalf("pause: %d pauses, %d updates", len(pl.Of(OpPause)), len(pl.Of(OpUpdateTrack)))
	}
	// The secondaries keep the old files; the new file is still copied.
	expectActs(t, pl, []string{"12 copy ssd:New/x.flac<-proton:New/x.flac"}, OpCopy, OpTrash)
	// 30 or fewer is no pause.
	in := input(c, primaryOf(pf[10:]...), ssd)
	in.Primary.Files = append(append([]File{}, sf[:10]...), pf[10:]...)
	if pl := MakePlan(in); len(pl.Of(OpPause)) != 0 || len(pl.Of(OpUpdateTrack)) != 30 {
		t.Errorf("30 changes: %d pauses, %d updates", len(pl.Of(OpPause)), len(pl.Of(OpUpdateTrack)))
	}
	// The changes of the last 24 hours count too.
	in.OutsideChanges = 1
	if pl := MakePlan(in); len(pl.Of(OpPause)) != 30 {
		t.Errorf("30 + 1 earlier: %d pauses", len(pl.Of(OpPause)))
	}
	// "Accept the changes".
	in = input(c, primaryOf(pf...), ssd)
	in.AcceptChanges = true
	if pl := MakePlan(in); len(pl.Of(OpUpdateTrack)) != 40 || len(pl.Of(OpCopy)) != 41 {
		t.Errorf("accept: %d updates %d copies", len(pl.Of(OpUpdateTrack)), len(pl.Of(OpCopy)))
	}
	// "Restore the old files": the changed files to the Primary's Trash,
	// the old ones back from a Secondary.
	in.AcceptChanges, in.RestoreOld = false, true
	pl = MakePlan(in)
	if len(pl.Of(OpRestore)) != 40 || !hasAct(pl, 11, OpTrash, "proton", "A/000.flac") {
		t.Errorf("restore old: %d restores", len(pl.Of(OpRestore)))
	}
}

// Rule 12: a new file on the Primary goes into the Catalog and to each
// Secondary.
func TestRule12NewFileOnThePrimary(t *testing.T) {
	c := catalog()
	pr := primaryOf(file("Blue/01.flac", "a1", "a"), file("Blue/cover.jpg", "c1", ""))
	ssd := secondaryOf("ssd", LocalRules, 1)
	drive := secondaryOf("drive", DriveRules, 3)
	pl := MakePlan(input(c, pr, ssd, drive))
	expectActs(t, pl, []string{
		"12 add-track proton:Blue/01.flac", "12 add-track proton:Blue/cover.jpg",
		"12 copy ssd:Blue/01.flac<-proton:Blue/01.flac", "12 copy ssd:Blue/cover.jpg<-proton:Blue/cover.jpg",
		"12 copy drive:Blue/01.flac<-proton:Blue/01.flac", "12 copy drive:Blue/cover.jpg<-proton:Blue/cover.jpg",
	}, append(fileOps, OpAddTrack)...)
}

// S27, case 4: a Deleted File put back on the Primary by a person is the
// deleted track again: its file id and File History, and the entry
// leaves the Log. An older copy on an offline Secondary is then rule
// 15's, not an import.
func TestRule12DeletedFileBackOnThePrimary(t *testing.T) {
	c := catalog(track("A", "Live/01 Intro.flac", "i2", "intro", "i1"))
	if _, err := Delete(c, "proton", []string{"A"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	pr := primaryOf(file("Live/01 Intro.flac", "i2", "intro"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Old/Intro.flac", "i1", "intro"))
	pl := MakePlan(input(c, pr, ssd))
	tr := pl.Catalog.Tracks["A"]
	if tr == nil || len(pl.Catalog.Deletions) != 0 || !tr.Has(h("i1")) {
		t.Fatalf("plan %s", dump(pl))
	}
	expectActs(t, pl, []string{"15 move ssd:Old/Intro.flac->Live/01 Intro.flac",
		"15 copy ssd:Live/01 Intro.flac<-proton:Live/01 Intro.flac"}, fileOps...)
}

// ---- Rules 13 to 18: a Secondary ----

// S58 and statement 7: the same file under another Unicode form is at
// the Library Path; under another case on a Secondary that ignores case,
// it is renamed to the exact case (no copy); on one that doesn't, it is
// at a New Path.
func TestRule13NamesAndCase(t *testing.T) {
	c := catalog(track("A", "Café/01 Intro.flac", "i1", "intro"))
	decomposed := "Café/01 Intro.flac"
	srv := secondaryOf("server", PosixRules, 2, file(decomposed, "i1", "intro"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["server"] != StateSynced {
		t.Errorf("state %s", pl.States["server"])
	}
	c = catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("blue/01.flac", "a1", "a"))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"13 move ssd:blue/01.flac->Blue/01.flac"}, fileOps...)
	srv = secondaryOf("server", PosixRules, 2, file("blue/01.flac", "a1", "a"))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"15 move server:blue/01.flac->Blue/01.flac"}, fileOps...)
}

// Two files under one name in two Unicode forms: the one with the exact
// bytes is at the Library Path; with neither, the Secondary is
// incomplete and nothing is touched.
func TestRule13TwoUnicodeForms(t *testing.T) {
	c := catalog(track("A", "Café/01.flac", "i1", "intro"))
	srv := secondaryOf("server", PosixRules, 2, file("Café/01.flac", "i1", "intro"), file("Café/01.flac", "z", "z"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"18 import proton:Cafe\u0301/01 (2).flac<-server:Cafe\u0301/01.flac",
		"15 move server:Cafe\u0301/01.flac->Cafe\u0301/01 (2).flac"}, fileOps...)

	// "ẹ́" has no precomposed letter: its NFC form and two other
	// orders of its marks are three byte forms of one name.
	c = catalog(track("A", "D\u1eb9\u0301/01.flac", "i1", "intro"))
	srv = secondaryOf("server", PosixRules, 2, file("De\u0323\u0301/01.flac", "i1", "intro"),
		file("De\u0301\u0323/01.flac", "z", "z"))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["server"] != StateIncomplete {
		t.Errorf("state %s, plan %s", pl.States["server"], dump(pl))
	}
}

// S23: a file at the path of a Missing Track is kept; rule 14 before
// rule 17, so it is never replaced.
func TestRule14KeepsTheFileAtAMissingTracksPath(t *testing.T) {
	m := track("A", "Blue/02 Rain.flac", "r1", "rain")
	m.State = Missing
	c := catalog(m, track("B", "Blue/01.flac", "b1", "b"))
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01.flac", "b1", "b"), file("Blue/02 Rain.flac", "r7", "rain"))
	pl := MakePlan(input(c, primaryOf(file("Blue/01.flac", "b1", "b")), srv))
	expectActs(t, pl, nil, fileOps...)
	if !hasAct(pl, 14, OpPossible, "server", "Blue/02 Rain.flac") {
		t.Errorf("plan %s", dump(pl))
	}
}

// S55: the same bytes as a Library file, at a New Path: rule 15 before
// rule 18. Not imported; the Secondary has the file already, so the copy
// goes to its Trash.
func TestRule15CopyAtANewPathBeforeRule18(t *testing.T) {
	c := catalog(track("A", "Blue/01 Song.flac", "s1", "song"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01 Song.flac", "s1", "song"), file("Favourites/Song.flac", "s1", "song"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 trash ssd:Favourites/Song.flac"}, fileOps...)
	if r := pl.Of(OpTrash)[0].Reason; !strings.Contains(r, "Blue/01 Song.flac") {
		t.Errorf("reason %q", r)
	}
}

// S57: a folder renamed on a Secondary is moved back; no data over the
// network.
func TestRule15LayoutChangeOnASecondaryDoesNotStay(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"), track("B", "Blue/cover.jpg", "c1", ""))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Joni Mitchell - Blue/01.flac", "a1", "a"),
		file("Joni Mitchell - Blue/cover.jpg", "c1", ""))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 move ssd:Joni Mitchell - Blue/01.flac->Blue/01.flac",
		"15 move ssd:Joni Mitchell - Blue/cover.jpg->Blue/cover.jpg"}, fileOps...)
}

// S28: back after two retags and a move: moved to the Library Path, then
// replaced with the current file. Not imported.
func TestRule15OldVersionAfterRetagsAndAMove(t *testing.T) {
	c := catalog(track("A", "Jazz/Blue/02 Rain.flac", "r3", "rain", "r1", "r2"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/02 Rain.flac", "r1", "rain"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 move ssd:Blue/02 Rain.flac->Jazz/Blue/02 Rain.flac",
		"15 copy ssd:Jazz/Blue/02 Rain.flac<-proton:Jazz/Blue/02 Rain.flac"}, fileOps...)
}

// When several Library files have the File Hash, the copy goes to the
// first, in path order, that the Secondary lacks; the other is copied.
func TestRule15SeveralLibraryFilesWithTheHash(t *testing.T) {
	c := catalog(track("A", "A/x.flac", "x1", "x"), track("B", "B/x.flac", "x1", "x"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Z/x.flac", "x1", "x"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 move ssd:Z/x.flac->A/x.flac", "12 copy ssd:B/x.flac<-proton:B/x.flac"}, fileOps...)
	// The Secondary has A/x.flac already: B is the one it lacks.
	ssd = secondaryOf("ssd", LocalRules, 1, file("A/x.flac", "x1", "x"), file("Z/x.flac", "x1", "x"))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 move ssd:Z/x.flac->B/x.flac"}, fileOps...)
}

// Two files on a Secondary swap their paths: each moves to its Library
// Path, nothing is trashed and nothing is copied.
func TestRule15Swap(t *testing.T) {
	c := catalog(track("A", "A.flac", "a1", "a"), track("B", "B.flac", "b1", "b"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("A.flac", "b1", "b"), file("B.flac", "a1", "a"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 move ssd:A.flac->B.flac", "15 move ssd:B.flac->A.flac"}, fileOps...)
}

// A copy of a Library file never moves onto a path where MediaLayer
// keeps another file: a different recording there is imported first and
// moved aside.
func TestRule15MoveOntoADifferentRecording(t *testing.T) {
	c := catalog(track("A", "P/a.flac", "a1", "a"))
	srv := secondaryOf("server", PosixRules, 2, file("P/a.flac", "x1", "xrec"), file("Q/a.flac", "a1", "a"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{
		"17 import proton:P/a (2).flac<-server:P/a.flac",
		"17 move server:P/a.flac->P/a (2).flac",
		"15 move server:Q/a.flac->P/a.flac",
	}, fileOps...)
	// With imports off the different recording stays: nothing moves onto
	// it, and the Secondary is incomplete.
	srv.ImportsOff = true
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["server"] != StateIncomplete || !hasAct(pl, 17, OpNotImported, "server", "P/a.flac") {
		t.Errorf("plan %s state %s", dump(pl), pl.States["server"])
	}
}

// S26: after "Pick a keeper", an old copy of the deleted Duplicate is a
// Deleted File (rule 16); a retagged copy with the keeper's audio is
// imported as a Duplicate (rule 18).
func TestRule16DeletedFile(t *testing.T) {
	c := catalog(track("A", "Blue/02 Rain.flac", "a1", "rain"), track("B", "Best/05 Rain.flac", "b1", "rain"))
	if _, err := PickKeeper(c, "proton", "A", []string{"A", "B"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	srv := secondaryOf("server", PosixRules, 2, file("Blue/02 Rain.flac", "a1", "rain"),
		file("Old/Rain.flac", "b1", "rain"), file("Old/Rain retag.flac", "b2", "rain"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"16 trash server:Old/Rain.flac", "18 import proton:Old/Rain retag.flac<-server:Old/Rain retag.flac"},
		fileOps...)
	if len(pl.Catalog.Duplicates()) != 1 {
		t.Error("the import is not shown as a Duplicate")
	}
	if !strings.Contains(pl.Of(OpTrash)[0].Reason, "deleted in MediaLayer") {
		t.Errorf("reason %q", pl.Of(OpTrash)[0].Reason)
	}
}

// S17, case 4: a Secondary offline during the delete: the copy at the
// deleted path is a copy of the Library file kept, and goes to the
// Trash; the kept file is never removed (rule 13 before 15 and 16).
func TestRule13Before16ForIdenticalFiles(t *testing.T) {
	c := catalog(track("A", "A/x.flac", "x1", "x"), track("B", "B/x.flac", "x1", "x"))
	if _, err := Delete(c, "proton", []string{"B"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	ssd := secondaryOf("ssd", LocalRules, 1, file("A/x.flac", "x1", "x"), file("B/x.flac", "x1", "x"))
	pl := MakePlan(input(c, primaryOf(file("A/x.flac", "x1", "x")), ssd))
	for _, a := range pl.Of(OpTrash) {
		if a.Path == "A/x.flac" {
			t.Fatal("the kept file was removed")
		}
	}
	expectActs(t, pl, []string{"7 trash ssd:B/x.flac"}, fileOps...)
}

// S13: retagged on a Secondary: the same audio, not a different
// recording: replaced with the Library file, not imported.
func TestRule17RetagOnASecondaryIsReplaced(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01.flac", "a9", "a"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"17 copy server:Blue/01.flac<-proton:Blue/01.flac"}, fileOps...)
	// S33: a different cover image on Drive is replaced too.
	c = catalog(track("C", "Blue/cover.jpg", "c1", ""))
	drive := secondaryOf("drive", DriveRules, 3, file("Blue/cover.jpg", "c2", ""))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), drive))
	expectActs(t, pl, []string{"17 copy drive:Blue/cover.jpg<-proton:Blue/cover.jpg"}, fileOps...)
}

// S4, item 5: a different rip at a Library Path is imported with a
// suffix first, so no recording is lost.
func TestRule17DifferentRecordingImportedFirst(t *testing.T) {
	c := catalog(track("A", "Blue/01 Track.flac", "a1", "a"))
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01 Track.flac", "r1", "otherrip"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{
		"17 import proton:Blue/01 Track (2).flac<-server:Blue/01 Track.flac",
		"17 move server:Blue/01 Track.flac->Blue/01 Track (2).flac",
		"12 copy server:Blue/01 Track.flac<-proton:Blue/01 Track.flac",
	}, fileOps...)
	// The import is first in the plan, before anything on the Secondary.
	if pl.Actions[0].Op != OpImport {
		t.Errorf("first action %v", pl.Actions[0])
	}
}

// S29: ransomware keeps the names: the encrypted files do not decode,
// are not Audio Files, and are replaced; .locked files are not imported.
func TestRule17And18Ransomware(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"), track("B", "Blue/02.flac", "b1", "b"))
	srv := secondaryOf("server", PosixRules, 2, damaged("Blue/01.flac", "enc1"), file("Blue/02.flac.locked", "enc2", ""))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"17 copy server:Blue/01.flac<-proton:Blue/01.flac", "12 copy server:Blue/02.flac<-proton:Blue/02.flac"},
		fileOps...)
	if !hasAct(pl, 18, OpNotImported, "server", "Blue/02.flac.locked") {
		t.Errorf("plan %s", dump(pl))
	}
}

// A replacement waits until the Library file passed the Check.
func TestRule17WaitsForTheCheck(t *testing.T) {
	tr := track("A", "Blue/01.flac", "a1", "a")
	tr.Verified = false
	c := catalog(tr)
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01.flac", "a9", "a"))
	// The Check has not read the file on the Primary yet: its listed hash
	// is not fresh.
	pl := MakePlan(input(c, primaryOf(stale(filesOf(c)[0])), srv))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["server"] != StateCopying {
		t.Errorf("state %s plan %s", pl.States["server"], dump(pl))
	}
}

// Fresh facts: a file is removed or replaced only on a hash made in this
// Sync (or by an Inventory scan after its listing).
func TestFreshFactsBeforeARemoval(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"), stale(file("Favourites/x.flac", "a1", "a")),
		stale(file("Blue/01.flac.bak.flac", "z", "z")))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"18 import proton:Blue/01.flac.bak.flac<-ssd:Blue/01.flac.bak.flac"}, fileOps...)
	if !hasAct(pl, 3, OpNeedFacts, "ssd", "Favourites/x.flac") {
		t.Errorf("plan %s", dump(pl))
	}
}

// S9: new files at New Paths are imported at the same Relative Path,
// and copied to the other Secondaries from there.
func TestRule18Import(t *testing.T) {
	c := catalog()
	srv := secondaryOf("server", PosixRules, 2, file("New Album/01.flac", "n1", "n1"), file("New Album/cover.jpg", "c", ""))
	ssd := secondaryOf("ssd", LocalRules, 1)
	pl := MakePlan(input(c, primaryOf(), srv, ssd))
	expectActs(t, pl, []string{
		"18 import proton:New Album/01.flac<-server:New Album/01.flac",
		"18 import proton:New Album/cover.jpg<-server:New Album/cover.jpg",
		"18 copy ssd:New Album/01.flac<-server:New Album/01.flac",
		"18 copy ssd:New Album/cover.jpg<-server:New Album/cover.jpg",
	}, fileOps...)
	if pl.Imports["server"] != 2 {
		t.Errorf("imports %v", pl.Imports)
	}
}

// The three cases of rule 18 in which a file is not imported, and S10:
// a FLAC file that does not decode is not an Audio File.
func TestRule18NotImported(t *testing.T) {
	c := catalog(track("K", "Kept/x.flac", "k1", "kept"))
	if _, err := Delete(catalog(track("D", "Gone/d.flac", "d1", "gone")), "proton", []string{"D"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	c2 := catalog(track("K", "Kept/x.flac", "k1", "kept"), track("D", "Gone/d.flac", "d1", "gone"))
	if _, err := Delete(c2, "proton", []string{"D"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	srv := secondaryOf("server", PosixRules, 2, file("Kept/x.flac", "k1", "kept"),
		file("Misc/song.wav", "w", ""),              // not an Audio File or a Companion File
		file("Misc/notes.txt", "t", ""),             // a Companion File only beside Audio Files
		damaged("Live/01 cut.flac", "cut"),          // S10: does not decode
		file("Other/d retag.flac", "d9", "gone"),    // the audio of a deleted file
		file("Other/kept retag.flac", "k9", "kept"), // a Library file has the audio: a Duplicate
		file("Live/02 cut.mp3", "mp", "cutmp3"))     // S10: an MP3 cut short still reads
	pl := MakePlan(input(c2, primaryOf(file("Kept/x.flac", "k1", "kept")), srv))
	expectActs(t, pl, []string{
		"18 import proton:Other/kept retag.flac<-server:Other/kept retag.flac",
		"18 import proton:Live/02 cut.mp3<-server:Live/02 cut.mp3",
	}, fileOps...)
	for _, p := range []string{"Misc/song.wav", "Misc/notes.txt", "Live/01 cut.flac", "Other/d retag.flac"} {
		if !hasAct(pl, 18, OpNotImported, "server", p) {
			t.Errorf("%s: not shown as not imported: %s", p, dump(pl))
		}
	}
	_ = c
	// S45: imports off for a shared Secondary.
	drive := secondaryOf("drive", DriveRules, 3, file("Kept/x.flac", "k1", "kept"), file("My Song.mp3", "m", "my"))
	drive.ImportsOff = true
	pl = MakePlan(input(c2, primaryOf(file("Kept/x.flac", "k1", "kept")), drive))
	expectActs(t, pl, nil, fileOps...)
	if !hasAct(pl, 18, OpNotImported, "drive", "My Song.mp3") {
		t.Errorf("plan %s", dump(pl))
	}
}

// S30: more than 100 imports in one day after the first Sync: the
// imports stop, and MediaLayer asks. The first Sync has no limit.
func TestRule18ImportLimit(t *testing.T) {
	c := catalog()
	var fs []File
	for i := 0; i < 150; i++ {
		fs = append(fs, file(fmt.Sprintf("N/%03d.mp3", i), fmt.Sprint("n", i), fmt.Sprint("n", i)))
	}
	srv := secondaryOf("server", PosixRules, 2, fs...)
	srv.ImportsToday = 90
	pl := MakePlan(input(c, primaryOf(), srv))
	if len(pl.Of(OpImport)) != 10 || len(pl.Of(OpPauseImports)) != 1 || pl.States["server"] != StatePaused {
		t.Errorf("%d imports, %d pauses, state %s", len(pl.Of(OpImport)), len(pl.Of(OpPauseImports)), pl.States["server"])
	}
	srv.ImportsApproved = true
	if pl := MakePlan(input(c, primaryOf(), srv)); len(pl.Of(OpImport)) != 150 {
		t.Errorf("approved: %d imports", len(pl.Of(OpImport)))
	}
	srv.ImportsApproved, srv.FirstSync = false, true
	if pl := MakePlan(input(c, primaryOf(), srv)); len(pl.Of(OpImport)) != 150 {
		t.Errorf("first sync: %d imports", len(pl.Of(OpImport)))
	}
}

// S60: the Primary cannot hold the path: imported at a path with "_",
// and the file on the Secondary is moved there (rule 15).
func TestRule18PathThePrimaryCannotHold(t *testing.T) {
	c := catalog()
	pr := primaryOf()
	pr.Rules = PathRules{CaseInsensitive: true, Refused: "?", MaxName: 255}
	srv := secondaryOf("server", PosixRules, 2, file("What?/01 Intro.flac", "w", "w"))
	pl := MakePlan(input(c, pr, srv))
	expectActs(t, pl, []string{"18 import proton:What_/01 Intro.flac<-server:What?/01 Intro.flac",
		"15 move server:What?/01 Intro.flac->What_/01 Intro.flac"}, fileOps...)
}

// S51, case 2: a Secondary that tells case apart has Track.flac and
// track.flac; the Primary ignores case, so the import gets a suffix and
// the Secondary's file moves to it.
func TestRule18SuffixOnACaseInsensitivePrimary(t *testing.T) {
	c := catalog(track("A", "Track.flac", "t1", "t"))
	srv := secondaryOf("server", PosixRules, 2, file("Track.flac", "t1", "t"), file("track.flac", "u1", "u"))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"18 import proton:track (2).flac<-server:track.flac",
		"15 move server:track.flac->track (2).flac"}, fileOps...)
}

// Two Secondaries with one new file: one import; the second Secondary
// already has the new Library file (rule 13).
func TestRule18OneImportForTwoSecondaries(t *testing.T) {
	c := catalog()
	ssd := secondaryOf("ssd", LocalRules, 1, file("New/x.flac", "x", "x"))
	srv := secondaryOf("server", PosixRules, 2, file("New/x.flac", "x", "x"))
	pl := MakePlan(input(c, primaryOf(), ssd, srv))
	expectActs(t, pl, []string{"18 import proton:New/x.flac<-ssd:New/x.flac"}, fileOps...)
	if pl.States["server"] != StateSynced {
		t.Errorf("server %s", pl.States["server"])
	}
}

// S59 and S51 case 1: a Library Path that a Secondary cannot hold, or
// two Library Paths that are one name there: never written under
// another name; the Secondary is incomplete and lists them.
func TestPathsASecondaryCannotHold(t *testing.T) {
	c := catalog(track("A", "AC:DC/Back in Black.flac", "b", "b"), track("B", "Blue/01.flac", "a", "a"))
	srv := secondaryOf("server", SMBRules, 2)
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, []string{"12 copy server:Blue/01.flac<-proton:Blue/01.flac"}, fileOps...)
	if pl.States["server"] != StateIncomplete || !hasAct(pl, 12, OpIncomplete, "server", "AC:DC/Back in Black.flac") {
		t.Errorf("plan %s", dump(pl))
	}
	c = catalog(track("A", "Track.flac", "t1", "t"), track("B", "track.flac", "u1", "u"))
	pr := primaryOf(filesOf(c)...)
	pr.Rules = PosixRules
	ext := secondaryOf("disk", LocalRules, 1, file("Track.flac", "t1", "t"))
	pl = MakePlan(input(c, pr, ext))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["disk"] != StateIncomplete {
		t.Errorf("plan %s", dump(pl))
	}
}

// A copy, at a name the server makes up, of a Library file whose path
// the Secondary cannot hold (Samba shows a name with a colon as
// "LS5F7K~B"): kept and listed, never imported again.
func TestCopyOfAPathASecondaryCannotHold(t *testing.T) {
	c := catalog(track("A", "Lahti : Vanska/01.flac", "v", "v"), track("B", "Lahti : Vanska/cover.jpg", "c", ""))
	srv := secondaryOf("server", SMBRules, 2, file("flac/LS5F7K~B/01.flac", "v", "v"), file("flac/LS5F7K~B/cover.jpg", "c", ""))
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), srv))
	expectActs(t, pl, nil, fileOps...)
	if pl.States["server"] != StateIncomplete || !hasAct(pl, 12, OpWait, "server", "flac/LS5F7K~B/01.flac") ||
		!hasAct(pl, 12, OpWait, "server", "flac/LS5F7K~B/cover.jpg") {
		t.Errorf("plan %s", dump(pl))
	}
}

// Every empty file has the same hashes, so an empty file is never taken
// for a copy of an empty Library file at another path: not moved there,
// not trashed as a second copy.
func TestEmptyFilesAreNotCopiesOfEachOther(t *testing.T) {
	empty := func(f File) File {
		f.Size, f.Hashes = 0, Hashes{SHA256: emptySHA256}
		return f
	}
	a := track("A", "Corrs/Good.txt", "x", "")
	a.Size, a.Hashes = 0, Hashes{SHA256: emptySHA256}
	b := track("B", "Corrs/RuTracker.txt", "x", "")
	b.Size, b.Hashes = 0, Hashes{SHA256: emptySHA256}
	c := catalog(a, b)
	pr := primaryOf(empty(file("Corrs/Good.txt", "x", "")), empty(file("Corrs/RuTracker.txt", "x", "")))
	srv := secondaryOf("server", SMBRules, 2, empty(file("Corrs/Good.txt", "x", "")),
		empty(damaged("flac/Cartel/07 Luckie St.flac", "x")), empty(damaged("flac/Cartel/09 If I Fail.flac", "x")))
	pl := MakePlan(input(c, pr, srv))
	expectActs(t, pl, []string{"12 copy server:Corrs/RuTracker.txt<-proton:Corrs/RuTracker.txt"}, fileOps...)
}

// S16 and S62: a delete while the SSD is offline; a month later, the
// SSD's copies go to its Trash (rule 16).
func TestDeleteWhileASecondaryIsOffline(t *testing.T) {
	c := catalog(track("A", "Live/01.flac", "l1", "l"), track("B", "Live/02.flac", "l2", "l2"), track("C", "Blue/01.flac", "b", "b"))
	acts, err := Delete(c, "proton", []string{"A", "B"}, t0, "Mac 1")
	if err != nil || len(acts) != 2 || len(c.Tracks) != 1 || len(c.Deletions) != 2 {
		t.Fatalf("delete: %v %v", acts, err)
	}
	ssd := secondaryOf("ssd", LocalRules, 1, file("Live/01.flac", "l1", "l"), file("Live/02.flac", "l2", "l2"),
		file("Blue/01.flac", "b", "b"))
	in := input(c, primaryOf(file("Blue/01.flac", "b", "b")), ssd)
	in.Now = t0.Add(30 * 24 * time.Hour)
	pl := MakePlan(in)
	expectActs(t, pl, []string{"7 trash ssd:Live/01.flac", "7 trash ssd:Live/02.flac"}, fileOps...)
}

// ---- The Trash: rule 4, the 30-day limit and Empty Trash ----

func trashFile(p, v, a string, at time.Time) TrashFile {
	return TrashFile{File: file(TrashPath(at, "x", p), v, a), Rel: p, TrashedAt: at}
}

func TestTrash30DaysPerCopy(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	ssd.Trash = []TrashFile{trashFile("Old/x.flac", "x", "x", t0.Add(-31*24*time.Hour)),
		trashFile("Old/y.flac", "y", "y", t0.Add(-29*24*time.Hour))}
	pl := MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"4 purge ssd:" + ssd.Trash[0].Path}, fileOps...)
	// Clocks that disagree: nothing is purged.
	ssd.ClockOK = false
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, nil, OpPurge)
	// A clock that went back: nothing is purged.
	ssd.ClockOK = true
	ssd.Trash = append(ssd.Trash, trashFile("Old/z.flac", "z", "z", t0.Add(time.Hour)))
	pl = MakePlan(input(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, nil, OpPurge)
}

// S24: the only copy of a Missing Track stays in the Trash after 30
// days. A copy of a damaged track, or of a Library file not yet
// checked, too.
func TestTrashKeepsCopiesOfMissingAndDamagedTracks(t *testing.T) {
	m := track("A", "Blue/02 Rain.flac", "r1", "rain")
	m.State = Missing
	d := track("B", "Blue/04 Moon.flac", "m1", "moon")
	d.State = Damaged
	u := track("C", "Blue/05.flac", "u1", "u")
	u.Verified = false
	c := catalog(m, d, u)
	ssd := secondaryOf("ssd", LocalRules, 1)
	ssd.Online = true
	old := t0.Add(-40 * 24 * time.Hour)
	ssd.Trash = []TrashFile{trashFile("x/a", "r1", "rain", old), trashFile("x/b", "m1", "moon", old),
		trashFile("x/c", "u1", "u", old), trashFile("x/d", "other", "", old)}
	pr := primaryOf(damaged("Blue/04 Moon.flac", "junk"), stale(file("Blue/05.flac", "u1", "u")))
	pl := MakePlan(input(c, pr, ssd))
	expectActs(t, pl, []string{"4 purge ssd:" + ssd.Trash[3].Path}, OpPurge)
}

// S65: "Empty Trash" asks first, deletes the copies it can reach, and a
// later Sync deletes those of a Source that was offline. A copy moved to
// a Trash after "Empty Trash" starts its own 30 days.
func TestEmptyTrash(t *testing.T) {
	c := catalog(track("A", "Live/01.flac", "l1", "l"), track("B", "Blue/01.flac", "b", "b"))
	if _, err := Delete(c, "proton", []string{"A"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	pr := primaryOf(file("Blue/01.flac", "b", "b"))
	pr.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0)}
	srv := secondaryOf("server", PosixRules, 2, file("Blue/01.flac", "b", "b"))
	srv.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0.Add(time.Hour))}
	ssd := secondaryOf("ssd", LocalRules, 1)
	ssd.Online = false
	ssd.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0.Add(time.Hour))}
	in := input(c, pr, srv, ssd)
	in.Now = t0.Add(48 * time.Hour)
	ids := []int64{c.Deletions[0].ID}
	q, _, err := EmptyTrash(in, ids, false)
	if !errors.Is(err, ErrNeedsConfirm) || q != "Delete 1 tracks permanently from each Source? You cannot undo this." {
		t.Fatalf("question %q %v", q, err)
	}
	if !c.Deletions[0].EmptiedAt.IsZero() {
		t.Fatal("emptied before the confirmation")
	}
	_, acts, err := EmptyTrash(in, ids, true)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(actsOf(acts), []string{"4 purge proton:" + pr.Trash[0].Path, "4 purge server:" + srv.Trash[0].Path}) {
		t.Errorf("purges %v", actsOf(acts))
	}
	if len(c.Deletions) != 1 || c.Deletions[0].EmptiedAt.IsZero() {
		t.Error("the entry must stay in the Deletions Log, with the time")
	}
	if v := TrashView(true, c, []*Source{pr, srv, ssd}, in.Now); len(v) != 0 {
		t.Errorf("trash view after Empty Trash: %+v", v)
	}
	// The SSD comes back: its copy, moved before Empty Trash, is purged;
	// its file at the old path goes to the Trash (rule 16) and starts a
	// new 30 days.
	ssd.Online = true
	ssd.Files = []File{file("Blue/01.flac", "b", "b"), file("Live/01.flac", "l1", "l")}
	in = input(c, primaryOf(file("Blue/01.flac", "b", "b")), ssd)
	in.Now = t0.Add(72 * time.Hour)
	pl := MakePlan(in)
	expectActs(t, pl, []string{"7 trash ssd:Live/01.flac", "4 purge ssd:" + ssd.Trash[0].Path}, fileOps...)
	ssd.Trash = append(ssd.Trash, trashFile("Live/01.flac", "l1", "l", t0.Add(72*time.Hour)))
	if v := TrashView(true, c, []*Source{ssd}, t0.Add(72*time.Hour)); len(v) != 1 || v[0].DaysLeft != 30 {
		t.Errorf("a copy trashed after Empty Trash: %+v", v)
	}
}

// Empty Trash never runs while a gone file must still be restored.
func TestEmptyTrashWaitsForRestores(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a1", "a"), track("B", "Blue/02.flac", "b1", "b"), track("C", "X/c.flac", "c", "c"),
		track("D", "X/d.flac", "d", "d"))
	if _, err := Delete(c, "proton", []string{"B"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	ssd := secondaryOf("ssd", LocalRules, 1, file("Blue/01.flac", "a1", "a"))
	in := input(c, primaryOf(file("X/c.flac", "c", "c"), file("X/d.flac", "d", "d")), ssd) // Blue/01.flac is gone
	if _, _, err := EmptyTrash(in, []int64{1}, true); err == nil {
		t.Error("emptied while a restore is pending")
	}
	in.Primary.ListErr = errors.New("outage")
	if _, _, err := EmptyTrash(in, []int64{1}, true); err == nil {
		t.Error("emptied while rule 1 stops the Sync")
	}
}

func actsOf(as []Action) []string {
	return acts(&Plan{Actions: as})
}

// R24: only a Writer has the Trash view. S62: browsable by the tags of
// the Deletions Log; days left are those of the copy kept longest;
// "Source offline" when each Source with a copy is.
func TestTrashView(t *testing.T) {
	tr := track("A", "Live/01.flac", "l1", "l")
	tr.Tags = map[string]string{"artist": "The Band", "album": "Live", "genre": "Rock", "composer": "R. R."}
	c := catalog(tr)
	if _, err := Delete(c, "proton", []string{"A"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	pr := primaryOf()
	pr.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0)}
	ssd := secondaryOf("ssd", LocalRules, 1)
	ssd.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0.Add(10*24*time.Hour))}
	ssd.Online = false
	if v := TrashView(false, c, []*Source{pr, ssd}, t0); v != nil {
		t.Error("a Reader has a Trash view")
	}
	v := TrashView(true, c, []*Source{pr, ssd}, t0.Add(12*24*time.Hour))
	if len(v) != 1 || v[0].DaysLeft != 28 || v[0].Offline || v[0].Artist() != "The Band" || v[0].Album() != "Live" ||
		v[0].Genre() != "Rock" || v[0].Composer() != "R. R." {
		t.Fatalf("view %+v", v)
	}
	pr.Online = false
	if v := TrashView(true, c, []*Source{pr, ssd}, t0); !v[0].Offline {
		t.Error("not shown as offline")
	}
}

// S63 and S64: Restore from Trash puts the track back with its file id,
// at its path or one with a suffix; the next Sync takes the copies on
// the Secondaries out of their Trashes, with no data over the network.
func TestRestoreFromTrash(t *testing.T) {
	c := catalog(track("A", "Live/01.flac", "l1", "l"))
	if _, err := Delete(c, "proton", []string{"A"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	pr := primaryOf()
	pr.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0)}
	ssd := secondaryOf("ssd", LocalRules, 1)
	ssd.Trash = []TrashFile{trashFile("Live/01.flac", "l1", "l", t0)}
	acts, err := RestoreFromTrash(c, pr, []*Source{ssd}, []int64{c.Deletions[0].ID}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(actsOf(acts), []string{"0 move proton:" + pr.Trash[0].Path + "->Live/01.flac"}) {
		t.Errorf("acts %v", actsOf(acts))
	}
	if c.Tracks["A"] == nil || len(c.Deletions) != 0 || !c.Tracks["A"].FromTrash {
		t.Fatalf("catalog %+v", c)
	}
	pl := MakePlan(input(c, primaryOf(file("Live/01.flac", "l1", "l")), ssd))
	expectActs(t, pl, []string{"12 move ssd:" + ssd.Trash[0].Path + "->Live/01.flac"}, fileOps...)

	// S64: the path is taken: a suffix.
	c = catalog(track("A", "Blue/01 Song.flac", "s1", "s"))
	if _, err := Delete(c, "proton", []string{"A"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	c.Tracks["N"] = track("N", "Blue/01 Song.flac", "n1", "n")
	pr = primaryOf(file("Blue/01 Song.flac", "n1", "n"))
	pr.Trash = []TrashFile{trashFile("Blue/01 Song.flac", "s1", "s", t0)}
	acts, err = RestoreFromTrash(c, pr, nil, []int64{c.Deletions[0].ID}, t0)
	if err != nil || acts[0].To != "Blue/01 Song (2).flac" || !strings.Contains(acts[0].Reason, "taken") {
		t.Errorf("acts %v %v", acts, err)
	}
	// No Trash that can be reached has a copy.
	c = catalog(track("A", "X.flac", "x", "x"))
	_, _ = Delete(c, "proton", []string{"A"}, t0, "Mac 1")
	if _, err := RestoreFromTrash(c, primaryOf(), nil, []int64{c.Deletions[0].ID}, t0); err == nil {
		t.Error("restored with no copy")
	}
}

// ---- The Catalog, references and paths ----

func TestFindByR16Order(t *testing.T) {
	a := track("A", "Blue/01.flac", "a2", "a", "a1")
	b := track("B", "Best/05.flac", "b1", "dup")
	b2 := track("C", "Live/05.flac", "c1", "dup")
	c := catalog(a, b, b2)
	c.Relinks["OLD"] = "A"
	cases := []struct {
		name string
		ref  Ref
		id   string
		step int
	}{
		{"file id", Ref{LibraryID: "LIB", FileID: "A"}, "A", 1},
		{"relinked id", Ref{LibraryID: "LIB", FileID: "OLD"}, "A", 1},
		{"file hash in the File History", Ref{LibraryID: "LIB", FileID: "X", SHA256: "sha-a1"}, "A", 2},
		{"one Library file with the audio", Ref{LibraryID: "LIB", FileID: "X", AudioHash: "aud-a"}, "A", 3},
		{"audio and path", Ref{LibraryID: "LIB", FileID: "X", AudioHash: "aud-dup", Path: "Live/05.flac"}, "C", 4},
		{"path, no hash", Ref{LibraryID: "LIB", FileID: "X", Path: "Best/05.flac"}, "B", 5},
	}
	for _, cs := range cases {
		m := c.Find(cs.ref)
		if m.Track == nil || m.Track.FileID != cs.id || m.Step != cs.step || m.Exact != (cs.step <= 2) {
			t.Errorf("%s: %+v", cs.name, m)
		}
	}
	// A path is not used when the reference has a hash.
	if m := c.Find(Ref{LibraryID: "LIB", FileID: "X", SHA256: "sha-none", Path: "Best/05.flac"}); !m.NotAvailable {
		t.Errorf("path with a hash: %+v", m)
	}
	// S48: another Library's reference.
	if m := c.Find(Ref{LibraryID: "OTHER", FileID: "A"}); !m.NotAvailable {
		t.Error("found in another Library")
	}
	// S43: deleted, then Restore from Trash: found again by its file id.
	ref := c.RefOf(c.Tracks["A"])
	_, _ = Delete(c, "proton", []string{"A"}, t0, "Mac 1")
	if m := c.Find(ref); !m.NotAvailable {
		t.Error("a deleted track is available")
	}
}

func TestRelink(t *testing.T) {
	m := track("A", "Blue/02 Rain.flac", "r1", "rain")
	m.State = Missing
	c := catalog(m, track("B", "Best/05 Rain.flac", "b1", "rain"))
	ref := c.RefOf(m)
	if err := Relink(c, "B", "A"); err == nil {
		t.Error("relinked a present track")
	}
	if err := Relink(c, "A", "B"); err != nil {
		t.Fatal(err)
	}
	if got := c.Find(ref); got.Track == nil || got.Track.FileID != "B" || got.Step != 1 {
		t.Errorf("after relink %+v", got)
	}
}

func TestDuplicatesAndNotDuplicates(t *testing.T) {
	c := catalog(track("A", "Blue/01.flac", "a", "same"), track("B", "Best/05.flac", "b", "same"), track("C", "X.flac", "c", "c"))
	if d := c.Duplicates(); len(d) != 1 || len(d[0]) != 2 {
		t.Fatalf("duplicates %v", d)
	}
	c.MarkNotDuplicates("B", "A")
	if d := c.Duplicates(); len(d) != 0 {
		t.Errorf("after Not duplicates: %v", d)
	}
}

func TestPathModel(t *testing.T) {
	if LocalRules.Key("Blue/01.flac") != LocalRules.Key("blue/01.FLAC") || PosixRules.Key("Blue") == PosixRules.Key("blue") {
		t.Error("case")
	}
	if PosixRules.Key("Café") != PosixRules.Key("Café") {
		t.Error("NFC")
	}
	if PrimaryKey("Blue") == PrimaryKey("blue") {
		t.Error("on the Primary, case makes another name")
	}
	for _, p := range []string{"AC:DC/x.flac", "a/b?.flac", "dot./x", "space /x", strings.Repeat("n", 256) + ".flac"} {
		if SMBRules.CanHold(p) == nil {
			t.Errorf("SMB holds %q", p)
		}
		s := SMBRules.Sanitize(p)
		if SMBRules.CanHold(s) != nil || s == p {
			t.Errorf("sanitize %q = %q", p, s)
		}
	}
	if s := SMBRules.Sanitize(strings.Repeat("n", 300) + ".flac"); !strings.HasSuffix(s, ".flac") || len(s) != 255 {
		t.Errorf("long name %q", s)
	}
	if DriveRules.CanHold("AC:DC/x.flac") != nil {
		t.Error("Drive refused a colon")
	}
	for in, want := range map[string]string{"A/Track.flac": "A/Track (2).flac", "x": "x (2)", "A/.flac": "A/.flac (2)"} {
		if got := WithSuffix(in, 2); got != want {
			t.Errorf("WithSuffix(%q) = %q", in, got)
		}
	}
	for p, want := range map[string]bool{".medialayer/repo.json": true, ".medialayer-old-X/a.flac": true,
		"A/.DS_Store": true, "A/._x.flac": true, "A/.medialayer/x": false, "A/x.flac": false} {
		if Ignored(p) != want {
			t.Errorf("Ignored(%q) = %v", p, !want)
		}
	}
}

func TestCatalogRoundTrip(t *testing.T) {
	a := track("A", "Blue/01.flac", "a2", "a", "a1")
	a.Tags = map[string]string{"artist": "Joni"}
	a.Art = []string{"art1"}
	m := track("M", "Gone.flac", "g", "g")
	m.State = Missing
	c := catalog(a, m, track("B", "Blue/02.flac", "b", "b"))
	c.Relinks["OLD"] = "A"
	c.MarkNotDuplicates("A", "B")
	if _, err := Delete(c, "proton", []string{"B"}, t0, "Mac 1"); err != nil {
		t.Fatal(err)
	}
	c.Deletions[0].EmptiedAt = t0.Add(time.Hour)
	p := t.TempDir() + "/000001.sqlite"
	if err := SaveCatalog(p, c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCatalog(p)
	if err != nil {
		t.Fatal(err)
	}
	ga := got.Tracks["A"]
	if got.LibraryID != "LIB" || len(got.Tracks) != 2 || ga.Tags["artist"] != "Joni" || len(ga.History) != 1 ||
		!ga.Has(h("a1")) || got.Tracks["M"].State != Missing || got.Relinks["OLD"] != "A" || len(got.NotDuplicates) != 1 {
		t.Fatalf("loaded %+v %+v", got, ga)
	}
	d := got.Deletions[0]
	if d.FileID != "B" || !d.Has(h("b")) || !d.EmptiedAt.Equal(t0.Add(time.Hour)) || d.Device != "Mac 1" {
		t.Errorf("deletion %+v", d)
	}
	// A new entry after loading gets a new id.
	if _, err := Delete(got, "proton", []string{"A"}, t0, "Mac 1"); err != nil || got.Deletions[1].ID == d.ID {
		t.Errorf("ids %d %d", d.ID, got.Deletions[1].ID)
	}
}
