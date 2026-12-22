package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// cutFs is a source whose files can be read up to byte cut only: then
// each read calls end.
type cutFs struct {
	fs.Fs
	cut int64
	end func() error
}

type cutObject struct {
	fs.Object
	f cutFs
}

func (f cutFs) NewObject(ctx context.Context, p string) (fs.Object, error) {
	o, err := f.Fs.NewObject(ctx, p)
	if err != nil {
		return nil, err
	}
	return &cutObject{o, f}, nil
}

func (o *cutObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	rc, err := o.Object.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	left := o.f.cut
	for _, opt := range options {
		if r, ok := opt.(*fs.RangeOption); ok {
			left -= r.Start
		}
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(rc, max(left, 0)), endReader{o.f.end}), rc}, nil
}

type endReader struct{ end func() error }

func (r endReader) Read([]byte) (int, error) { return 0, r.end() }

// sourcesCore is a synced library whose secondary's copy of one track is
// marked with 's', to tell which source a stream read.
func sourcesCore(t *testing.T) (c *Core, id string, primary, marked []byte) {
	t.Helper()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	rel := "audio/music/A/Album/01.flac"
	if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, rel).Scan(&id); err != nil {
		t.Fatal(err)
	}
	primary, err := os.ReadFile(filepath.Join(lib, rel))
	if err != nil {
		t.Fatal(err)
	}
	marked = bytes.Repeat([]byte{'s'}, len(primary))
	write(t, filepath.Join(sec, rel), marked)
	return c, id, primary, marked
}

// prefer has reads try a source first, as if it were much the fastest.
func prefer(c *Core, id string) {
	c.mu.Lock()
	all := append([]readSource{c.primaryLocked()}, c.secondariesLocked()...)
	c.mu.Unlock()
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	for _, s := range all {
		c.stream.speeds[s.ID] = speed{latency: time.Second, rate: 1e6}
	}
	c.stream.speeds[id] = speed{latency: time.Millisecond, rate: 1e9}
}

func primaryIDOf(c *Core) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.primaryID()
}

func getTrack(t *testing.T, c *Core, id string) []byte {
	t.Helper()
	return getTrackAs(t, c, id, "flac")
}

func getTrackAs(t *testing.T, c *Core, id, ext string) []byte {
	t.Helper()
	resp, err := http.Get(c.Status().StreamBase + id + "." + ext)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("status %d, %v", resp.StatusCode, err)
	}
	return b
}

// A source that fails, ends early or stops answering in the middle of a
// track is left for the next one, at the same byte.
func TestStreamCarriesOnFromNextSource(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	const cut = 40_000
	ends := map[string]func() error{
		"fails":      func() error { return errors.New("device not configured") },
		"ends early": func() error { return io.EOF },
		"hangs":      func() error { <-hang; return io.EOF },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			c, id, primary, marked := sourcesCore(t)
			c.stream.stallAfter = 100 * time.Millisecond
			pid := primaryIDOf(c)
			prefer(c, "sec1")
			src := c.settings.Secondaries[0]
			f, err := c.openJobSource(context.Background(), src)
			if err != nil {
				t.Fatal(err)
			}
			c.stream.mu.Lock()
			c.stream.srcFs[fsKey(src)] = cutFs{f, cut, end}
			c.stream.mu.Unlock()
			got := getTrack(t, c, id)
			if want := append(bytes.Clone(marked[:cut]), primary[cut:]...); !bytes.Equal(got, want) {
				t.Errorf("read %d bytes: not the secondary's first %d, then the primary's", len(got), cut)
			}
			if p := mirrorOf(t, c, pid).Playing; len(p) != 1 || p[0] != id {
				t.Errorf("primary playing %v, want the track", p)
			}
			if p := mirrorOf(t, c, "sec1").Playing; len(p) != 0 {
				t.Errorf("secondary still playing %v", p)
			}

			// And from the primary to a secondary, when that comes first.
			prefer(c, pid)
			c.stream.forgetAll()
			c.stream.mu.Lock()
			clear(c.stream.down)
			c.stream.mu.Unlock()
			lib, err := c.libraryFs(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			c.fsys = cutFs{lib, cut, end}
			c.mu.Unlock()
			got = getTrack(t, c, id)
			if want := append(bytes.Clone(primary[:cut]), marked[cut:]...); !bytes.Equal(got, want) {
				t.Errorf("read %d bytes: not the primary's first %d, then the secondary's", len(got), cut)
			}
		})
	}
}

// So is one that fails while its file is decoded: the samples are those
// of a whole read.
func TestDecodedStreamCarriesOn(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	rel := "audio/music/L/Long/01.flac"
	file := longFLAC(t, "Long", 1, 4096, 10*44100)
	write(t, filepath.Join(lib, rel), file)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, rel).Scan(&id); err != nil {
		t.Fatal(err)
	}
	whole := getTrackAs(t, c, id, "wav")
	prefer(c, "sec1")
	c.stream.forgetAll()
	src := c.settings.Secondaries[0]
	f, err := c.openJobSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	c.stream.srcFs[fsKey(src)] = cutFs{f, int64(len(file)) / 2, func() error { failed = true; return errors.New("gone") }}
	if got := getTrackAs(t, c, id, "wav"); !bytes.Equal(got, whole) || !failed {
		t.Errorf("decoded %d bytes (source failed: %v), want the same %d", len(got), failed, len(whole))
	}

	// Once an open moved on, the next ones don't try the bad source again.
	c.stream.forgetAll()
	clear(c.stream.down)
	tries := 0
	c.stream.srcFs[fsKey(src)] = cutFs{f, 0, func() error { tries++; return errors.New("gone") }}
	e, _, err := c.stream.object(ctx, id)
	if err != nil || e.src.ID != "sec1" {
		t.Fatalf("reads from %s (%v), want sec1", e.src.ID, err)
	}
	fetch := objectFetch(ctx, c.stream.following(id, e))
	for off := range int64(5) {
		if b, err := fetch(off*1000, 100); err != nil || !bytes.Equal(b, file[off*1000:off*1000+100]) {
			t.Fatalf("fetch %d: %v", off, err)
		}
	}
	if tries != 1 {
		t.Errorf("the failed source was tried %d times, want once", tries)
	}
}

// A primary that doesn't answer a lookup is passed over, as a secondary is.
func TestLookupLeavesAStalledPrimary(t *testing.T) {
	c, id, _, marked := sourcesCore(t)
	c.stream.stallAfter = 50 * time.Millisecond
	prefer(c, primaryIDOf(c))
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	c.mu.Lock()
	c.fsys = newObjectFs{c.fsys, func(string) { <-hang }}
	c.mu.Unlock()
	for range 2 {
		if b := getTrack(t, c, id); !bytes.Equal(b, marked) {
			t.Error("not read from the secondary")
		}
	}
}

// A stop moves a stream off a source that a read is waiting on.
func TestStopDuringARead(t *testing.T) {
	c, id, primary, marked := sourcesCore(t)
	prefer(c, "sec1")
	ctx := context.Background()
	src := c.settings.Secondaries[0]
	f, err := c.openJobSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	hang, waiting := make(chan struct{}), make(chan struct{}, 1)
	t.Cleanup(func() { close(hang) })
	c.stream.srcFs[fsKey(src)] = cutFs{f, 1000, func() error { waiting <- struct{}{}; <-hang; return io.EOF }}
	e, _, err := c.stream.object(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.stream.openReader(ctx, id, e, 0, e.o.Size()-1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); done <- b }()
	<-waiting
	start := time.Now()
	if err := c.SetStopped("sec1", true); err != nil {
		t.Fatal(err)
	}
	b := <-done
	if d := time.Since(start); d > time.Second || !bytes.Equal(b, append(bytes.Clone(marked[:1000]), primary[1000:]...)) {
		t.Errorf("%d bytes after %v, want the primary's rest at once", len(b), d)
	}
}

// A source stopped while a stream is moving to it isn't stayed on.
func TestStopWhileMovingToASource(t *testing.T) {
	c, id, primary, _ := sourcesCore(t)
	pid := primaryIDOf(c)
	prefer(c, pid)
	ctx := context.Background()
	src := c.settings.Secondaries[0]
	f, err := c.openJobSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := c.stream.object(ctx, id)
	if err != nil || e.src.ID != pid {
		t.Fatalf("reads from %s (%v), want the primary", e.src.ID, err)
	}
	c.stream.srcFs[fsKey(src)] = newObjectFs{f, func(string) {
		if err := c.SetStopped("sec1", true); err != nil {
			t.Error(err)
		}
		time.Sleep(50 * time.Millisecond) // the stop's own look for readers is over
	}}
	bad := &cutObject{e.o, cutFs{end: func() error { return errors.New("gone") }}}
	r, err := c.stream.openReader(ctx, id, objEntry{o: bad, src: e.src}, 0, bad.Size()-1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c.stream.mu.Lock()
	c.stream.objs[id] = objEntry{o: bad, src: e.src}
	c.stream.mu.Unlock()
	if _, err := r.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	for i := 0; r.entry().src.ID != pid; i++ {
		if i > 200 {
			t.Fatal("still reads the stopped source")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if b, err := io.ReadAll(r); err != nil || !bytes.HasSuffix(primary, b) || len(b) < len(primary)-1 {
		t.Errorf("%d bytes (%v), not the primary's rest", len(b), err)
	}
}

// A primary that stops answering is left for a secondary that was passed
// over when the track was opened, but works again.
func TestStallFindsARecoveredSource(t *testing.T) {
	c, id, primary, marked := sourcesCore(t)
	c.stream.stallAfter = 50 * time.Millisecond
	src := c.settings.Secondaries[0]
	hang, waiting := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(hang) })
	c.mu.Lock()
	c.fsys = cutFs{c.fsys, 1000, func() error { close(waiting); <-hang; return io.EOF }}
	c.mu.Unlock()
	c.stream.passOver(fsKey(src))
	go func() {
		<-waiting
		time.Sleep(200 * time.Millisecond)
		c.stream.mu.Lock()
		clear(c.stream.down)
		c.stream.mu.Unlock()
	}()
	if b := getTrack(t, c, id); !bytes.Equal(b, append(bytes.Clone(primary[:1000]), marked[1000:]...)) {
		t.Errorf("%d bytes, not the primary's start and the secondary's rest", len(b))
	}
}

// slowOpenFs takes a while to open each file.
type slowOpenFs struct {
	fs.Fs
	wait time.Duration
}

type slowObject struct {
	fs.Object
	wait time.Duration
}

func (f slowOpenFs) NewObject(ctx context.Context, p string) (fs.Object, error) {
	o, err := f.Fs.NewObject(ctx, p)
	if err != nil {
		return nil, err
	}
	return &slowObject{o, f.wait}, nil
}

func (o *slowObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	time.Sleep(o.wait)
	return o.Object.Open(ctx, options...)
}

// A primary slow to open is waited for when the secondary, though it
// works, lacks the track, whichever comes first.
func TestSlowPrimaryPlaysWhatTheSecondaryLacks(t *testing.T) {
	c, id, primary, _ := sourcesCore(t)
	c.stream.stallAfter = 50 * time.Millisecond
	if err := os.RemoveAll(filepath.Join(c.settings.Secondaries[0].Folder, "audio")); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.fsys = slowOpenFs{c.fsys, 200 * time.Millisecond}
	c.mu.Unlock()
	for _, first := range []string{"sec1", primaryIDOf(c)} {
		prefer(c, first)
		c.stream.forgetAll()
		for range 2 {
			if b := getTrack(t, c, id); !bytes.Equal(b, primary) {
				t.Errorf("%s first: %d bytes, not the primary's", first, len(b))
			}
		}
	}
}

// A lookup the primary doesn't answer goes on with a secondary that works
// again meanwhile.
func TestStalledLookupFindsARecoveredSource(t *testing.T) {
	c, id, _, marked := sourcesCore(t)
	c.stream.stallAfter = 50 * time.Millisecond
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	c.mu.Lock()
	c.fsys = newObjectFs{c.fsys, func(string) { <-hang }}
	c.mu.Unlock()
	c.stream.passOver(fsKey(c.settings.Secondaries[0]))
	time.AfterFunc(200*time.Millisecond, func() {
		c.stream.mu.Lock()
		clear(c.stream.down)
		c.stream.mu.Unlock()
	})
	if b := getTrack(t, c, id); !bytes.Equal(b, marked) {
		t.Errorf("%d bytes, not the secondary's", len(b))
	}
}

// A slow primary still plays when nothing else has the track, and a
// source that doesn't answer holds a sync's measuring up only briefly.
func TestStalledSourceIsWaitedForOnlyAsTheLast(t *testing.T) {
	c, id, primary, _ := sourcesCore(t)
	c.stream.stallAfter, c.stream.speedBytes = 50*time.Millisecond, 50_000
	prefer(c, primaryIDOf(c))
	src := c.settings.Secondaries[0]
	if err := os.RemoveAll(filepath.Join(src.Folder, "audio")); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	lib := c.fsys
	c.fsys = newObjectFs{lib, func(string) { time.Sleep(200 * time.Millisecond) }}
	c.mu.Unlock()
	if b := getTrack(t, c, id); !bytes.Equal(b, primary) {
		t.Error("the slow primary wasn't read")
	}

	if _, err := c.currentDB().SQL().Exec(`UPDATE file SET audio_sha256 = x'00' WHERE audio_sha256 IS NULL`); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	c.stream.mu.Lock()
	c.stream.srcFs[fsKey(src)] = newObjectFs{lib, func(string) { <-hang }}
	c.stream.mu.Unlock()
	start := time.Now()
	c.measureSources(context.Background())
	if d := time.Since(start); d > 3*time.Second || !c.stream.passedOver(src) {
		t.Errorf("measuring took %v; passed over: %v", d, c.stream.passedOver(src))
	}
}

// Nothing is stopped while a source is made the primary, or moved: that
// job isn't cut short, and would go on writing.
func TestStopWaitsForPromote(t *testing.T) {
	c, _, _, _ := sourcesCore(t)
	if err := c.Promote("sec1"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetStopped("sec1", true); err == nil {
		t.Error("stopped during a Promote")
	}
	waitJob(c)
	if primaryIDOf(c) != "sec1" {
		t.Error("not promoted")
	}
	c.mu.Lock()
	relocating := c.relocating
	c.mu.Unlock()
	if relocating {
		t.Error("still relocating after the job")
	}
}

// With no source left, the stream ends in an error rather than go round.
func TestStreamEndsWhenEverySourceFails(t *testing.T) {
	c, id, _, _ := sourcesCore(t)
	src := c.settings.Secondaries[0]
	ctx := context.Background()
	f, err := c.openJobSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := c.libraryFs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bad := errors.New("gone")
	end := func() error { return bad }
	c.stream.srcFs[fsKey(src)] = cutFs{f, 100, end}
	c.fsys = cutFs{lib, 200, end}
	prefer(c, "sec1")
	e, _, err := c.stream.object(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.stream.openReader(ctx, id, e, 0, e.o.Size()-1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if len(b) != 200 || !errors.Is(err, bad) {
		t.Errorf("read %d bytes, %v; want 200 and the primary's error", len(b), err)
	}
}

func TestStopSource(t *testing.T) {
	ctx := context.Background()
	c, id, primary, marked := sourcesCore(t)
	pid := primaryIDOf(c)
	sec := c.settings.Secondaries[0].Folder
	open := func() *sourceReader {
		t.Helper()
		e, _, err := c.stream.object(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.stream.openReader(ctx, id, e, 0, e.o.Size()-1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	on := func(r *sourceReader) string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.e.src.ID
	}
	// moves stops a source, and checks that a stream half read moves off
	// it by itself and goes on at the same byte.
	moves := func(from, to string, first, rest []byte) {
		t.Helper()
		prefer(c, from)
		c.stream.forgetAll()
		r := open()
		head := make([]byte, 1000)
		if _, err := io.ReadFull(r, head); err != nil || !bytes.Equal(head, first[:1000]) || on(r) != from {
			t.Fatalf("before the stop: %v, reading %s, want %s", err, on(r), from)
		}
		if err := c.SetStopped(from, true); err != nil {
			t.Fatal(err)
		}
		for i := 0; on(r) != to; i++ {
			if i > 200 {
				t.Fatalf("still reading %s a while after it was stopped", from)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if p := mirrorOf(t, c, to).Playing; len(p) != 1 || p[0] != id {
			t.Errorf("%s playing %v, want the track", to, p)
		}
		if b, err := io.ReadAll(r); err != nil || !bytes.Equal(b, rest[1000:]) {
			t.Errorf("after the stop: %d bytes (%v), not %s's rest", len(b), err, to)
		}
		if !mirrorOf(t, c, from).Stopped {
			t.Errorf("%s doesn't show as stopped", from)
		}
	}

	// The primary: the secondary, the only one left, can't be stopped too.
	moves(pid, "sec1", primary, marked)
	if err := c.SetStopped("sec1", true); err == nil {
		t.Error("the last source was stopped")
	}
	if err := c.SetStopped(pid, false); err != nil {
		t.Fatal(err)
	}

	moves("sec1", pid, marked, primary)
	if err := c.SetStopped(pid, true); err == nil {
		t.Error("the primary was stopped with no other source to play from")
	}
	if err := c.Promote("sec1"); err == nil {
		t.Error("a stopped secondary was made the primary")
	}
	// It is kept, and a sync leaves the secondary alone, until resumed.
	var kept Core
	kept.dataDir = c.dataDir
	if err := kept.loadSettings(); err != nil || !kept.settings.Stopped["sec1"] {
		t.Errorf("not kept in the settings (%v)", err)
	}
	rel := "audio/music/Extras/while stopped.txt"
	write(t, filepath.Join(c.settings.Folder, rel), []byte("x"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sec, rel)); err == nil {
		t.Error("a sync wrote to the stopped secondary")
	}
	if err := c.SetStopped("sec1", false); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if _, err := os.Stat(filepath.Join(sec, rel)); err != nil {
		t.Errorf("not synced once turned back on: %v", err)
	}
}

// Stopping a secondary while a sync copies to it ends that sync, and
// another goes on without it.
func TestStopSourceDuringSync(t *testing.T) {
	c, lib, sec := newMirrorCore(t)
	reads := 0
	var stopErr error
	c.onRead = func(string) {
		if reads++; reads == 1 {
			stopErr = c.SetStopped("sec1", true)
		}
	}
	if err := c.StartSync(); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if st := c.Status(); reads == 0 || stopErr != nil || st.Job.Phase != PhaseDone {
		t.Fatalf("after %d reads, the stop said %v and the job is %s (%s)", reads, stopErr, st.Job.Phase, st.Job.Error)
	}
	rel := "audio/music/A/Album/01.flac"
	if _, err := os.Stat(filepath.Join(lib, rel)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sec, rel)); err == nil {
		t.Error("the sync went on copying to the stopped secondary")
	}
}

// A sync measures each source, and the numbers order them.
func TestMeasureSources(t *testing.T) {
	ctx := context.Background()
	c, _, _, _ := sourcesCore(t)
	c.stream.speedBytes = 50_000
	pid := primaryIDOf(c)
	first := func() string { return c.readSources()[0].ID }

	clear(c.stream.speeds)
	if first() != pid {
		t.Error("nothing measured: want the primary first of its kind")
	}
	prefer(c, "sec1")
	if first() != "sec1" {
		t.Error("the faster secondary isn't first")
	}
	c.stream.speeds[pid] = speed{}
	if first() != pid {
		t.Error("the primary isn't measured: want the order by kind")
	}

	clear(c.stream.speeds)
	if err := c.currentDB().SetMeta("files_dirty", "0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.currentDB().SQL().Exec(`UPDATE file SET audio_sha256 = x'00' WHERE audio_sha256 IS NULL`); err != nil {
		t.Fatal(err)
	}
	// So short a read is now and then too fast to time.
	for range 50 {
		c.measureSources(ctx)
		if c.stream.speedOf(pid).rate > 0 && c.stream.speedOf("sec1").rate > 0 {
			break
		}
	}
	for _, s := range c.Status().Sources {
		if s.LatencyMS == 0 || s.KBPS == 0 {
			t.Errorf("%s: %d ms, %d kbps; want both measured", s.ID, s.LatencyMS, s.KBPS)
		}
	}
	// A moving average, a new number counting for a third.
	c.stream.speeds["x"] = speed{latency: 9 * time.Millisecond, rate: 900}
	c.stream.measured("x", 3*time.Millisecond, 0)
	c.stream.measured("x", 0, 300)
	if v := c.stream.speedOf("x"); v.latency != 7*time.Millisecond || v.rate != 700 {
		t.Errorf("averages %+v, want 7ms and 700", v)
	}
}
