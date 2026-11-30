package library

import (
	"context"
	"slices"
	"testing"
	"time"
)

// What the app's Sync needs of the engine (internal/core/libsync.go).

// A Catalog made from an index can have a track with its File Hash and
// no Audio Hash. The first read of the same file gives it one, so that a
// later retag is a retag, not an outside change (rule 11).
func TestTrackLearnsItsAudioHash(t *testing.T) {
	tr := track("T", "A/01.flac", "v1", "")
	c := catalog(tr)
	pl := MakePlan(input(c, primaryOf(file("A/01.flac", "v1", "a"))))
	got := pl.Catalog.Tracks["T"]
	if got.AudioHash != "aud-a" || got.Hashes.Audio != "aud-a" || len(got.History) != 0 {
		t.Fatalf("track %+v, want the file's Audio Hash", got)
	}
	// Now a retag goes ahead, however many there are.
	in := input(pl.Catalog, primaryOf(file("A/01.flac", "v2", "a")))
	in.OutsideChanges = 1000
	pl = MakePlan(in)
	if pl.States["proton"] == StatePaused || len(pl.Of(OpPause)) != 0 {
		t.Fatalf("a retag paused: %s", dump(pl))
	}
	if got := pl.Catalog.Tracks["T"]; got.Hashes.SHA256 != "sha-v2" {
		t.Errorf("track %+v, want the retag", got)
	}
}

// staleFacts is an Inventory whose facts are not fresh: a Secondary's
// file must be read before MediaLayer replaces it.
type staleFacts map[string]File

func (s staleFacts) Lookup(p string, size int64, mtime time.Time) (File, bool, bool) {
	f, ok := s[p]
	return f, false, ok
}

// A Secondary's file known from facts that are not fresh is read, and
// replaced in the same Sync (rule 15 with Part 3, "Fresh facts").
func TestStaleFileIsReadBeforeItIsReplaced(t *testing.T) {
	w := newWorld(t, "ssd")
	w.write("proton", "a.flac", song("a", "Old"))
	w.sync()
	o := w.obj("ssd", "a.flac")
	old, err := fakeProber{}.Probe(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	old.Fresh = false
	w.s.Secondaries[0].Inventory = staleFacts{"a.flac": old}
	w.write("proton", "a.flac", song("a", "New"))
	w.now = w.now.Add(time.Hour)
	w.s.Settle.Window = -1 // one listing: what is listed is Settled
	pl, res, err := w.s.Sync(context.Background())
	if err != nil || pl.Stopped {
		t.Fatalf("sync: %v %s", err, dump(pl))
	}
	if len(res.Failed) != 0 {
		t.Fatalf("failed: %v", res.Failed)
	}
	if got := w.files("ssd")["a.flac"]; got != song("a", "New") {
		t.Fatalf("ssd has %q, want the retag in one Sync: %s", got, dump(pl))
	}
	if got := w.trash("ssd")["a.flac"]; got != song("a", "Old") {
		t.Errorf("ssd trash has %q, want the old file", got)
	}
}

// What a copy cut short left is listed for the caller to remove: the
// executor's temporary files anywhere, and rclone's partial uploads on
// a Secondary only (on the Primary, another program may be writing).
func TestLeftoversAreListed(t *testing.T) {
	w := newWorld(t, "ssd")
	w.write("proton", "a.flac", song("a", "A"))
	w.sync()
	w.write("ssd", ".medialayer/tmp/abc-1", "half")
	w.write("ssd", "B/b.flac.0a1b2c3d.partial", "half")
	w.write("proton", ".medialayer/tmp/abc-2", "half")
	w.write("proton", "B/c.flac.0a1b2c3d.partial", "half")
	_, in, err := w.s.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The order is the listing's, which can vary.
	if got := slices.Sorted(slices.Values(in.Secondaries[0].Leftovers)); !slices.Equal(got, []string{".medialayer/tmp/abc-1", "B/b.flac.0a1b2c3d.partial"}) {
		t.Errorf("ssd leftovers %q", got)
	}
	if got := in.Primary.Leftovers; !slices.Equal(got, []string{".medialayer/tmp/abc-2"}) {
		t.Errorf("proton leftovers %q", got)
	}
	for _, s := range append([]*Source{in.Primary}, in.Secondaries...) {
		for _, f := range s.Files {
			if f.Path != "a.flac" {
				t.Errorf("%s lists %s as a file", s.ID, f.Path)
			}
		}
	}
}

// Decide plans again from the same listings with the user's answer: a
// rule 1 stop, then "This is correct, continue".
func TestDecideWithTheUsersAnswer(t *testing.T) {
	w := newWorld(t, "ssd")
	for _, p := range []string{"a.flac", "b.flac", "c.flac", "d.flac"} {
		w.write("proton", p, song(p, p))
	}
	w.sync()
	for _, p := range []string{"a.flac", "b.flac", "c.flac"} {
		w.remove("proton", p)
	}
	w.now = w.now.Add(time.Hour)
	w.s.Settle.Window = -1
	pl, in, err := w.s.Plan(context.Background())
	if err != nil || !pl.Stopped {
		t.Fatalf("not stopped: %v %s", err, dump(pl))
	}
	in.ContinueFewer = true
	pl, _, err = w.s.Decide(context.Background(), in)
	if err != nil || pl.Stopped {
		t.Fatalf("still stopped: %v %s", err, dump(pl))
	}
	if n := len(pl.Of(OpRestore)); n != 3 {
		t.Errorf("%d restores, want 3: %s", n, dump(pl))
	}
}
