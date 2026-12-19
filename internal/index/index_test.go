package index

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/media"
)

func addedAt(t *testing.T, d *DB, path string) sql.NullInt64 {
	t.Helper()
	var v sql.NullInt64
	if err := d.db.QueryRow(`SELECT added_at FROM file WHERE path = ?`, path).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A file gets added_at when it is first indexed, and keeps it when it is
// indexed again or moved.
func TestAddedAtKeptAcrossReindexAndMove(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	before := time.Now().UnixMilli()
	id, err := d.PutFile(File{Path: "a.flac", Size: 1, MTime: 1, Info: &media.Info{Format: "flac"}})
	if err != nil {
		t.Fatal(err)
	}
	first := addedAt(t, d, "a.flac")
	if !first.Valid || first.Int64 < before || first.Int64 > time.Now().UnixMilli() {
		t.Fatalf("added_at %v, want about now", first)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := d.PutFile(File{Path: "a.flac", Size: 2, MTime: 2, Info: &media.Info{Format: "flac"}}); err != nil {
		t.Fatal(err)
	}
	if got := addedAt(t, d, "a.flac"); got != first {
		t.Fatalf("after reindex added_at %v, want %v", got, first)
	}
	if err := d.MoveFile(id, "b.flac"); err != nil {
		t.Fatal(err)
	}
	if got := addedAt(t, d, "b.flac"); got != first {
		t.Fatalf("after move added_at %v, want %v", got, first)
	}
}

// An index made before added_at gets the column on open, with every
// existing file stamped once; a file indexed later gets its own time.
func TestAddedAtBackfill(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index.db")
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO meta VALUES ('schema_version', '1'), ('audio_hash_version', '` + AudioHashVersion + `');
		CREATE TABLE file (id TEXT PRIMARY KEY, path TEXT NOT NULL UNIQUE, size INTEGER NOT NULL,
		  mtime INTEGER NOT NULL, sha256 BLOB, audio_sha256 BLOB, format TEXT NOT NULL, duration_ms INTEGER,
		  sample_rate INTEGER, bit_depth INTEGER, channels INTEGER, header_pack TEXT, header_offset INTEGER,
		  header_length INTEGER, missing INTEGER NOT NULL DEFAULT 0);
		INSERT INTO file (id, path, size, mtime, format) VALUES ('1', 'old1.flac', 1, 1, 'flac'), ('2', 'old2.flac', 1, 1, 'flac');`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	before := time.Now().UnixMilli()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	stamp := addedAt(t, d, "old1.flac")
	if !stamp.Valid || stamp.Int64 < before || stamp.Int64 > time.Now().UnixMilli() {
		t.Fatalf("backfilled added_at %v, want about now", stamp)
	}
	if got := addedAt(t, d, "old2.flac"); got != stamp {
		t.Fatalf("old2 added_at %v, want %v", got, stamp)
	}
	if v, _ := d.Meta("files_dirty"); v != "1" {
		t.Fatalf("files_dirty %q after backfill, want 1", v)
	}
	// A row an older release writes has no added_at; the next open
	// stamps it and leaves the others alone.
	if _, err := d.db.Exec(`INSERT INTO file (id, path, size, mtime, format) VALUES ('3', 'older.flac', 1, 1, 'flac')`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	// Opening again, as a resumed import does, changes nothing.
	time.Sleep(5 * time.Millisecond)
	d, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := addedAt(t, d, "old1.flac"); got != stamp {
		t.Fatalf("after reopen added_at %v, want %v", got, stamp)
	}
	if got := addedAt(t, d, "older.flac"); !got.Valid || got.Int64 <= stamp.Int64 {
		t.Fatalf("older-release row added_at %v, want after %v", got, stamp)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := d.PutFile(File{Path: "new.flac", Size: 1, MTime: 1, Info: &media.Info{Format: "flac"}}); err != nil {
		t.Fatal(err)
	}
	if got := addedAt(t, d, "new.flac"); !got.Valid || got.Int64 <= stamp.Int64 {
		t.Fatalf("new file added_at %v, want after %v", got, stamp)
	}
}

// Tag values read before RepairText existed are repaired once, on open.
func TestOpenRepairsStoredTagText(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.PutFile(File{Path: "a.mp3", Size: 1, MTime: 1, Info: &media.Info{Format: "mp3",
		Tags: []media.Tag{{Key: "TITLE", Value: "x"}, {Key: "ARTIST", Value: "Gérard"}}}})
	if err != nil {
		t.Fatal(err)
	}
	// As an older release stored it, before any repair.
	if _, err := d.db.Exec(`UPDATE tag SET value = 'Íàñ íå äîãîíÿò' WHERE key = 'TITLE'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(`DELETE FROM meta WHERE key IN ('text_repair_version', 'dirty', 'files_dirty')`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	if d, err = Open(p); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tags, err := d.FileTags(id)
	if err != nil {
		t.Fatal(err)
	}
	want := []media.Tag{{Key: "TITLE", Value: "Нас не догонят"}, {Key: "ARTIST", Value: "Gérard"}}
	if len(tags) != 2 || tags[0] != want[0] || tags[1] != want[1] {
		t.Errorf("tags = %v, want %v", tags, want)
	}
	if v, _ := d.Meta("files_dirty"); v != "1" {
		t.Errorf("files_dirty = %q, want 1", v)
	}
	if v, _ := d.Meta("text_repair_version"); v != media.TextRepairVersion {
		t.Errorf("text_repair_version = %q", v)
	}
}

// A file's audio start is stored once it has a hash, lists it among the
// files to start, comes back from Locate, and is cleared when the file is
// indexed again.
func TestAudioStart(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id, err := d.PutFile(File{Path: "a.flac", Size: 10, MTime: 5000, Info: &media.Info{Format: "flac", BitDepth: 16}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutFile(File{Path: "b.flac", Size: 10, MTime: 5000, Info: &media.Info{Format: "flac", BitDepth: 32}}); err != nil {
		t.Fatal(err)
	}
	if l, err := d.Locate(id, "r"); err != nil || l.AudioSHA != nil || l.AudioStart != -1 {
		t.Fatalf("before: %+v %v", l, err)
	}
	sha := make([]byte, 32)
	sha[0] = 7
	for _, p := range []string{"a.flac", "b.flac"} {
		if ok, err := d.SetAudioSHA(p, 10, 5000, sha); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	files, err := d.FilesToStart()
	if err != nil || len(files) != 2 || files[0].Path != "a.flac" || files[0].AudioStart != -1 || files[0].ID != id ||
		files[0].BitDepth != 16 || files[1].BitDepth != 32 || files[0].Parts != 0 {
		t.Fatalf("files to start %+v %v, want a.flac and b.flac", files, err)
	}
	if ok, err := d.SetAudioStart("a.flac", 10, 6000, 42); ok || err != nil {
		t.Fatalf("another time: %v %v", ok, err)
	}
	if ok, err := d.SetAudioStart("a.flac", 10, 5000, 42); !ok || err != nil {
		t.Fatalf("stored: %v %v", ok, err)
	}
	if ok, err := d.SetAudioStart("a.flac", 10, 5000, 42); ok || err != nil {
		t.Fatalf("the same again changed the row: %v %v", ok, err)
	}
	if l, err := d.Locate(id, "r"); err != nil || l.AudioSHA[0] != 7 || l.AudioStart != 42 {
		t.Fatalf("after: %+v %v", l, err)
	}
	// New tracks from a cue sheet: the entry is filled again, with their starts.
	if err := d.SetParts(id, "v1", []media.CuePart{{Number: 1, End: -1}}); err != nil {
		t.Fatal(err)
	}
	if l, err := d.Locate(id, "r"); err != nil || l.AudioStart != -1 {
		t.Fatalf("after new tracks: %+v %v", l, err)
	}
	if _, err := d.PutFile(File{Path: "a.flac", Size: 11, MTime: 6000, Info: &media.Info{Format: "flac", BitDepth: 16}}); err != nil {
		t.Fatal(err)
	}
	if l, err := d.Locate(id, "r"); err != nil || l.AudioSHA != nil || l.AudioStart != -1 {
		t.Fatalf("indexed again: %+v %v", l, err)
	}
}
