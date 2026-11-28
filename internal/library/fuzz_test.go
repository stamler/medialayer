package library

// A random end-to-end test on real folders: random writes, removes,
// moves and Deletes on each Source between Syncs. It asserts that no
// content is ever lost, that no Source fails, that the Syncs settle, and
// that Sources shown as synced hold the same files. A Sync that stops
// (rule 1) or pauses for the user is left there: those wait for a
// person.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

func (w *world) step() (*Plan, *Result, error) {
	pl, res, err := w.s.Sync(context.Background())
	if err == nil && !pl.Stopped {
		w.s.Catalog = pl.Catalog
	}
	for i, sc := range w.s.Secondaries {
		if _, e := os.Stat(filepath.Join(w.dirs[sc.ID], ".medialayer", "repo.json")); e == nil {
			w.s.Secondaries[i].FirstSync = false
		}
	}
	w.now = w.now.Add(3 * time.Minute)
	return pl, res, err
}

func (w *world) allContent() map[string]bool {
	out := map[string]bool{}
	for _, root := range w.dirs {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			b, _ := os.ReadFile(p)
			out[string(b)] = true
			return nil
		})
	}
	return out
}

func nFileOps(pl *Plan) int {
	n := 0
	for _, a := range pl.Actions {
		for _, o := range fileOps {
			if a.Op == o {
				n++
			}
		}
	}
	return n
}

func TestRandomSyncs(t *testing.T) {
	paths := []string{"A/01.flac", "A/02.flac", "B/01.flac", "A/01 (2).flac", "C/x.flac", "A/cover.jpg"}
	var contents []string
	for _, a := range []string{"a", "b", "c"} {
		for _, tg := range []string{"1", "2"} {
			contents = append(contents, song(a, tg))
		}
	}
	contents = append(contents, "FAKEAUDIO a\nBROKEN\n")
	srcs := []string{"proton", "s1", "s2"}
	bad := 0
	// MEDIALAYER_RANDOM_SEEDS=1500 runs a longer search.
	seeds := int64(300)
	if n, err := strconv.ParseInt(os.Getenv("MEDIALAYER_RANDOM_SEEDS"), 10, 64); err == nil && n > 0 {
		seeds = n
	}
	if testing.Short() {
		seeds = 50
	}
	for seed := int64(1); seed <= seeds && bad < 12; seed++ {
		r := rand.New(rand.NewSource(seed))
		w := newWorld(t, "s1", "s2")
		var log []string
		logf := func(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) }
		fail := func(f string, a ...any) {
			bad++
			t.Errorf("seed %d: %s\n%s", seed, fmt.Sprintf(f, a...), strings.Join(log, "\n"))
		}
		for i := 0; i < 3; i++ {
			w.write("proton", paths[r.Intn(len(paths))], contents[r.Intn(len(contents)-1)])
		}
		ok := true
		for round := 0; round < 4 && ok; round++ {
			// mutations
			nm := 1 + r.Intn(3)
			for i := 0; i < nm; i++ {
				src := srcs[r.Intn(3)]
				p := paths[r.Intn(len(paths))]
				switch r.Intn(5) {
				case 0, 1:
					c := contents[r.Intn(len(contents))]
					w.write(src, p, c)
					logf("write %s:%s %q", src, p, c)
				case 2:
					if _, err := os.Stat(filepath.Join(w.dirs[src], p)); err == nil {
						w.remove(src, p)
						logf("remove %s:%s", src, p)
					}
				case 3:
					q := paths[r.Intn(len(paths))]
					if b, err := os.ReadFile(filepath.Join(w.dirs[src], p)); err == nil && q != p {
						w.remove(src, p)
						w.write(src, q, string(b))
						logf("move %s:%s -> %s", src, p, q)
					}
				case 4:
					var ids []string
					for id := range w.s.Catalog.Tracks {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					if len(ids) > 0 {
						id := ids[r.Intn(len(ids))]
						tp := w.s.Catalog.Tracks[id].Path
						c := w.s.Catalog.Clone()
						acts, err := Delete(c, "proton", []string{id}, w.now, "Mac 1")
						if err == nil {
							env := Env{Fs: map[string]fs.Fs{}, Prober: fakeProber{}, Now: w.s.Now}
							env.Fs["proton"] = w.s.Primary.Fs
							_, err = Apply(context.Background(), env, &Plan{Catalog: c, Actions: acts}, "proton")
							w.s.Catalog = c
							logf("delete %s (%s): %v", id, tp, err)
						}
					}
				}
			}
			log = log[max(0, len(log)-4):]
			before := w.allContent()
			quiet := 0
			lim := 12
			if r.Intn(3) == 0 {
				lim = 1 + r.Intn(2)
			}
			for k := 0; k < lim; k++ {
				pl, res, err := w.step()
				logf("  sync: %s", strings.Join(acts(pl), " | "))
				if err != nil {
					fail("sync error: %v", err)
					ok = false
					break
				}
				if res != nil {
					for id, e := range res.Failed {
						fail("%s failed: %v", id, e)
						ok = false
					}
					if len(res.CheckFailed) > 0 {
						fail("check failed")
						ok = false
					}
				}
				if !ok {
					break
				}
				if pl.Stopped || len(pl.Of(OpPause)) > 0 || len(pl.Of(OpPauseImports)) > 0 {
					break // waits for the user
				}
				if nFileOps(pl) == 0 && len(pl.Of(OpWait)) == 0 && len(pl.Of(OpNeedFacts)) == 0 {
					quiet++
					if quiet == 2 {
						st := len(pl.Of(OpNotImported))+len(pl.Of(OpPossible)) == 0
						for _, v := range pl.States {
							if v != StateSynced {
								st = false
							}
						}
						if st {
							a, b, c := fmt.Sprint(w.files("proton")), fmt.Sprint(w.files("s1")), fmt.Sprint(w.files("s2"))
							if a != b || a != c {
								fail("synced but different:\n%s\n%s\n%s", a, b, c)
								ok = false
							}
						}
						break
					}
				} else {
					quiet = 0
				}
				if k == 11 {
					t.Logf("states %v", pl.States)
					fail("no convergence")
					ok = false
				}
			}
			after := w.allContent()
			for c := range before {
				if !after[c] {
					fail("content lost: %q", c)
					ok = false
				}
			}
		}
	}
}
