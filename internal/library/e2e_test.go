package library

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
)

// End-to-end tests: real folders, the rclone local backend, and fake
// media files. A fake audio file holds "FAKEAUDIO <audio>" and then its
// tags: its Audio Hash is that of <audio>, so a retag keeps it. A file
// holding "BROKEN" does not decode.

type fakeProber struct{}

func (fakeProber) Probe(ctx context.Context, o fs.Object) (File, error) {
	rc, err := o.Open(ctx)
	if err != nil {
		return File{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return File{}, err
	}
	s256, s1, m5 := sha256.Sum256(b), sha1.Sum(b), md5.Sum(b)
	f := File{Path: o.Remote(), Size: o.Size(), Hashes: Hashes{SHA256: hex.EncodeToString(s256[:]),
		SHA1: hex.EncodeToString(s1[:]), MD5: hex.EncodeToString(m5[:])}, Decodes: Yes, Fresh: true}
	if AudioName(o.Remote()) {
		first, rest, _ := strings.Cut(string(b), "\n")
		audio, ok := strings.CutPrefix(first, "FAKEAUDIO ")
		if !ok || strings.Contains(string(b), "BROKEN") {
			f.Decodes = No
			return f, nil
		}
		a := sha256.Sum256([]byte(audio))
		f.AudioHash = hex.EncodeToString(a[:])
		f.Format = formatOf(o.Remote())
		f.Tags = map[string]string{}
		for _, l := range strings.Split(rest, "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				f.Tags[k] = v
			}
		}
	}
	return f, nil
}

// song is a fake audio file's bytes.
func song(audio, title string) string { return "FAKEAUDIO " + audio + "\ntitle=" + title + "\n" }

type world struct {
	t     *testing.T
	dirs  map[string]string
	now   time.Time
	s     *Syncer
	trace []string
}

func newWorld(t *testing.T, secondaries ...string) *world {
	w := &world{t: t, dirs: map[string]string{}, now: t0}
	w.dirs["proton"] = t.TempDir()
	w.write("proton", ".medialayer/repo.json", `{"library_id":"LIB"}`)
	w.s = &Syncer{Catalog: NewCatalog("LIB"), Prober: fakeProber{}, Settle: &Settle{}, Device: "Mac 1", Writer: true,
		Now: func() time.Time { return w.now }}
	w.s.Primary = w.config("proton", ProtonRules, 5)
	for i, id := range secondaries {
		w.dirs[id] = t.TempDir()
		sc := w.config(id, PosixRules, i+1)
		sc.FirstSync = true // until the first Sync marks it (rule 2)
		w.s.Secondaries = append(w.s.Secondaries, sc)
	}
	return w
}

func (w *world) config(id string, r PathRules, rank int) SourceConfig {
	f, err := fs.NewFs(context.Background(), w.dirs[id])
	if err != nil {
		w.t.Fatal(err)
	}
	// The planner keys these folders as on Linux; the Primary keeps
	// Proton's rule of no case.
	return SourceConfig{ID: id, Fs: f, Rules: r, Writable: true, Rank: rank, ClockOK: true}
}

func (w *world) write(src, p, content string) {
	w.t.Helper()
	full := filepath.Join(w.dirs[src], filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
	old := w.now.Add(-time.Hour)
	_ = os.Chtimes(full, old, old)
}

func (w *world) remove(src, p string) {
	w.t.Helper()
	if err := os.Remove(filepath.Join(w.dirs[src], filepath.FromSlash(p))); err != nil {
		w.t.Fatal(err)
	}
}

// files are a Source's files outside .medialayer, with their contents.
func (w *world) files(src string) map[string]string {
	out := map[string]string{}
	root := w.dirs[src]
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if Ignored(rel) {
			return nil
		}
		b, _ := os.ReadFile(p)
		out[rel] = string(b)
		return nil
	})
	return out
}

// trash are the Relative Paths and contents in a Source's Trash.
func (w *world) trash(src string) map[string]string {
	out := map[string]string{}
	root := filepath.Join(w.dirs[src], ".medialayer", "trash")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(filepath.Join(w.dirs[src]), p)
		_, r, ok := ParseTrashPath(filepath.ToSlash(rel))
		if ok {
			b, _ := os.ReadFile(p)
			out[r] = string(b)
		}
		return nil
	})
	return out
}

// sync runs Syncs until nothing waits on a file to settle: a listing,
// then one more 2 minutes later.
func (w *world) sync() *Plan {
	w.t.Helper()
	var last *Plan
	for i := 0; i < 4; i++ {
		pl, res, err := w.s.Sync(context.Background())
		if err != nil {
			w.t.Fatalf("sync: %v", err)
		}
		if pl.Stopped {
			return pl
		}
		for id, e := range res.Failed {
			w.t.Errorf("%s failed: %v", id, e)
		}
		w.s.Catalog = pl.Catalog
		for i, sc := range w.s.Secondaries {
			if _, err := os.Stat(filepath.Join(w.dirs[sc.ID], ".medialayer", "repo.json")); err == nil {
				w.s.Secondaries[i].FirstSync = false
			}
		}
		for _, a := range pl.Actions {
			if a.Op != OpWait && a.Op != OpNeedFacts && a.Op != OpCheck {
				w.trace = append(w.trace, a.String())
			}
		}
		last = pl
		waits := 0
		for _, a := range pl.Actions {
			if a.Op == OpWait && a.Rule == 3 {
				waits++
			}
		}
		// Each round is 3 minutes later.
		w.now = w.now.Add(3 * time.Minute)
		if waits == 0 && i > 0 && len(pl.Of(OpCopy))+len(pl.Of(OpMove))+len(pl.Of(OpImport))+len(pl.Of(OpTrash))+
			len(pl.Of(OpRestore)) == 0 {
			break
		}
	}
	return last
}

func expectFiles(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	var g, wn []string
	for k, v := range got {
		g = append(g, k+"="+strings.ReplaceAll(v, "\n", "|"))
	}
	for k, v := range want {
		wn = append(wn, k+"="+strings.ReplaceAll(v, "\n", "|"))
	}
	sort.Strings(g)
	sort.Strings(wn)
	if strings.Join(g, "\n") != strings.Join(wn, "\n") {
		t.Errorf("files:\n  got  %s\n  want %s", strings.Join(g, "\n       "), strings.Join(wn, "\n       "))
	}
}

// S3, then S11, S13, S57 and S18 on real folders: a full SSD imported
// into an empty Primary; a retag in MediaLayer reaching the copies; a
// retag on a Secondary undone; a renamed folder moved back; a file
// deleted outside MediaLayer restored.
func TestEndToEndImportRetagAndRepair(t *testing.T) {
	w := newWorld(t, "ssd", "server")
	blue1, blue2, cover := song("blue1", "Song"), song("blue2", "Rain"), "JPEG cover"
	w.write("ssd", "Blue/01 Song.flac", blue1)
	w.write("ssd", "Blue/02 Rain.flac", blue2)
	w.write("ssd", "Blue/cover.jpg", cover)
	w.sync()
	lib := map[string]string{"Blue/01 Song.flac": blue1, "Blue/02 Rain.flac": blue2, "Blue/cover.jpg": cover}
	expectFiles(t, w.files("proton"), lib)
	expectFiles(t, w.files("ssd"), lib)
	expectFiles(t, w.files("server"), lib)
	for _, tr := range w.s.Catalog.Tracks {
		if !tr.Verified {
			t.Errorf("%s did not pass the Check", tr.Path)
		}
	}
	id := w.s.Catalog.ByPath("Blue/01 Song.flac").FileID

	// S11: a retag in MediaLayer: the file on the Primary and the
	// Catalog change together; the Sync replaces the copies, and their
	// old files go to the Trash.
	retag := song("blue1", "Song (Remastered)")
	w.write("proton", "Blue/01 Song.flac", retag)
	tr := w.s.Catalog.Tracks[id]
	f, _ := fakeProber{}.Probe(context.Background(), w.obj("proton", "Blue/01 Song.flac"))
	tr.setVersion(f.version())
	w.sync()
	lib["Blue/01 Song.flac"] = retag
	expectFiles(t, w.files("ssd"), lib)
	expectFiles(t, w.files("server"), lib)
	if w.trash("ssd")["Blue/01 Song.flac"] != blue1 {
		t.Errorf("ssd trash %v", w.trash("ssd"))
	}

	// S13: retagged on the Server: replaced with the Library file.
	w.write("server", "Blue/02 Rain.flac", song("blue2", "Rain (my tags)"))
	// S57: a renamed folder on the SSD.
	for p := range lib {
		b, _ := os.ReadFile(filepath.Join(w.dirs["ssd"], filepath.FromSlash(p)))
		w.write("ssd", strings.Replace(p, "Blue/", "Joni Mitchell - Blue/", 1), string(b))
		w.remove("ssd", p)
	}
	w.sync()
	expectFiles(t, w.files("ssd"), lib)
	expectFiles(t, w.files("server"), lib)
	if w.trash("server")["Blue/02 Rain.flac"] != song("blue2", "Rain (my tags)") {
		t.Errorf("server trash %v", w.trash("server"))
	}
	if len(w.s.Catalog.Tracks) != 3 {
		t.Errorf("tracks %d", len(w.s.Catalog.Tracks))
	}

	// S18: deleted in the Proton web app: restored.
	w.remove("proton", "Blue/02 Rain.flac")
	w.sync()
	expectFiles(t, w.files("proton"), lib)
}

func (w *world) obj(src, p string) fs.Object {
	f, _ := fs.NewFs(context.Background(), w.dirs[src])
	o, err := f.NewObject(context.Background(), p)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

// S62, S16, S63: Delete, a Secondary offline, Restore from Trash: the
// copies come out of the Trashes, and the track keeps its file id.
func TestEndToEndDeleteAndRestore(t *testing.T) {
	w := newWorld(t, "ssd", "server")
	live := song("live1", "Intro")
	w.write("proton", "Live/01 Intro.flac", live)
	w.write("proton", "Blue/01.flac", song("b", "b"))
	w.sync()
	expectFiles(t, w.files("ssd"), w.files("proton"))
	id := w.s.Catalog.ByPath("Live/01 Intro.flac").FileID

	acts, err := Delete(w.s.Catalog, "proton", []string{id}, w.now, "Mac 1")
	if err != nil {
		t.Fatal(err)
	}
	env := Env{Fs: map[string]fs.Fs{"proton": w.s.Primary.Fs}, Prober: fakeProber{}, Now: func() time.Time { return w.now }}
	if _, err := Apply(context.Background(), env, &Plan{Actions: acts, Catalog: w.s.Catalog}, "proton"); err != nil {
		t.Fatal(err)
	}
	ssd := w.s.Secondaries[0]
	w.s.Secondaries[0].Fs = nil // offline
	w.sync()
	if _, ok := w.files("server")["Live/01 Intro.flac"]; ok {
		t.Error("the server's copy is still there")
	}
	if w.trash("server")["Live/01 Intro.flac"] != live || w.trash("proton")["Live/01 Intro.flac"] != live {
		t.Errorf("trashes: %v %v", w.trash("proton"), w.trash("server"))
	}
	// The SSD comes back: its copy is a Deleted File.
	w.now = w.now.Add(10 * 24 * time.Hour)
	w.s.Secondaries[0] = ssd
	w.sync()
	if _, ok := w.files("ssd")["Live/01 Intro.flac"]; ok || w.trash("ssd")["Live/01 Intro.flac"] != live {
		t.Errorf("ssd: %v trash %v", w.files("ssd"), w.trash("ssd"))
	}
	// Restore from Trash.
	w.trace = nil
	pl, in, err := w.s.Plan(context.Background())
	if err != nil || pl.Stopped {
		t.Fatal(err)
	}
	view := TrashView(true, w.s.Catalog, append([]*Source{in.Primary}, in.Secondaries...), w.now)
	if len(view) != 1 || view[0].DaysLeft != 30 {
		t.Fatalf("trash view %+v", view)
	}
	acts, err = RestoreFromTrash(w.s.Catalog, in.Primary, in.Secondaries, []int64{view[0].Entry.ID}, w.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(context.Background(), env, &Plan{Actions: acts, Catalog: w.s.Catalog}, "proton"); err != nil {
		t.Fatal(err)
	}
	pl = w.sync()
	for _, src := range []string{"proton", "ssd", "server"} {
		if w.files(src)["Live/01 Intro.flac"] != live {
			t.Errorf("%s: not restored", src)
		}
	}
	if w.s.Catalog.ByPath("Live/01 Intro.flac").FileID != id {
		t.Error("a new file id")
	}
	copied := false
	for _, l := range w.trace {
		if strings.Contains(l, "copy ssd:Live") || strings.Contains(l, "copy server:Live") {
			copied = true
		}
	}
	if copied {
		t.Errorf("data went over the network for a restore: %v", w.trace)
	}
}

// S20 on real folders: an emptied Primary stops the Sync; nothing on any
// Source changes.
func TestEndToEndEmptiedPrimaryStops(t *testing.T) {
	w := newWorld(t, "ssd")
	for _, p := range []string{"a.flac", "b.flac", "c.flac", "d.flac"} {
		w.write("proton", p, song(p, p))
	}
	w.sync()
	for _, p := range []string{"a.flac", "b.flac", "c.flac", "d.flac"} {
		w.remove("proton", p)
	}
	before := w.files("ssd")
	pl := w.sync()
	if !pl.Stopped {
		t.Fatalf("not stopped: %s", dump(pl))
	}
	expectFiles(t, w.files("ssd"), before)
	if len(w.files("proton")) != 0 {
		t.Error("the Primary changed")
	}
}

// Swapped files on a Secondary, and a different recording at a Library
// Path: moved, imported, nothing lost and nothing copied that is there.
func TestEndToEndSwapAndDifferentRecording(t *testing.T) {
	w := newWorld(t, "server")
	a, b := song("a", "A"), song("b", "B")
	w.write("proton", "A.flac", a)
	w.write("proton", "B.flac", b)
	w.sync()
	w.trace = nil
	w.write("server", "A.flac", b)
	w.write("server", "B.flac", a)
	other := song("other rip", "A")
	w.write("server", "C/A.flac", other)
	w.write("proton", "C/A.flac", song("c", "C"))
	w.sync()
	want := map[string]string{"A.flac": a, "B.flac": b, "C/A.flac": song("c", "C"), "C/A (2).flac": other}
	expectFiles(t, w.files("proton"), want)
	expectFiles(t, w.files("server"), want)
	for _, l := range w.trace {
		if strings.Contains(l, "copy server:A.flac") || strings.Contains(l, "copy server:B.flac") {
			t.Errorf("copied a swapped file: %s", l)
		}
	}
}

// Reading tells how far the reading of files for their facts is.
func TestReadingReportsProgress(t *testing.T) {
	w := newWorld(t)
	for _, n := range []string{"a", "b", "c"} {
		w.write("proton", "Artist/Album/"+n+".flac", song(n, n))
	}
	var got []string
	w.s.Reading = func(done, total int, p string) { got = append(got, fmt.Sprintf("%d/%d %s", done, total, path.Base(p))) }
	w.sync()
	if len(got) < 3 || !strings.HasPrefix(got[0], "0/") {
		t.Fatalf("reading = %v", got)
	}
	for _, g := range got {
		var d, n int
		if _, err := fmt.Sscanf(g, "%d/%d", &d, &n); err != nil || d >= n {
			t.Errorf("reading %q", g)
		}
	}
}

// slowProber counts how many reads run at once.
type slowProber struct {
	mu        sync.Mutex
	now, most int
}

func (p *slowProber) Probe(ctx context.Context, o fs.Object) (File, error) {
	p.mu.Lock()
	p.now++
	p.most = max(p.most, p.now)
	p.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	defer func() { p.mu.Lock(); p.now--; p.mu.Unlock() }()
	return fakeProber{}.Probe(ctx, o)
}

// Files are read as many at once as rclone's --transfers, and each one's
// facts reach the plan.
func TestReadingRunsInParallel(t *testing.T) {
	w := newWorld(t, "ssd")
	for i := range 12 {
		n := fmt.Sprintf("%02d", i)
		w.write("proton", "Artist/Album/"+n+".flac", song(n, n))
	}
	p := &slowProber{}
	w.s.Prober = p
	w.sync()
	if want := max(fs.GetConfig(context.Background()).Transfers, 1); p.most < 2 || p.most > want {
		t.Errorf("at most %d reads at once, want 2 to %d", p.most, want)
	}
	expectFiles(t, w.files("ssd"), w.files("proton"))
}

// openedFs is a folder whose objects report another modification time
// once opened, as Proton Drive's do (they take it from the file's own
// attributes then).
type openedFs struct{ fs.Fs }

func (f openedFs) NewObject(ctx context.Context, p string) (fs.Object, error) {
	o, err := f.Fs.NewObject(ctx, p)
	if err != nil {
		return nil, err
	}
	return &openedObject{Object: o}, nil
}

type openedObject struct {
	fs.Object
	opened bool
}

func (o *openedObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	o.opened = true
	return o.Object.Open(ctx, options...)
}

func (o *openedObject) ModTime(ctx context.Context) time.Time {
	if o.opened {
		return o.Object.ModTime(ctx).Add(time.Hour)
	}
	return o.Object.ModTime(ctx)
}

// countingProber counts reads.
type countingProber struct {
	mu sync.Mutex
	n  int
}

func (p *countingProber) Probe(ctx context.Context, o fs.Object) (File, error) {
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
	return fakeProber{}.Probe(ctx, o)
}

// What was read of a file is kept for the file as listed: a later
// listing finds it even where opening the file changed what it reports.
func TestFactsKeyedByTheListing(t *testing.T) {
	w := newWorld(t)
	for _, n := range []string{"a", "b", "c"} {
		w.write("proton", "Artist/Album/"+n+".flac", song(n, n))
	}
	w.s.Primary.Fs = openedFs{w.s.Primary.Fs}
	kept := map[string]File{}
	w.s.Probed = func(src string, f File) { kept[f.Path] = f }
	w.s.Primary.Inventory = factsMap(kept)
	p := &countingProber{}
	w.s.Prober = p
	w.sync()
	if p.n == 0 {
		t.Fatal("nothing was read")
	}
	p.n = 0
	if _, _, err := w.s.Plan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.n != 0 {
		t.Errorf("%d files read again", p.n)
	}
}

// factsMap is an Inventory of what Probed was told.
type factsMap map[string]File

func (m factsMap) Lookup(p string, size int64, mt time.Time) (File, bool, bool) {
	f, ok := m[p]
	if !ok || f.Size != size || !f.ModTime.Equal(mt) {
		return File{}, false, false
	}
	return f, false, true
}

// A file MediaLayer copied or moved to a Secondary is Settled at once:
// the Sync right after it doesn't wait 2 minutes to see it unchanged
// (Env.Settle). One changed since still waits.
func TestEndToEndOwnWritesAreSettled(t *testing.T) {
	w := newWorld(t, "ssd")
	one, two := song("one", "One"), song("two", "Two")
	w.write("proton", "Blue/01 One.flac", one)
	w.sync()
	// On the Primary: a folder renamed and a song added.
	w.write("proton", "Blue (2002)/01 One.flac", one)
	w.remove("proton", "Blue/01 One.flac")
	w.write("proton", "Blue (2002)/02 Two.flac", two)
	var did *Plan
	for i := 0; i < 4 && did == nil; i++ {
		w.now = w.now.Add(3 * time.Minute)
		pl, _, err := w.s.Sync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		w.s.Catalog = pl.Catalog
		if len(pl.Of(OpCopy))+len(pl.Of(OpMove)) > 0 {
			did = pl
		}
	}
	if did == nil || len(did.Of(OpCopy)) != 1 || len(did.Of(OpMove)) != 1 {
		t.Fatalf("no Sync copied one file and moved one: %v", did)
	}
	expectFiles(t, w.files("ssd"), map[string]string{"Blue (2002)/01 One.flac": one, "Blue (2002)/02 Two.flac": two})

	waits := func(pl *Plan) []string {
		var out []string
		for _, a := range pl.Actions {
			if a.Op == OpWait && a.Rule == 3 && a.Source == "ssd" {
				out = append(out, a.Path)
			}
		}
		return out
	}
	// The next Sync, at once: nothing waits, and the SSD is synced.
	pl, _, err := w.s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w.s.Catalog = pl.Catalog
	if got := waits(pl); len(got) > 0 || pl.States["ssd"] != StateSynced {
		t.Errorf("after its own writes the SSD waits on %v, state %s", got, pl.States["ssd"])
	}

	// Changed on the SSD since: it waits as any file.
	w.write("ssd", "Blue (2002)/02 Two.flac", song("two", "Two (my tags)"))
	pl, _, err = w.s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := waits(pl); len(got) != 1 || got[0] != "Blue (2002)/02 Two.flac" {
		t.Errorf("a file changed since waits on %v, want the changed one", got)
	}
}
