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
		testHookStep = func() error {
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
		testHookStep = func() error { return nil }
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

// contents are every file's contents on a Source, in its Library and
// its Trash.
func (w *world) contents(src string) map[string]bool {
	out := map[string]bool{}
	for _, m := range []map[string]string{w.files(src), w.trash(src)} {
		for _, v := range m {
			out[v] = true
		}
	}
	return out
}

// A Sync stopped before each step that changes a file, as by a quit,
// loses nothing: the next Syncs end where an uncut one does, and every
// file's contents are still in a Library or a Trash.
func TestSyncStoppedAtEachStep(t *testing.T) {
	retries := TransferRetries
	TransferRetries = nil // a quit is not tried again
	t.Cleanup(func() { TransferRetries = retries })
	a, b, c, d, d2, e := song("a", "A"), song("b", "B"), song("c", "C"), song("d", "D"),
		song("d", "D retagged"), song("e", "E")
	scenario := func() *world {
		w := newWorld(t, "server")
		w.write("proton", "A.flac", a)
		w.write("proton", "B.flac", b)
		w.write("proton", "C.flac", c)
		w.write("proton", "D.flac", d)
		w.sync()
		w.write("server", "A.flac", b) // swapped on the copy
		w.write("server", "B.flac", a)
		w.remove("proton", "C.flac")    // deleted
		w.write("proton", "D.flac", d2) // retagged
		w.write("proton", "E.flac", e)  // new
		return w
	}
	whole := scenario()
	whole.sync()
	wantFiles := map[string]map[string]string{"proton": whole.files("proton"), "server": whole.files("server")}
	all := map[string]bool{}
	for _, src := range []string{"proton", "server"} {
		for v := range whole.contents(src) {
			all[v] = true
		}
	}
	for stopAt := 1; ; stopAt++ {
		w := scenario()
		n := 0
		testHookStep = func() error {
			if n++; n == stopAt {
				return errors.New("quit")
			}
			return nil
		}
		cut := false
		for round := 0; round < 4 && !cut; round++ {
			pl, res, err := w.s.Sync(context.Background())
			if pl != nil && pl.Stopped {
				t.Fatalf("stop %d: the sync stopped: %s", stopAt, pl.Reason)
			}
			cut = err != nil || (res != nil && len(res.Failed) > 0)
			if !cut {
				w.s.Catalog = pl.Catalog
			}
			w.now = w.now.Add(3 * time.Minute)
		}
		testHookStep = func() error { return nil }
		w.sync()
		for src, want := range wantFiles {
			expectFiles(t, w.files(src), want)
		}
		got := map[string]bool{}
		for _, src := range []string{"proton", "server"} {
			for v := range w.contents(src) {
				got[v] = true
			}
		}
		for v := range all {
			if !got[v] {
				t.Errorf("stop %d: %q is in no Library or Trash", stopAt, v)
			}
		}
		if h := w.holdFiles("server"); len(h) > 0 {
			t.Errorf("stop %d: left in the hold folder: %v", stopAt, h)
		}
		if !cut {
			if stopAt < 6 {
				t.Errorf("the sync ran to its end at stop %d", stopAt)
			}
			t.Logf("stopped before each of %d steps", stopAt-1)
			break
		}
	}
}

// Held files on a Source that isn't writable are left alone.
func TestRecoverHeldSkipsAReadOnlySource(t *testing.T) {
	w := newWorld(t, "server")
	w.s.Secondaries[0].Writable = false
	w.write("server", ".medialayer/hold/x-0.json", `{"moves":[{"hold":".medialayer/hold/x-1","from":"A.flac","to":"B.flac"}]}`)
	w.write("server", ".medialayer/hold/x-1", "one")
	if _, _, err := w.s.Plan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h := w.holdFiles("server"); len(h) != 2 {
		t.Errorf("hold folder = %v, want both files left", h)
	}
}

// A Sync stopped from outside, as by a lost sync lock, says why, and
// blames no Source for the copies it cut short.
func TestSyncCancelledBlamesNoSource(t *testing.T) {
	retries := TransferRetries
	TransferRetries = nil
	t.Cleanup(func() { TransferRetries = retries; testHookStep = func() error { return nil } })
	w := newWorld(t, "server")
	w.write("proton", "A.flac", song("a", "A"))
	lost := errors.New("lost the sync lock")
	ctx, cancel := context.WithCancelCause(context.Background())
	testHookStep = func() error {
		cancel(lost) // in the middle of the copy to server
		return context.Canceled
	}
	_, res, err := w.s.Sync(ctx)
	if !errors.Is(err, ErrStopped) || !errors.Is(err, lost) {
		t.Fatalf("err = %v, want ErrStopped and the lost lock", err)
	}
	if res == nil || len(res.Failed) > 0 {
		t.Errorf("res = %+v, want no Source failed", res)
	}
}
