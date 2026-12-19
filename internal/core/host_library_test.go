package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/library"
)

// When only a file's change time moves (its size and time put back), the
// next scan drops its hashes until it reads the file again (Part 6, item
// 3): they decide what a Sync removes.
func TestHostHelperDropsHashesOnChangeTime(t *testing.T) {
	ctx := context.Background()
	lib := writeHostLibrary(t, nil)
	runHostOnce(t, lib)
	root, err := openHostDir(lib)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := fs.NewFs(ctx, lib)
	if err != nil {
		t.Fatal(err)
	}
	h := &hostScanner{opt: HostOptions{Folder: lib}, folder: lib, root: root, f: f, logf: t.Logf}
	h.load()
	p := filepath.Join(lib, "audio/music/C/Real/01.flac")
	st, _ := os.Stat(p)
	time.Sleep(10 * time.Millisecond)
	if err := os.Chmod(p, 0o600); err != nil { // the change time moves
		t.Fatal(err)
	}
	_ = os.Chtimes(p, st.ModTime(), st.ModTime())
	if err := h.scan(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range h.inv.Files {
		switch r.Path {
		case "audio/music/C/Real/01.flac":
			if r.SHA256 != "" || r.AudioSHA256 != "" {
				t.Errorf("hashes kept after a change-time move: %+v", r)
			}
		case "audio/music/notes.txt":
			if r.SHA256 == "" {
				t.Errorf("an unchanged file lost its hash: %+v", r)
			}
		}
	}
	if err := h.hash(ctx, time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, r := range h.inv.Files {
		if r.Path == "audio/music/C/Real/01.flac" && (r.SHA256 == "" || r.AudioSHA256 == "") {
			t.Errorf("not hashed again: %+v", r)
		}
	}
}

// A device asks for a fresh scan; the helper answers it, and the rows are
// then fresh facts (R17, R20).
func TestHostHelperAnswersFreshScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lib := writeHostLibrary(t, nil)
	runHostOnce(t, lib)
	done := make(chan error, 1)
	go func() {
		done <- RunHost(ctx, HostOptions{Folder: lib, Interval: time.Hour, RequestPoll: 20 * time.Millisecond}, t.Logf)
	}()
	f, err := fs.NewFs(ctx, lib)
	if err != nil {
		t.Fatal(err)
	}
	// Without a request the rows are facts, but not fresh.
	facts := HostFacts(ctx, f, "")
	if facts == nil {
		t.Fatal("no inventory")
	}
	o, err := f.NewObject(ctx, "audio/music/C/Real/01.flac")
	if err != nil {
		t.Fatal(err)
	}
	row, fresh, ok := facts.Lookup(o.Remote(), o.Size(), o.ModTime(ctx))
	if !ok || fresh || row.Hashes.SHA256 == "" || row.AudioHash == "" || row.Decodes != library.Yes ||
		row.Format != library.FormatFLAC {
		t.Fatalf("row %+v fresh %v ok %v", row, fresh, ok)
	}
	// A row whose time is not the listing's is not current (R20).
	if _, _, ok := facts.Lookup(o.Remote(), o.Size(), o.ModTime(ctx).Add(time.Second)); ok {
		t.Error("a row for another modification time was used")
	}
	id, err := RequestHostScan(ctx, f, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, fresh, ok = HostFacts(ctx, f, id).Lookup(o.Remote(), o.Size(), o.ModTime(ctx))
	if !ok || !fresh {
		t.Errorf("after the fresh scan: fresh %v ok %v", fresh, ok)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A file moved since the helper's scan keeps the row made at its old
// path, found by name, size and time, unless two rows have them; and it
// is never a fresh fact.
func TestHostFactsFollowAMovedFile(t *testing.T) {
	mt := time.UnixMilli(1764189367147)
	row := func(p, sha string) hostFile {
		return hostFile{Path: p, Size: 5, MTime: mt.UnixMilli(), SHA256: sha}
	}
	ctx := context.Background()
	lib := writeHostLibrary(t, nil)
	runHostOnce(t, lib)
	editHostInventory(t, lib, func(inv *hostInventory) {
		inv.Answered = "request"
		inv.Files = []hostFile{row("flac/A/01 Caf\u00e9.flac", "aa"), row("flac/B/cover.jpg", "bb"),
			row("flac/C/cover.jpg", "cc"), row("audio/music/D/02.flac", "dd")}
	})
	f, err := fs.NewFs(ctx, lib)
	if err != nil {
		t.Fatal(err)
	}
	facts := HostFacts(ctx, f, "request")
	for _, c := range []struct {
		name, p string
		size    int64
		mt      time.Time
		sha     string
		fresh   bool
	}{
		{"in place", "audio/music/D/02.flac", 5, mt, "dd", true},
		{"moved", "audio/music/A/01 Caf\u00e9.flac", 5, mt, "aa", false},
		{"moved, name in the other Unicode form", "audio/music/A/01 Cafe\u0301.flac", 5, mt, "aa", false},
		{"renamed", "audio/music/A/1.flac", 5, mt, "", false},
		{"another size", "audio/music/A/01 Caf\u00e9.flac", 6, mt, "", false},
		{"another time", "audio/music/A/01 Caf\u00e9.flac", 5, mt.Add(time.Second), "", false},
		{"two rows", "audio/music/B/cover.jpg", 5, mt, "", false},
		{"changed in place", "audio/music/D/02.flac", 6, mt, "", false},
	} {
		got, fresh, ok := facts.Lookup(c.p, c.size, c.mt)
		if got.Hashes.SHA256 != c.sha || ok != (c.sha != "") || fresh != c.fresh {
			t.Errorf("%s: hash %q fresh %v ok %v, want %q %v", c.name, got.Hashes.SHA256, fresh, ok, c.sha, c.fresh)
		}
		if ok && got.Path != c.p {
			t.Errorf("%s: path %q", c.name, got.Path)
		}
	}
}
