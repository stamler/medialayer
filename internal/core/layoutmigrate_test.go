package core

// TEMPORARY: tests of layoutmigrate.go, deleted with it.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"

	"github.com/stamler/medialayer/internal/library"
)

func TestLayoutPath(t *testing.T) {
	for p, want := range map[string]string{
		"A/Album/01.flac":             "audio/music/A/Album/01.flac",
		"notes.txt":                   "audio/music/notes.txt",
		"audio/music/A/01.flac":       "",
		"Audio/x.flac":                "",
		"video/movies/x.mkv":          "",
		"photos/x.jpg":                "",
		".medialayer/repo.json":       "",
		".medialayer-old/repo.json":   "",
		".DS_Store":                   "",
		"$RECYCLE.BIN/x":              "",
		"lost+found/x":                "",
		".Trash-1000/x":               "",
		"@Recycle/x":                  "",
		".38 Special/x.flac":          "audio/music/.38 Special/x.flac",
		"#1 Hits/x.flac":              "audio/music/#1 Hits/x.flac",
		"System Volume Information/x": "",
		"":                            "",
	} {
		got, ok := layoutPath(p)
		if !ok {
			got = ""
		}
		if got != want {
			t.Errorf("layoutPath(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestLayoutRewritesKeys(t *testing.T) {
	mt := time.Unix(1700000000, 5)
	st := &factStore{m: map[string]factEntry{
		factKey("\x00/lib", "A/01.flac", 10, mt):                 {SHA256: "a"},
		factKey("gdrive:\x00Music", "audio/music/B.flac", 3, mt): {SHA256: "b"},
	}, seen: map[string]bool{}}
	st.layout()
	if st.m[factKey("\x00/lib", "audio/music/A/01.flac", 10, mt)].SHA256 != "a" ||
		st.m[factKey("gdrive:\x00Music", "audio/music/B.flac", 3, mt)].SHA256 != "b" || len(st.m) != 2 || !st.dirty {
		t.Errorf("facts = %v", st.m)
	}

	settle := &library.Settle{Seen: map[string]map[string]library.Seen{"p": {"A/01.flac": {Size: 1}}},
		Gone: map[string]map[string]time.Time{"p": {"B/02.flac": mt}}}
	layoutSettle(settle)
	if _, ok := settle.Seen["p"]["audio/music/A/01.flac"]; !ok || len(settle.Seen["p"]) != 1 {
		t.Errorf("settle seen = %v", settle.Seen)
	}
	if _, ok := settle.Gone["p"]["audio/music/B/02.flac"]; !ok || len(settle.Gone["p"]) != 1 {
		t.Errorf("settle gone = %v", settle.Gone)
	}

	cat := library.NewCatalog("lib")
	cat.Tracks["1"] = &library.Track{FileID: "1", Path: "A/01.flac"}
	cat.Deletions = []*library.Deletion{{FileID: "2", Path: "B/02.flac"}}
	layoutCatalog(cat)
	if cat.Tracks["1"].Path != "audio/music/A/01.flac" || cat.Deletions[0].Path != "audio/music/B/02.flac" {
		t.Errorf("catalog = %+v, %+v", cat.Tracks["1"], cat.Deletions[0])
	}

	c := &Core{audioHashes: map[string]string{
		"v3:at:/lib\x00A/a:b.flac:10:123": "x",
		"v3:md5:abc:10":                   "y",
		"v3:at:/lib\x00audio/music/c:5:1": "z",
	}}
	c.layoutAudioHashes()
	if c.audioHashes["v3:at:/lib\x00audio/music/A/a:b.flac:10:123"] != "x" || c.audioHashes["v3:md5:abc:10"] != "y" ||
		c.audioHashes["v3:at:/lib\x00audio/music/c:5:1"] != "z" || len(c.audioHashes) != 3 {
		t.Errorf("audio hashes = %q", c.audioHashes)
	}
}

// unLayout puts a synced library back as it was before audio/music/:
// its files at the top of each folder, and the paths this device keeps
// without the prefix.
func unLayout(t *testing.T, c *Core, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		music := filepath.Join(d, filepath.FromSlash(library.MusicDir))
		entries, err := os.ReadDir(music)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if err := os.Rename(filepath.Join(music, e.Name()), filepath.Join(d, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(filepath.Join(d, "audio")); err != nil {
			t.Fatal(err)
		}
	}
	strip := func(p string) string { return strings.TrimPrefix(p, library.MusicDir+"/") }
	if _, err := c.currentDB().SQL().Exec(`UPDATE file SET path = substr(path, 13) WHERE path LIKE 'audio/music/%'`); err != nil {
		t.Fatal(err)
	}
	cat, err := library.LoadCatalog(c.catalogPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range cat.Tracks {
		tr.Path = strip(tr.Path)
	}
	if err := library.SaveCatalog(c.catalogPath(), cat); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(c.catalogPath())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dirs[0], ".medialayer", catalogFile), b)
	facts := openFacts(filepath.Join(c.dataDir, factsFile))
	old := facts.m
	facts.m = map[string]factEntry{}
	for k, e := range old {
		parts := strings.Split(k, "\x00")
		parts[len(parts)-3] = strip(parts[len(parts)-3])
		facts.m[strings.Join(parts, "\x00")] = e
	}
	facts.dirty = true
	if err := facts.save(false); err != nil {
		t.Fatal(err)
	}
}

// A library synced before audio/music/ moves on the primary and on the
// secondary with nothing read or copied, and every file keeps its id.
func TestLayoutMovesASyncedLibrary(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	for range 2 { // the second reads the secondary's new copies
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced {
		t.Fatalf("secondary = %+v", s)
	}
	before := fileIDs(t, c)
	if len(before) != 3 {
		t.Fatalf("indexed %v", before)
	}
	unLayout(t, c, lib, sec)
	if _, err := os.Stat(filepath.Join(sec, "A/Album/01.flac")); err != nil {
		t.Fatal(err)
	}
	reads := readsUnder(c, "")
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if r := reads(); len(r) != 0 {
		t.Errorf("read %v again", r)
	}
	s := mirrorOf(t, c, "sec1")
	if s.State != MirrorSynced || s.Copies != 0 || s.Replaces != 0 || s.Deletes != 0 {
		t.Errorf("secondary = %+v, want synced with nothing copied", s)
	}
	after := fileIDs(t, c)
	if len(after) != len(before) {
		t.Errorf("index = %v, want %v under %s", after, before, library.MusicDir)
	}
	for p, id := range before {
		if after[p] != id {
			t.Errorf("%s: id %q, was %q", p, after[p], id)
		}
	}
	for _, d := range []string{lib, sec} {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != ".medialayer" && e.Name() != "audio" {
				t.Errorf("%s still has %s at its top", d, e.Name())
			}
		}
		for _, p := range []string{"A/Album/01.flac", "notes.txt", "Extras/59.txt"} {
			if _, err := os.Stat(filepath.Join(d, "audio/music", p)); err != nil {
				t.Error(err)
			}
		}
		trash, _ := filepath.Glob(filepath.Join(d, ".medialayer/trash/*"))
		if len(trash) != 0 {
			t.Errorf("%s trashed %v", d, trash)
		}
	}
	if n := movesAsked(c); n != 0 {
		t.Errorf("asked about %d moved files", n)
	}
	cat, err := library.LoadCatalog(c.catalogPath())
	if err != nil {
		t.Fatal(err)
	}
	for p, id := range before {
		if tr := cat.Tracks[id]; tr == nil || tr.Path != p {
			t.Errorf("Catalog track %s = %+v, want at %s", id, tr, p)
		}
	}
	// A third sync finds nothing to do.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if s := mirrorOf(t, c, "sec1"); s.State != MirrorSynced || s.Copies != 0 {
		t.Errorf("third sync: secondary = %+v", s)
	}
}

// A folder already in audio/music/ (a move cut short) moves a file at a
// time; a file at both places stops the move; a cloud that can't move
// files on its servers is left as it is.
func TestMoveToLayoutFallbacks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "A/x.flac"), []byte("x"))
	write(t, filepath.Join(dir, "A/Sub/z.flac"), []byte("z"))
	write(t, filepath.Join(dir, "audio/music/A/y.flac"), []byte("y"))
	write(t, filepath.Join(dir, "top.flac"), []byte("t"))
	write(t, filepath.Join(dir, ".medialayer/repo.json"), []byte("{}"))
	f, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	n, err := moveToLayout(ctx, f)
	if err != nil || n != 2 {
		t.Fatalf("moved %d (%v), want 2", n, err)
	}
	for _, p := range []string{"audio/music/A/x.flac", "audio/music/A/Sub/z.flac", "audio/music/A/y.flac", "audio/music/top.flac", ".medialayer/repo.json"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "A")); !os.IsNotExist(err) {
		t.Errorf("A is still there (%v)", err)
	}
	if n, err := moveToLayout(ctx, f); err != nil || n != 0 {
		t.Errorf("moved %d again (%v)", n, err)
	}

	write(t, filepath.Join(dir, "A/x.flac"), []byte("other"))
	if _, err := moveToLayout(ctx, f); err == nil || !strings.Contains(err.Error(), "both") {
		t.Errorf("err = %v, want both exist", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "audio/music/A/x.flac")); string(b) != "x" {
		t.Errorf("the moved file was written over: %q", b)
	}

	mem, err := fs.NewFs(ctx, ":memory:lib")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Mkdir(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := operations.Rcat(ctx, mem, "A/x.flac", io.NopCloser(strings.NewReader("x")), time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := moveToLayout(ctx, mem); err == nil || !strings.Contains(err.Error(), "can't move") {
		t.Errorf("memory: err = %v, want can't move", err)
	}
}

// A library inside this one stops the move, and so does a layout
// folder spelled in another case; a .DS_Store in audio/ doesn't.
func TestMoveToLayoutRefusesNestedAndMiscased(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "Backup/.medialayer/member.json"), []byte("{}"))
	write(t, filepath.Join(dir, "A/x.flac"), []byte("x"))
	f, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moveToLayout(ctx, f); err == nil || !strings.Contains(err.Error(), "Backup holds") {
		t.Fatalf("err = %v, want Backup holds a library", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "A/x.flac")); err != nil {
		t.Error(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "Backup")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "audio/.DS_Store"), []byte("finder"))
	if n, err := moveToLayout(ctx, f); err != nil || n != 1 {
		t.Fatalf("moved %d (%v), want 1", n, err)
	}
	if err := os.Rename(filepath.Join(dir, "audio"), filepath.Join(dir, "Audio")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "B/y.flac"), []byte("y"))
	if _, err := moveToLayout(ctx, f); err == nil || !strings.Contains(err.Error(), "rename Audio") {
		t.Errorf("err = %v, want rename Audio", err)
	}
}
