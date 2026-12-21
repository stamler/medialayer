package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/stamler/medialayer/internal/library"
)

// protonLike is a library folder that behaves as Proton Drive does for
// hashes: it lists none (no SHA-256, and MediaLayer doesn't trust its
// SHA-1), keeps times to the second, and isn't local, so a file is read
// by downloading it. It counts each download by path.
type protonLike struct {
	fs.Fs
	mu    sync.Mutex
	opens map[string]int
	fail  map[string]bool // paths whose next whole read is cut off, as in an outage
}

func newProtonLike(t *testing.T, f fs.Fs) *protonLike {
	return &protonLike{Fs: f, opens: map[string]int{}}
}

func (f *protonLike) Hashes() hash.Set           { return hash.Set(hash.None) }
func (f *protonLike) Precision() time.Duration   { return time.Second }
func (f *protonLike) Features() *fs.Features     { return (&fs.Features{}).Fill(context.Background(), f) }
func (f *protonLike) wrap(o fs.Object) fs.Object { return &protonObject{Object: o, f: f} }

func (f *protonLike) NewObject(ctx context.Context, p string) (fs.Object, error) {
	o, err := f.Fs.NewObject(ctx, p)
	if err != nil {
		return nil, err
	}
	return f.wrap(o), nil
}

func (f *protonLike) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	es, err := f.Fs.List(ctx, dir)
	for i, e := range es {
		if o, ok := e.(fs.Object); ok {
			es[i] = f.wrap(o)
		}
	}
	return es, err
}

func (f *protonLike) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o, err := f.Fs.Put(ctx, in, src, options...)
	if err != nil {
		return nil, err
	}
	return f.wrap(o), nil
}

// downloads are the reads of files under audio/music, by path.
func (f *protonLike) downloads() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for p, n := range f.opens {
		out[p] = n
	}
	return out
}

type protonObject struct {
	fs.Object
	f *protonLike
}

func (o *protonObject) Fs() fs.Info { return o.f }
func (o *protonObject) Hash(context.Context, hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}
func (o *protonObject) ModTime(ctx context.Context) time.Time {
	return o.Object.ModTime(ctx).Truncate(time.Second)
}
func (o *protonObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	whole := true
	for _, opt := range options {
		switch opt.(type) {
		case *fs.RangeOption, *fs.SeekOption:
			whole = false // a header read, as the index reads tags
		}
	}
	if whole {
		o.f.mu.Lock()
		o.f.opens[o.Remote()]++
		cut := o.f.fail[o.Remote()]
		delete(o.f.fail, o.Remote())
		o.f.mu.Unlock()
		if cut {
			return nil, errors.New("502 Bad Gateway")
		}
	}
	return o.Object.Open(ctx, options...)
}

// importHashWorld is a Core with a Proton-like library, an approved
// folder of new albums to import, and the means to restart the app.
type importHashWorld struct {
	t        *testing.T
	c        *Core
	lib, sec string
	inner    fs.Fs
	pf       *protonLike
}

func newImportHashWorld(t *testing.T, albums, tracks int) *importHashWorld {
	t.Helper()
	c, lib, sec := newMirrorCore(t)
	w := &importHashWorld{t: t, c: c, lib: lib, sec: sec}
	c.mu.Lock()
	w.inner = c.fsys
	w.pf = newProtonLike(t, c.fsys)
	c.fsys = w.pf
	c.settleWindow = 1
	c.settings.Secondaries[0].Adopt = adoptApproved
	c.mu.Unlock()
	for a := 1; a <= albums; a++ {
		for i := 1; i <= tracks; i++ {
			write(t, filepath.Join(sec, fmt.Sprintf("alac/New/Album %d/%02d.flac", a, i)),
				encodedFLAC(t, fmt.Sprintf("New%d-%d", a, i), int64(100*a+i), 4096))
		}
	}
	return w
}

// sync runs one Sync, which must succeed.
func (w *importHashWorld) sync() {
	w.t.Helper()
	if err := w.c.sync(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// restart quits the app and opens it again on the same data, as a quit
// that ran its saves.
func (w *importHashWorld) restart() {
	w.t.Helper()
	c := w.c
	c.mu.Lock()
	if err := c.saveSettings(); err != nil {
		w.t.Fatal(err)
	}
	dir, window := c.dataDir, c.settleWindow
	c.mu.Unlock()
	if err := c.Close(); err != nil {
		w.t.Fatal(err)
	}
	c2, err := New(dir)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = c2.Close() })
	c2.mu.Lock()
	c2.fsys, c2.settleWindow = w.pf, window
	c2.mu.Unlock()
	w.c = c2
}

// kill is a crash: the app stops at once, saving nothing. The files the
// Sync before it wrote (its Catalog, the facts store) are put back as
// they were before that Sync; only what is written as it happens (the
// facts journal, the uploads) is left.
func (w *importHashWorld) kill(before map[string][]byte) {
	w.t.Helper()
	for p, b := range before {
		if b == nil {
			_ = os.Remove(p)
			continue
		}
		write(w.t, p, b)
	}
	w.restart()
}

// crashImage is what a crash leaves at this moment: the files a Sync
// saves at its end as they were before it (before), and the facts
// store and its journals as they are now, written as the Sync went.
func (w *importHashWorld) crashImage(before map[string][]byte) map[string][]byte {
	out := map[string][]byte{}
	for p, b := range before {
		out[p] = b
	}
	// The journals first: a save hands them to the store, never back.
	for _, p := range []string{".journal.old", ".journal", ""} {
		p = filepath.Join(w.c.dataDir, factsFile) + p
		b, err := os.ReadFile(p)
		if err != nil {
			b = nil
		}
		out[p] = b
	}
	// settle.json as the Sync last saved it: a crash never reaches the
	// save after Apply.
	p := filepath.Join(w.c.dataDir, settleFile)
	b, err := os.ReadFile(p)
	if err != nil {
		b = nil
	}
	out[p] = b
	return out
}

// crashAfter runs a Sync that the app dies in after n Checks or reads
// of files under prefix, and opens the app again as a crash leaves it.
// It returns the files read whose reads the crash lost.
func (w *importHashWorld) crashAfter(n int, prefix string) []string {
	w.t.Helper()
	before := w.snapshot()
	had := w.pf.downloads()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var image map[string][]byte
	recorded := map[string]bool{} // reads kept before the crash
	seen := 0
	w.c.mu.Lock()
	w.c.onRead = func(p string) {
		mu.Lock()
		defer mu.Unlock()
		if image != nil {
			return
		}
		recorded[p] = true
		if strings.HasPrefix(p, prefix) {
			if seen++; seen == n {
				image = w.crashImage(before)
				cancel()
			}
		}
	}
	w.c.mu.Unlock()
	_ = w.c.sync(ctx)
	mu.Lock()
	img := image
	mu.Unlock()
	if img == nil {
		w.t.Fatalf("the Sync ended before %d reads under %s: no crash", n, prefix)
	}
	lost := w.lost(had, recorded)
	w.kill(img)
	return lost
}

// lost are the files downloaded since had whose read the crash lost:
// not recorded before it.
func (w *importHashWorld) lost(had map[string]int, recorded map[string]bool) []string {
	var out []string
	for p, n := range w.pf.downloads() {
		if n > had[p] && !recorded[p] {
			out = append(out, p)
		}
	}
	return out
}

// snapshot keeps the files a Sync saves at its end.
func (w *importHashWorld) snapshot() map[string][]byte {
	out := map[string][]byte{}
	for _, p := range []string{filepath.Join(w.c.dataDir, factsFile), w.c.catalogPath(),
		filepath.Join(w.lib, ".medialayer", catalogFile)} {
		b, err := os.ReadFile(p)
		if err != nil {
			b = nil
		}
		out[p] = b
	}
	return out
}

// imported are the Library paths of the folder's albums on the Primary.
func (w *importHashWorld) imported() []string {
	var out []string
	_ = filepath.Walk(filepath.Join(w.lib, "audio/music/New"), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			rel, _ := filepath.Rel(w.lib, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// expectHashed checks that every imported file has both hashes in the
// index, and was downloaded at most once: for the Check after its upload.
// A file a crash cut off as it was read (unrecorded) may be read once
// more for each such crash: the app died before it kept what it read.
func (w *importHashWorld) expectHashed(want int, unrecorded ...string) {
	w.t.Helper()
	got := w.imported()
	if len(got) != want {
		w.t.Fatalf("%d files imported, want %d: %v", len(got), want, got)
	}
	todo, err := w.c.currentDB().FilesToHash(hashFormats...)
	if err != nil {
		w.t.Fatal(err)
	}
	missing := map[string]bool{}
	for _, f := range todo {
		missing[f.Path] = true
		if f.NeedAudio || f.NeedFile {
			for _, p := range got {
				if p == f.Path {
					w.t.Errorf("%s lacks a hash in the index (audio %v, file %v)", f.Path, f.NeedAudio, f.NeedFile)
				}
			}
		}
	}
	rows, err := w.c.currentDB().KnownFiles()
	if err != nil {
		w.t.Fatal(err)
	}
	for _, p := range got {
		if _, ok := rows[p]; !ok {
			w.t.Errorf("%s has no row in the index", p)
		}
	}
	for p, n := range w.pf.downloads() {
		max := 1
		for _, u := range unrecorded {
			if u == p {
				max++
			}
		}
		if n > max && strings.HasPrefix(p, "audio/music/New/") {
			w.t.Errorf("%s downloaded %d times, want once (its Check)", p, n)
		}
	}
}

// Every way an imported file gets its hashes into the index, on a
// library that lists none (Proton): each ends with both hashes for every
// file, and no file downloaded again after its Check.
func TestImportedFilesGetBothHashes(t *testing.T) {
	setBatch := func(n int) func() {
		was := importBatch
		importBatch = n
		return func() { importBatch = was }
	}

	t.Run("one batch, sync to the end", func(t *testing.T) {
		w := newImportHashWorld(t, 2, 3)
		w.sync() // settles the new files
		w.sync() // imports them
		w.sync() // the index pass that lists the uploads
		w.expectHashed(6)
	})

	t.Run("batches, each sync goes on", func(t *testing.T) {
		defer setBatch(2)()
		w := newImportHashWorld(t, 2, 3)
		for range 5 {
			w.sync()
		}
		w.expectHashed(6)
	})

	t.Run("quit and reopen after the uploads", func(t *testing.T) {
		w := newImportHashWorld(t, 2, 3)
		w.sync()
		w.sync()
		w.restart() // the hashes kept in memory are gone
		w.sync()
		w.sync()
		w.expectHashed(6)
	})

	t.Run("crash part way through the uploads", func(t *testing.T) {
		w := newImportHashWorld(t, 2, 3)
		w.sync() // settles the new files
		lost := w.crashAfter(4, "audio/music/New/")
		for range 3 {
			w.sync()
		}
		w.expectHashed(6, lost...)
	})

	t.Run("crash, then the sync that reads its uploads crashes too", func(t *testing.T) {
		was := factsSaveEvery
		factsSaveEvery = 1 // the store saved during the Sync, journal handed over
		defer func() { factsSaveEvery = was }()
		w := newImportHashWorld(t, 2, 3)
		w.sync()
		lost := w.crashAfter(3, "audio/music/New/")
		w.sync() // its uploads are new on the Primary: they settle first
		lost = append(lost, w.crashAfter(3, "audio/music/New/")...)
		w.restart() // a quit that saves
		w.sync()
		w.sync()
		w.expectHashed(6, lost...)
	})

	t.Run("an outage cuts off a Check, which is tried again", func(t *testing.T) {
		was := library.TransferRetries
		library.TransferRetries = []time.Duration{time.Millisecond}
		defer func() { library.TransferRetries = was }()
		w := newImportHashWorld(t, 1, 3)
		w.pf.mu.Lock()
		w.pf.fail = map[string]bool{"audio/music/New/Album 1/02.flac": true}
		w.pf.mu.Unlock()
		for range 3 {
			w.sync()
		}
		// The cut-off read counts as a download; the retry is the Check.
		w.expectHashed(3, "audio/music/New/Album 1/02.flac")
	})

	t.Run("an album the user puts straight into the Library", func(t *testing.T) {
		w := newImportHashWorld(t, 0, 0)
		w.sync() // the run's first index pass (storeFacts) is over
		for i := 1; i <= 3; i++ {
			write(t, filepath.Join(w.lib, fmt.Sprintf("audio/music/New/Album 1/%02d.flac", i)),
				encodedFLAC(t, fmt.Sprintf("Own-%d", i), int64(i), 4096))
		}
		for range 3 {
			w.sync()
		}
		// The Sync reads each new file once, and the index takes that
		// read's hashes. Each is downloaded once more as it is copied to
		// the Secondary.
		w.expectHashed(3, w.imported()...)
	})

	t.Run("a song the user renames outside MediaLayer", func(t *testing.T) {
		w := newImportHashWorld(t, 1, 3)
		w.sync()
		w.sync()
		w.restart()
		// The user renames a song on the Primary, outside MediaLayer.
		from := filepath.Join(w.lib, "audio/music/New/Album 1/01.flac")
		if err := os.Rename(from, filepath.Join(w.lib, "audio/music/New/Album 1/01 Renamed.flac")); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			w.sync()
		}
		// Proton lists no hash, and the name changed: MediaLayer reads the
		// renamed file once to know it is the same song.
		w.expectHashed(3, "audio/music/New/Album 1/01 Renamed.flac")
		if n := w.pf.downloads()["audio/music/New/Album 1/01 Renamed.flac"]; n != 1 {
			t.Errorf("the renamed song was read %d times, want once", n)
		}
	})
}

// A journal line a crash cut short loses only itself: the records
// written after it, by the next run, are kept.
func TestFactsJournalSurvivesALineCutShort(t *testing.T) {
	p := filepath.Join(t.TempDir(), factsFile)
	st := openFacts(p)
	f := library.File{Path: "audio/music/A/01.flac", Size: 10, ModTime: time.Unix(100, 0)}
	f.Hashes.SHA256 = strings.Repeat("a", 64)
	st.record("lib", f)
	st.mu.Lock()
	st.closeJournalLocked()
	st.mu.Unlock()
	j, err := os.OpenFile(st.journalPath(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = j.WriteString(`{"k":"lib\u0000audio/mus`) // the crash
	_ = j.Close()

	st = openFacts(p)
	g := f
	g.Path = "audio/music/A/02.flac"
	st.record("lib", g)
	st.mu.Lock()
	st.closeJournalLocked()
	st.mu.Unlock()

	st = openFacts(p)
	for _, x := range []library.File{f, g} {
		if _, ok := st.m[factKey("lib", x.Path, x.Size, x.ModTime)]; !ok {
			t.Errorf("%s lost from the journal", x.Path)
		}
	}
}

// Hashes a Check read follow the file when MediaLayer moves it on the
// Primary before the index lists it.
func TestCheckedHashesFollowAMove(t *testing.T) {
	c := &Core{}
	f := library.File{Path: "audio/music/A/01.flac", Size: 10, ModTime: time.UnixMilli(1500)}
	f.Hashes.SHA256 = strings.Repeat("ab", 32)
	c.rememberChecked(f)
	c.movedChecked(f.Path, "audio/music/A/01 b.flac")
	if _, ok := c.checked[f.Path]; ok {
		t.Error("still kept at the old path")
	}
	if _, ok := c.checked["audio/music/A/01 b.flac"]; !ok {
		t.Error("not kept at the new path")
	}
}

func TestSameMilliMatchesTheIndex(t *testing.T) {
	for _, c := range []struct {
		a, b int64
		want bool
	}{
		{1500, 1500, true},
		{1000, 1500, true}, // a cloud that keeps seconds
		{1500, 1000, true},
		{1500, 1501, false},
		{1000, 2000, false},
		{2000, 1001, true},
	} {
		if got := sameMilli(c.a, c.b); got != c.want {
			t.Errorf("sameMilli(%d, %d) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
