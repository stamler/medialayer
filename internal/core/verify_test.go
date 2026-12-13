package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/library"
)

func TestVerifyFindsWhatDiffers(t *testing.T) {
	prim, sec, data := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, p, body string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{prim, sec} {
		write(d, "A/same.flac", "same audio")
		write(d, "A/cover.jpg", "picture")
		write(d, "A/case.mp3", "case")
		write(d, ".medialayer/repo.json", "{}") // not compared
	}
	write(prim, "A/edited.flac", "one")
	write(sec, "A/edited.flac", "two")
	write(prim, "A/resized.flac", "short")
	write(sec, "A/resized.flac", "longer one")
	write(prim, "B/missing.flac", "gone")
	write(sec, "C/extra.flac", "more")
	write(sec, "A/.DS_Store", "system") // never compared

	st := settings{Folder: prim, PrimaryRemote: localPrimary, Secondaries: []source{{ID: "s1", Folder: sec}}}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(data, "settings.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := Verify(context.Background(), data, "", VerifyOptions{Sample: 10, ReadLimit: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 {
		t.Fatalf("%d results", len(rs))
	}
	r := rs[0]
	want := map[string]int{VerifySame: 3, VerifyDiffers: 2, VerifyMissing: 1, VerifyExtra: 1}
	for g, n := range want {
		if r.Counts[g] != n {
			t.Errorf("%s: %d files, want %d (%v)", g, r.Counts[g], n, r.Counts)
		}
	}
	if r.PrimaryFiles != 6 || r.OtherFiles != 6 {
		t.Errorf("files: primary %d, secondary %d", r.PrimaryFiles, r.OtherFiles)
	}
	if len(r.Samples) != 3 {
		t.Errorf("%d samples, want the 3 same files", len(r.Samples))
	}
	for _, s := range r.Samples {
		if !s.OK() {
			t.Errorf("sample %s: %+v", s.Path, s)
		}
	}
	if r.Passed() {
		t.Error("passed with files missing and different")
	}
	if _, err := Verify(context.Background(), data, "", VerifyOptions{Secondary: "nope"}); err == nil {
		t.Error("an unknown secondary was verified")
	}

	// Once the secondary matches, it passes.
	write(sec, "A/edited.flac", "one")
	write(sec, "A/resized.flac", "short")
	write(sec, "B/missing.flac", "gone")
	if err := os.Remove(filepath.Join(sec, "C/extra.flac")); err != nil {
		t.Fatal(err)
	}
	rs, err = Verify(context.Background(), data, "", VerifyOptions{Sample: 2, ReadLimit: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if !rs[0].Passed() {
		t.Errorf("a matching copy failed: %v %+v", rs[0].Counts, rs[0].Files)
	}
}

func TestVerifyKeepsToTheReadLimit(t *testing.T) {
	prim, sec, data := t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []string{prim, sec} {
		if err := os.WriteFile(filepath.Join(d, "big.flac"), make([]byte, 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "small.flac"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A case-blind secondary matches a name that differs in case only.
	if err := os.Rename(filepath.Join(sec, "small.flac"), filepath.Join(sec, "SMALL.flac")); err != nil {
		t.Fatal(err)
	}
	st := settings{Folder: prim, PrimaryRemote: localPrimary, Secondaries: []source{{ID: "s1", Folder: sec}}}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(data, "settings.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := Verify(context.Background(), data, "", VerifyOptions{ReadLimit: 500})
	if err != nil {
		t.Fatal(err)
	}
	r := rs[0]
	if r.PrimaryUnread != 1000 || r.OtherUnread != 1000 || r.PrimaryRead+r.OtherRead != 2 {
		t.Errorf("read %d and %d, unread %d and %d", r.PrimaryRead, r.OtherRead, r.PrimaryUnread, r.OtherUnread)
	}
	if r.Counts[VerifySame] != 1 || r.Counts[VerifySizeOnly] != 1 || r.Passed() {
		t.Errorf("counts %v, passed %v", r.Counts, r.Passed())
	}
	if r.PrimaryType != "local" {
		t.Errorf("primary type %q", r.PrimaryType)
	}
}

func TestVerifySamplesReadBothSides(t *testing.T) {
	ctx := context.Background()
	prim, sec := t.TempDir(), t.TempDir()
	for _, d := range []string{prim, sec} {
		if err := os.WriteFile(filepath.Join(d, "a.flac"), []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	list := func(dir string) *listing {
		f, err := fs.NewFs(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		l, err := listLibrary(ctx, f, false)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	right := "a06a492959ce12b3f0292406ec84177d07ae19b1" // SHA-1 of "audio"
	sample := func(want string) VerifySample {
		t.Helper()
		pl, sl := list(prim), list(sec)
		ss := sampleCopy(ctx, &VerifyResult{same: []string{"a.flac"}}, pl, sl,
			&sums{sha1: map[string]string{"a.flac": want}}, &sums{sha1: map[string]string{"a.flac": want}},
			library.LocalRules, 1, func(string, ...any) {})
		if len(ss) != 1 {
			t.Fatalf("%d samples", len(ss))
		}
		return ss[0]
	}
	if s := sample(right); !s.OK() || s.GotPrimary != right || s.Got != right {
		t.Errorf("matching sample: %+v", s)
	}
	if s := sample("0000000000000000000000000000000000000000"); s.OK() || s.Err != "neither side's content matches the primary's SHA-1" {
		t.Errorf("wrong recorded SHA-1: %+v", s)
	}
	if err := os.WriteFile(filepath.Join(sec, "a.flac"), []byte("AUDIO"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s := sample(right); s.OK() || s.Err != "the secondary's content differs from the primary's SHA-1" {
		t.Errorf("changed secondary: %+v", s)
	}
}
