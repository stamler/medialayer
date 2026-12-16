package core

import (
	"slices"
	"testing"

	"github.com/stamler/medialayer/internal/library"
)

func TestCheckAdoptSkip(t *testing.T) {
	got, err := checkAdoptSkip([]string{ListTrash, ListImport, ListTrash})
	if err != nil || !slices.Equal(got, []string{ListImport, ListTrash}) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := checkAdoptSkip([]string{ListRestore}); err == nil {
		t.Error("restores can't be left out")
	}
}

func actionStrings(as []library.Action) []string {
	var out []string
	for _, a := range as {
		out = append(out, a.String())
	}
	return out
}

func TestLeaveOutDropsTheKindsLeftOut(t *testing.T) {
	share := &library.Source{ID: "smb", Rules: library.SMBRules, Files: []library.File{
		{Path: "flac/A/01.flac"}, {Path: "flac/A/02.flac"}, {Path: "audio/music/B/01.flac"},
		{Path: "flac/B/01.flac"}, {Path: "flac/C/empty.flac"},
	}}
	other := &library.Source{ID: "ssd", Rules: library.LocalRules}
	in := library.Input{Secondaries: []*library.Source{share, other}}
	rename1 := library.Action{Rule: 15, Op: library.OpMove, Source: "smb", Path: "flac/A/01.flac", To: "audio/music/A/01.flac"}
	rename2 := library.Action{Rule: 15, Op: library.OpMove, Source: "smb", Path: "flac/A/02.flac", To: "audio/music/A/02.flac"}
	// The wrong file at B/01 goes to the trash, and a copy moves in.
	trashB := library.Action{Rule: 17, Op: library.OpTrash, Source: "smb", Path: "audio/music/B/01.flac"}
	renameB := library.Action{Rule: 15, Op: library.OpMove, Source: "smb", Path: "flac/B/01.flac", To: "audio/music/B/01.flac"}
	trashC := library.Action{Rule: 15, Op: library.OpTrash, Source: "smb", Path: "flac/C/empty.flac"}
	copyD := library.Action{Rule: 12, Op: library.OpCopy, Source: "smb", Path: "audio/music/D/01.flac", To: "audio/music/D/01.flac"}
	ssdCopy := library.Action{Rule: 12, Op: library.OpCopy, Source: "ssd", Path: "x.flac", To: "x.flac"}
	all := []library.Action{trashB, trashC, rename1, rename2, renameB, copyD, ssdCopy}
	newPlan := func() *library.Plan {
		return &library.Plan{Actions: slices.Clone(all), States: map[string]string{"smb": library.StateSynced, "ssd": library.StateSynced}}
	}

	// Trash left out: B/01 still holds the wrong file, so the rename
	// onto it waits too; the other renames and the copy go ahead.
	pl := newPlan()
	report := *pl
	report.Actions = slices.Clone(all)
	left := leaveOut(pl, &report, in, map[string][]string{"smb": {ListTrash}})
	want := actionStrings([]library.Action{rename1, rename2, copyD, ssdCopy})
	if !left["smb"] || left["ssd"] || !slices.Equal(actionStrings(pl.Actions), want) ||
		!slices.Equal(actionStrings(report.Actions), want) {
		t.Errorf("trash left out: %v %v", left, actionStrings(pl.Actions))
	}
	if pl.States["smb"] != library.StateIncomplete || pl.States["ssd"] != library.StateSynced {
		t.Errorf("states %v", pl.States)
	}

	// Renames left out: the trash of the file a rename would replace
	// waits too, the other trash and the copies go ahead.
	pl = newPlan()
	report = *pl
	left = leaveOut(pl, &report, in, map[string][]string{"smb": {ListRename}})
	want = actionStrings([]library.Action{trashC, copyD, ssdCopy})
	if !left["smb"] || !slices.Equal(actionStrings(pl.Actions), want) {
		t.Errorf("renames left out: %v", actionStrings(pl.Actions))
	}

	// Copies left out, replacements kept: only the copy to a free path.
	pl = newPlan()
	report = *pl
	leaveOut(pl, &report, in, map[string][]string{"smb": {ListCopy}})
	want = actionStrings([]library.Action{trashB, trashC, rename1, rename2, renameB, ssdCopy})
	if !slices.Equal(actionStrings(pl.Actions), want) {
		t.Errorf("copies left out: %v", actionStrings(pl.Actions))
	}

	// Nothing of a kind left out: nothing changes.
	pl = newPlan()
	report = *pl
	if left := leaveOut(pl, &report, in, map[string][]string{"smb": {ListReplace}}); len(left) != 0 ||
		!slices.Equal(actionStrings(pl.Actions), actionStrings(all)) || pl.States["smb"] != library.StateSynced {
		t.Errorf("replace left out: %v %v", left, actionStrings(pl.Actions))
	}
}

// A replacement over a file that a left-out rename would have moved
// away waits too: it would put that file in the trash instead.
func TestLeaveOutKeepsAFileARenameWouldMove(t *testing.T) {
	share := &library.Source{ID: "smb", Rules: library.SMBRules, Files: []library.File{
		{Path: "audio/music/A/01.flac"},
	}}
	in := library.Input{Secondaries: []*library.Source{share}}
	away := library.Action{Rule: 15, Op: library.OpMove, Source: "smb", Path: "audio/music/A/01.flac", To: "audio/music/B/01.flac"}
	over := library.Action{Rule: 12, Op: library.OpCopy, Source: "smb", Path: "audio/music/A/01.flac", To: "audio/music/A/01.flac"}
	pl := &library.Plan{Actions: []library.Action{away, over}, States: map[string]string{"smb": library.StateSynced}}
	report := *pl
	leaveOut(pl, &report, in, map[string][]string{"smb": {ListRename}})
	if len(pl.Actions) != 0 {
		t.Errorf("kept %v", actionStrings(pl.Actions))
	}
}
