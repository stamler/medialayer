package core

import (
	"fmt"
	"slices"

	"github.com/stamler/medialayer/internal/library"
)

// An added folder's changes applied in part. Its card lists the changes
// by kind (the lists of PendingChange), each with a checkbox; the kinds
// the user unticks are source.AdoptSkip. The Sync after the yes does the
// rest, and the folder is then reviewed again, so the card shows what
// was left out, to apply now or later.

// adoptKinds are the kinds of change the card can leave out. Restores
// are not among them: they bring back Library files the primary lost.
var adoptKinds = []string{ListRename, ListCopy, ListReplace, ListTrash, ListImport}

// checkAdoptSkip refuses a kind the card can't leave out, and returns
// the kinds sorted, without repeats.
func checkAdoptSkip(skip []string) ([]string, error) {
	var out []string
	for _, k := range skip {
		if !slices.Contains(adoptKinds, k) {
			return nil, fmt.Errorf("%q isn't a kind of change that can be left out", k)
		}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, nil
}

// leaveOut drops from pl, and from report (the plan the card shows),
// the actions of the kinds that each Secondary in skip leaves out, and
// returns the Secondaries that had any. Imports are left out before the
// plan is made (ImportsOff), as they change the Catalog; renames,
// copies, replacements and trash only change files on the Secondary.
//
// Leaving one kind out can make a kept action unsafe, so these go too:
// a rename onto a path that still holds a file (one that a left-out
// trash or rename would have taken away first), a trash of the file at
// a path that a left-out rename would have filled, and a copy over a
// file that a left-out rename would have moved away (it would go to the
// trash instead of being renamed).
//
// Another Secondary may have planned to copy a file from this one at
// the place a left-out rename puts it: that copy fails for this Sync,
// and the next one, with this folder in review again, plans it from
// elsewhere.
func leaveOut(pl, report *library.Plan, in library.Input, skip map[string][]string) map[string]bool {
	left := map[string]bool{}
	if len(skip) == 0 {
		return left
	}
	type site struct{ src, key string }
	rules := map[string]library.PathRules{}
	held := map[site]bool{} // paths that hold a file on a Secondary that leaves something out
	for _, s := range in.Secondaries {
		if skip[s.ID] == nil {
			continue
		}
		rules[s.ID] = s.Rules
		for _, f := range s.Files {
			held[site{s.ID, s.Rules.Key(f.Path)}] = true
		}
	}
	kind := func(a library.Action) string {
		switch a.Op {
		case library.OpMove:
			return ListRename
		case library.OpTrash:
			return ListTrash
		case library.OpImport:
			return ListImport
		case library.OpCopy:
			if held[site{a.Source, rules[a.Source].Key(a.To)}] {
				return ListReplace
			}
			return ListCopy
		}
		return ""
	}
	of := func(a library.Action) string {
		if a.Op == library.OpImport {
			return a.From.Source
		}
		return a.Source
	}
	drop := map[int]bool{}
	// What the kept actions do to each path: a file renamed or trashed
	// away frees it, a rename fills it.
	freed, filled := map[site]bool{}, map[site]bool{}
	stays := map[site]bool{} // files a dropped rename would have moved away
	for i, a := range pl.Actions {
		id := of(a)
		k := kind(a)
		if skip[id] == nil || k == "" {
			continue
		}
		if slices.Contains(skip[id], k) {
			drop[i] = true
			if a.Op == library.OpMove {
				filled[site{id, rules[id].Key(a.To)}] = true // would have been
				stays[site{id, rules[id].Key(a.Path)}] = true
			}
			continue
		}
		if a.Op == library.OpMove || a.Op == library.OpTrash {
			freed[site{id, rules[id].Key(a.Path)}] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i, a := range pl.Actions {
			id := of(a)
			if drop[i] || skip[id] == nil {
				continue
			}
			to := site{id, rules[id].Key(a.To)}
			at := site{id, rules[id].Key(a.Path)}
			unsafe := a.Op == library.OpMove && held[to] && !freed[to] ||
				a.Op == library.OpTrash && filled[at] ||
				a.Op == library.OpCopy && stays[to] // would trash it in place of the rename

			if !unsafe {
				continue
			}
			drop[i], changed = true, true
			delete(freed, at) // its file stays
			if a.Op == library.OpMove {
				filled[to] = true
				stays[at] = true
			}
		}
	}
	if len(drop) == 0 {
		return left
	}
	dropped := map[string]bool{} // the actions, to find them in report
	var keep []library.Action
	for i, a := range pl.Actions {
		if drop[i] {
			left[of(a)] = true
			dropped[a.String()] = true
			continue
		}
		keep = append(keep, a)
	}
	pl.Actions = keep
	var shown []library.Action
	for _, a := range report.Actions {
		if !dropped[a.String()] {
			shown = append(shown, a)
		}
	}
	report.Actions = shown
	for id := range left {
		// Not a copy of the Library until the rest is applied too.
		if pl.States[id] == library.StateSynced {
			pl.States[id] = library.StateIncomplete
		}
	}
	return left
}
