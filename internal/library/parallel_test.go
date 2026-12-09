package library

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// A folder of flac/ and alac/ albums imported several files at once and
// a batch at a time: each Sync imports a batch, and the last leaves the
// Library, the Primary and the folder all in place.
func TestEndToEndParallelBatchedImport(t *testing.T) {
	w := newWorld(t, "ssd", "server")
	w.s.MusicDir, w.s.Transfers, w.s.ImportBatch = MusicDir, 4, 5
	want := map[string]string{}
	for _, fm := range []string{"flac", "alac"} {
		ext := map[string]string{"flac": ".flac", "alac": ".m4a"}[fm]
		for a := 0; a < 2; a++ {
			for n := 1; n <= 4; n++ {
				p := fmt.Sprintf("A%d/X/%02d%s", a, n, ext)
				b := song(fm+p, p)
				w.write("ssd", fm+"/"+p, b)
				dir := fmt.Sprintf("A%d/X", a)
				if fm == "alac" {
					dir += " (ALAC)"
				}
				want[fmt.Sprintf("%s/%s/%02d%s", MusicDir, dir, n, ext)] = b
			}
		}
	}
	syncs, batches := 0, 0
	for ; syncs < 20; syncs++ {
		pl, res, err := w.s.Sync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for id, e := range res.Failed {
			t.Fatalf("%s failed: %v", id, e)
		}
		n := len(pl.Of(OpImport))
		if n > 5 {
			t.Errorf("sync %d imported %d files, more than the batch", syncs, n)
		}
		if n > 0 {
			batches++
		}
		w.s.Catalog = pl.Catalog
		waits := 0
		for _, a := range pl.Actions {
			if a.Op == OpWait && a.Rule == 3 {
				waits++
			}
		}
		w.now = w.now.Add(3 * time.Minute)
		if syncs > 0 && waits == 0 && !pl.MoreImports && n == 0 && len(pl.Of(OpCopy))+len(pl.Of(OpMove)) == 0 {
			break
		}
	}
	if batches < 4 {
		t.Errorf("%d batches for 16 files 5 at a time", batches)
	}
	expectFiles(t, w.files("proton"), withRepo(want, w.files("proton")))
	expectFiles(t, w.files("ssd"), withRepo(want, w.files("ssd")))
	expectFiles(t, w.files("server"), withRepo(want, w.files("server")))
	for _, tr := range w.s.Catalog.Tracks {
		if !tr.Verified {
			t.Errorf("%s did not pass the Check", tr.Path)
		}
	}
}

// withRepo is want with any file under .medialayer that got has.
func withRepo(want, got map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range want {
		out[k] = v
	}
	for k, v := range got {
		if len(k) > 11 && k[:11] == ".medialayer" {
			out[k] = v
		}
	}
	return out
}

// Transfers run up to Env.Transfers at once, and two that share a file
// run in the plan's order.
func TestParallelRunsAtMostNAndKeepsOrder(t *testing.T) {
	p := newParallel(3)
	var now, most atomic.Int32
	var mu sync.Mutex
	var order []string
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("f%d", i%4)
		name := fmt.Sprintf("%s#%d", key, i)
		p.start(context.Background(), []string{key}, func(context.Context) {
			n := now.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			now.Add(-1)
		})
	}
	p.wait()
	if m := most.Load(); m > 3 || m < 2 {
		t.Errorf("at most %d at once, want 2 or 3", m)
	}
	last := map[string]int{}
	for _, name := range order {
		var k string
		var i int
		fmt.Sscanf(name, "%2s#%d", &k, &i)
		if prev, ok := last[k]; ok && prev > i {
			t.Errorf("%s ran after #%d", name, prev)
		}
		last[k] = i
	}
	_ = fs.ErrorObjectNotFound
}

// flakyProber fails its first read, as a dropped connection would.
type flakyProber struct {
	fakeProber
	failed atomic.Bool
}

func (p *flakyProber) Probe(ctx context.Context, o fs.Object) (File, error) {
	if !p.failed.Swap(true) {
		return File{}, fmt.Errorf("use of closed network connection")
	}
	return p.fakeProber.Probe(ctx, o)
}

// A transfer that fails is tried again, and the Sync goes on; each
// Check tells Env.Checked what it read.
func TestTransferTriedAgain(t *testing.T) {
	was := TransferRetries
	TransferRetries = []time.Duration{time.Millisecond}
	defer func() { TransferRetries = was }()
	w := newWorld(t, "ssd")
	w.write("ssd", "Blue/01 Song.flac", song("blue1", "Song"))
	w.write("ssd", "Blue/02 Rain.flac", song("blue2", "Rain"))
	w.sync() // read and settled: imported
	if len(w.s.Catalog.Tracks) != 2 {
		t.Fatalf("%d tracks", len(w.s.Catalog.Tracks))
	}
	// Now an import whose Check fails once.
	w.write("ssd", "Blue/03 Sun.flac", song("blue3", "Sun"))
	w.now = w.now.Add(10 * time.Minute)
	for range 3 {
		pl, _, err := w.s.Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(pl.Of(OpImport)) == 0 {
			w.s.Catalog = pl.Catalog
			w.now = w.now.Add(3 * time.Minute)
			continue
		}
		var checked []string
		var mu sync.Mutex
		env := Env{Fs: map[string]fs.Fs{"proton": w.s.Primary.Fs, "ssd": w.s.Secondaries[0].Fs},
			Prober: &flakyProber{}, Now: w.s.Now, Transfers: 2,
			Checked: func(src string, f File) {
				mu.Lock()
				checked = append(checked, src+":"+f.Path)
				mu.Unlock()
			}}
		res, err := Apply(context.Background(), env, pl, "proton")
		if err != nil {
			t.Fatalf("the sync stopped: %v", err)
		}
		if len(res.CheckFailed) != 0 || len(checked) != 1 || checked[0] != "proton:Blue/03 Sun.flac" {
			t.Errorf("check failed %v, checked %v", res.CheckFailed, checked)
		}
		return
	}
	t.Fatal("no import planned")
}

// Each upload is followed by its Check, which waits for it; the next
// uploads don't wait for that Check.
func TestParallelUploadsDontWaitForEachOthersCheck(t *testing.T) {
	p := newParallel(3)
	var now, most atomic.Int32
	for i := 0; i < 9; i++ {
		key := []string{fmt.Sprintf("f%d", i)}
		p.start(context.Background(), key, func(context.Context) { // the upload
			n := now.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			now.Add(-1)
		})
		p.start(context.Background(), key, func(context.Context) {}) // its Check
	}
	p.wait()
	if m := most.Load(); m < 2 {
		t.Errorf("at most %d upload at once, want several", m)
	}
}
