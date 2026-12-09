package core

import (
	"sync"
	"testing"

	"github.com/stamler/medialayer/internal/library"
)

func TestApplyProgressCountsEachKind(t *testing.T) {
	p, first := newApplyProgress([]library.Action{
		{Op: library.OpImport}, {Op: library.OpImport}, {Op: library.OpCheck},
		{Op: library.OpCopy}, {Op: library.OpRestore},
		{Op: library.OpMove}, {Op: library.OpMove}, {Op: library.OpMove},
		{Op: library.OpTrash}, {Op: library.OpPurge}, {Op: library.OpWait},
	})
	if first != "importing" {
		t.Errorf("first = %q, want importing", first)
	}
	want := map[string]int64{"importing": 2, "copying": 2, "renaming": 3, "trashing": 1, "purging": 1}
	for k, n := range want {
		if p.total[k] != n {
			t.Errorf("total[%s] = %d, want %d", k, p.total[k], n)
		}
	}
	if len(p.total) != len(want) {
		t.Errorf("totals = %v, want %v", p.total, want)
	}
}

// A sync that imports an album and then renames the Secondary's copy to
// the Library's path shows each with its own count: the imports out of
// the imports, the renames out of the renames.
func TestStatusCountsOnlyTheWorkGoingOn(t *testing.T) {
	w := newImportHashWorld(t, 2, 3)
	w.sync() // settles the new files

	type seen struct {
		step        string
		done, total int64
	}
	var mu sync.Mutex
	var got []seen
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			j := w.c.Status().Job
			if j.Step == "" || j.Step == "listing" || j.Step == "checking" || j.Step == "saving" {
				continue
			}
			s := seen{j.Step, j.Done, j.Total}
			mu.Lock()
			if len(got) == 0 || got[len(got)-1] != s {
				got = append(got, s)
			}
			mu.Unlock()
		}
	}()
	w.sync() // imports, then renames the Secondary's files
	close(stop)
	<-done

	// The imports and renames are the albums' 6 files; the copies are
	// the Library's other files, new to the Secondary.
	want := map[string]int64{"importing": 6, "renaming": 6, "copying": 64}
	steps := map[string]bool{}
	for i, s := range got {
		if i > 0 && got[i-1].step != s.step && steps[s.step] {
			t.Errorf("went back to %s after %s: %v", s.step, got[i-1].step, got)
		}
		steps[s.step] = true
		if n, ok := want[s.step]; !ok || s.total != n {
			t.Errorf("%s %d of %d: want of %d, that kind's files only", s.step, s.done, s.total, n)
		}
		if s.done > s.total {
			t.Errorf("%s %d of %d", s.step, s.done, s.total)
		}
	}
	for k := range want {
		if !steps[k] {
			t.Errorf("never showed %s: %v", k, got)
		}
	}
}

// Where transfers of two kinds overlap, the line keeps the kind it shows
// until that kind is done, then moves on.
func TestApplyProgressDoesntFlip(t *testing.T) {
	p, first := newApplyProgress([]library.Action{
		{Op: library.OpImport}, {Op: library.OpImport}, {Op: library.OpCopy}, {Op: library.OpCopy}, {Op: library.OpCopy},
	})
	var j jobStatus
	p.show(&j, first)
	step := func(k string, done bool) {
		if done {
			p.done[k]++
		} else {
			p.started[k]++
		}
		p.at(&j, k)
	}
	step("importing", false)
	step("importing", false)
	step("importing", true)
	step("copying", false) // a copy starts
	step("copying", true)  // and ends, before the last import
	if j.Step != "importing" || j.Done != 1 || j.Total != 2 {
		t.Errorf("during the last import: %s %d of %d, want importing 1 of 2", j.Step, j.Done, j.Total)
	}
	step("copying", false) // another copy starts
	step("importing", true)
	if j.Step != "copying" || j.Done != 1 || j.Total != 3 {
		t.Errorf("last import done, a copy under way: %s %d of %d, want copying 1 of 3", j.Step, j.Done, j.Total)
	}
}

// A kind that runs alone (renames, the Trash) shows as it starts, and a
// transfer after it shows as it starts, though the kind before it has
// more to do later in the plan (another Secondary's).
func TestApplyProgressMovesOnBetweenSecondaries(t *testing.T) {
	p, first := newApplyProgress([]library.Action{
		{Op: library.OpMove}, {Op: library.OpCopy}, {Op: library.OpMove}, {Op: library.OpCopy},
	})
	var j jobStatus
	p.show(&j, first)
	begin := func(k string) { p.started[k]++; p.at(&j, k) }
	end := func(k string) { p.done[k]++; p.at(&j, k) }
	begin("renaming")
	end("renaming")
	begin("copying")
	if j.Step != "copying" || j.Done != 0 || j.Total != 2 {
		t.Errorf("first copy: %s %d of %d, want copying 0 of 2", j.Step, j.Done, j.Total)
	}
	end("copying")
	begin("renaming")
	if j.Step != "renaming" || j.Done != 1 || j.Total != 2 {
		t.Errorf("second Secondary's renames: %s %d of %d, want renaming 1 of 2", j.Step, j.Done, j.Total)
	}
}
