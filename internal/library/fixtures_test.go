package library

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// Fixtures for the planner: fake files described by a version name
// (their bytes) and an audio name (their audio).

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func init() {
	n := 0
	newID = func() string { n++; return fmt.Sprintf("NEW%03d", n) }
}

// h is the hashes of version v.
func h(v string) Hashes { return Hashes{SHA256: "sha-" + v, Audio: ""} }

// ha is the hashes of version v with audio a.
func ha(v, a string) Hashes { return Hashes{SHA256: "sha-" + v, Audio: "aud-" + a} }

func formatOf(p string) string {
	switch {
	case strings.HasSuffix(p, ".flac"):
		return FormatFLAC
	case strings.HasSuffix(p, ".mp3"):
		return FormatMP3
	case strings.HasSuffix(p, ".m4a"):
		return FormatALAC
	}
	return ""
}

// file is a Settled file with fresh facts: version v, audio a ("" for no
// audio, as a Companion File has).
func file(p, v, a string) File {
	f := File{Path: p, Size: 100, ModTime: t0.Add(-time.Hour), Hashes: h(v), Settled: true, Fresh: true, Decodes: Yes}
	if AudioName(p) {
		f.Format = formatOf(p)
		if a != "" {
			f.AudioHash = "aud-" + a
		}
	}
	return f
}

// damaged is a file that does not decode.
func damaged(p, v string) File {
	f := file(p, v, "")
	f.Decodes, f.Format, f.AudioHash = No, "", ""
	return f
}

func unsettled(f File) File { f.Settled = false; return f }
func stale(f File) File     { f.Fresh = false; return f }

// track is a present, Verified Library file; history are older version
// names (with the same audio), oldest first.
func track(id, p, v, a string, history ...string) *Track {
	t := &Track{FileID: id, Path: p, Size: 100, Hashes: ha(v, a), Format: formatOf(p), Verified: true}
	if a != "" {
		t.AudioHash = "aud-" + a
	} else {
		t.Hashes.Audio = ""
	}
	for _, o := range history {
		hh := ha(o, a)
		if a == "" {
			hh.Audio = ""
		}
		t.History = append(t.History, hh)
	}
	return t
}

func catalog(tracks ...*Track) *Catalog {
	c := NewCatalog("LIB")
	for _, t := range tracks {
		c.Tracks[t.FileID] = t
	}
	return c
}

func primaryOf(files ...File) *Source {
	return &Source{ID: "proton", Rules: ProtonRules, Online: true, Writable: true, Complete: true, HasRepo: true,
		LibraryID: "LIB", Files: files, ClockOK: true, Rank: 5}
}

func secondaryOf(id string, rules PathRules, rank int, files ...File) *Source {
	return &Source{ID: id, Rules: rules, Online: true, Writable: true, Complete: true, HasRepo: true,
		LibraryID: "LIB", Files: files, ClockOK: true, Rank: rank}
}

// filesOf are the Primary's files for the tracks, each as the Catalog
// has it.
func filesOf(c *Catalog) []File {
	var out []File
	for _, t := range c.Sorted() {
		if t.State == Missing {
			continue
		}
		f := file(t.Path, strings.TrimPrefix(t.Hashes.SHA256, "sha-"), strings.TrimPrefix(t.AudioHash, "aud-"))
		out = append(out, f)
	}
	return out
}

func input(c *Catalog, pr *Source, secs ...*Source) Input {
	return Input{Writer: true, Device: "Mac 1", Now: t0, Catalog: c, Primary: pr, Secondaries: secs}
}

// acts are the plan's actions as "rule op source:path[->to][<-from]",
// for comparison, without notes that the test does not ask about.
func acts(pl *Plan, ops ...Op) []string {
	want := map[Op]bool{}
	for _, o := range ops {
		want[o] = true
	}
	var out []string
	for _, a := range pl.Actions {
		if len(ops) > 0 && !want[a.Op] {
			continue
		}
		s := fmt.Sprintf("%d %s %s:%s", a.Rule, a.Op, a.Source, a.Path)
		if a.To != "" && a.To != a.Path {
			s += "->" + a.To
		}
		if a.From.Path != "" {
			s += "<-" + a.From.Source + ":" + a.From.Path
		}
		out = append(out, s)
	}
	return out
}

// fileOps are the ops that change files.
var fileOps = []Op{OpTrash, OpMove, OpCopy, OpImport, OpRestore, OpPurge}

func sameSet(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return strings.Join(a, "\n") == strings.Join(b, "\n")
}

func expectActs(t *testing.T, pl *Plan, want []string, ops ...Op) {
	t.Helper()
	got := acts(pl, ops...)
	if !sameSet(got, want) {
		t.Errorf("actions:\n  got  %s\n  want %s\nall:\n  %s", strings.Join(got, "\n       "),
			strings.Join(want, "\n       "), strings.Join(acts(pl), "\n  "))
	}
}

func hasAct(pl *Plan, rule int, op Op, src, p string) bool {
	for _, a := range pl.Actions {
		if a.Rule == rule && a.Op == op && a.Source == src && a.Path == p {
			return true
		}
	}
	return false
}

func dump(pl *Plan) string { return strings.Join(acts(pl), "\n  ") }
