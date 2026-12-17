package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// holdFiles are the files in a Source's hold folder.
func (w *world) holdFiles(src string) []string {
	var out []string
	root := filepath.Join(w.dirs[src], ".medialayer", "hold")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// A swap stopped after each of its moves, as by a quit, loses no file:
// the next Sync puts back what was held and finishes the swap.
func TestSwapStoppedAtEachMove(t *testing.T) {
	a, b := song("a", "A"), song("b", "B")
	for stopAt := 1; ; stopAt++ {
		w := newWorld(t, "server")
		w.write("proton", "A.flac", a)
		w.write("proton", "B.flac", b)
		w.sync()
		w.write("server", "A.flac", b)
		w.write("server", "B.flac", a)
		n := 0
		stopped := errors.New("quit")
		testHookMove = func() error {
			if n++; n == stopAt {
				return stopped
			}
			return nil
		}
		// Syncs until the swap is done or stopped: the first ones wait
		// for the changed files to settle.
		cut := false
		for round := 0; round < 4 && !cut; round++ {
			pl, res, err := w.s.Sync(context.Background())
			if pl != nil && pl.Stopped {
				t.Fatalf("stop %d: the sync stopped: %s", stopAt, pl.Reason)
			}
			cut = err != nil || (res != nil && res.Failed["server"] != nil)
			if !cut {
				w.s.Catalog = pl.Catalog
			}
			w.now = w.now.Add(3 * time.Minute)
		}
		testHookMove = func() error { return nil }
		w.sync()
		want := map[string]string{"A.flac": a, "B.flac": b}
		expectFiles(t, w.files("proton"), want)
		expectFiles(t, w.files("server"), want)
		if h := w.holdFiles("server"); len(h) > 0 {
			t.Errorf("stop %d: left in the hold folder: %v", stopAt, h)
		}
		if !cut {
			// The swap ran to its end: every stop was tried. Its two
			// moves go through the hold folder, two moves each.
			if stopAt < 5 {
				t.Errorf("the swap ran to its end at stop %d, before its 4 moves", stopAt)
			}
			break
		}
	}
}

// RecoverHeld puts a held file where it was going, else back where it
// was, else in the Trash, and never removes one.
func TestRecoverHeld(t *testing.T) {
	w := newWorld(t, "server")
	f := w.s.Secondaries[0].Fs
	ctx := context.Background()
	journal := `{"moves":[` +
		`{"hold":".medialayer/hold/x-1","from":"A.flac","to":"B.flac"},` +
		`{"hold":".medialayer/hold/x-2","from":"C.flac","to":"D.flac"},` +
		`{"hold":".medialayer/hold/x-3","from":"E.flac","to":"F.flac"},` +
		`{"hold":".medialayer/hold/x-4","from":"G.flac","to":"H.flac"}]}`
	w.write("server", ".medialayer/hold/x-0.json", journal)
	w.write("server", ".medialayer/hold/x-1", "one")   // to a free path
	w.write("server", ".medialayer/hold/x-2", "two")   // its To taken: back
	w.write("server", "D.flac", "dee")                 //
	w.write("server", ".medialayer/hold/x-3", "three") // both taken: Trash
	w.write("server", "E.flac", "ee")
	w.write("server", "F.flac", "ef")
	// x-4 was never held (the quit came first): G.flac stays.
	w.write("server", "G.flac", "gee")
	w.write("server", ".medialayer/hold/y-9", "stray") // no journal names it
	held := []string{".medialayer/hold/x-0.json", ".medialayer/hold/x-1", ".medialayer/hold/x-2",
		".medialayer/hold/x-3", ".medialayer/hold/y-9"}
	n, err := RecoverHeld(ctx, f, held, w.now)
	if err != nil || n != 3 {
		t.Fatalf("RecoverHeld = %d, %v", n, err)
	}
	expectFiles(t, w.files("server"), map[string]string{"B.flac": "one", "C.flac": "two", "D.flac": "dee",
		"E.flac": "ee", "F.flac": "ef", "G.flac": "gee"})
	expectFiles(t, w.trash("server"), map[string]string{"E.flac": "three"})
	if h := w.holdFiles("server"); len(h) != 1 || filepath.Base(h[0]) != "y-9" {
		t.Errorf("hold folder = %v, want only the stray file", h)
	}
}
