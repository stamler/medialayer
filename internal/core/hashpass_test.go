package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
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

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

func TestHashPassHashesEveryTrack(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t) // three FLACs that only have headers, so can't be decoded
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	for i := range 4 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Rip/%02d.flac", i)), encodedFLAC(t, "Track", int64(i), 4096))
	}
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	h := c.Status().AudioHashes
	if h == nil || h.Running || h.Total != 7 || h.Hashed != 4 || h.Failed != 3 {
		t.Fatalf("audio hashes = %+v, want 4 of 7 hashed and 3 failed", h)
	}
	db := c.currentDB()
	if total, hashed, err := db.AudioHashCounts(hashFormats...); err != nil || total != 7 || hashed != 4 {
		t.Fatalf("index has %d of %d hashed (%v)", hashed, total, err)
	}
	// The three that don't decode are marked damaged, with the reason and
	// when, and the pass doesn't download them again.
	if h.Damaged != 3 {
		t.Errorf("damaged = %d, want 3", h.Damaged)
	}
	rows, err := db.SQL().Query(`SELECT path, audio_error, audio_checked FROM file WHERE audio_error IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		var p, reason string
		var checked int64
		if err := rows.Scan(&p, &reason, &checked); err != nil {
			t.Fatal(err)
		}
		if reason == "" || checked < time.Now().Add(-time.Minute).UnixMilli() {
			t.Errorf("%s: damaged %q, checked %d", p, reason, checked)
		}
		n++
	}
	_ = rows.Close()
	if n != 3 {
		t.Errorf("%d files marked damaged, want 3", n)
	}
	if todo, _ := db.FilesToHash(hashFormats...); len(todo) != 0 {
		t.Errorf("%d files left to hash, want the damaged ones skipped", len(todo))
	}
	var checked int
	_ = db.SQL().QueryRow(`SELECT count(*) FROM file WHERE audio_sha256 IS NOT NULL AND audio_checked > 0`).Scan(&checked)
	if checked != 4 {
		t.Errorf("%d hashed files have audio_checked, want 4", checked)
	}
	if v, _ := db.Meta("dirty"); v != "1" {
		t.Errorf("index dirty = %q, want a new version due", v)
	}
	// The next sync publishes them, and its pass has nothing left but the
	// files that failed, which it doesn't try again.
	before, _ := metaInt(db, "version")
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	if after, _ := metaInt(c.currentDB(), "version"); after != before+1 {
		t.Errorf("version %d after %d, want a new one with the hashes", after, before)
	}
	if h := c.Status().AudioHashes; h == nil || h.Hashed != 4 || h.Failed != 3 || h.Damaged != 3 {
		t.Fatalf("second pass = %+v", h)
	}
	if v, _ := c.currentDB().Meta("dirty"); v == "1" {
		t.Error("a pass with nothing new marked the index changed")
	}
}

// slowLibrary adds n real FLACs to lib, and holds the hash pass before
// its first file until release is called, so it is still running when
// the test acts.
func slowLibrary(t *testing.T, c *Core, lib string, n int) (release func()) {
	t.Helper()
	for i := range n {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Slow/%03d.flac", i)), encodedFLAC(t, "Slow", int64(i), 4096))
	}
	gate := make(chan struct{})
	var once sync.Once
	c.hashFileHook = func() { <-gate }
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return release
}

func TestHashPassReportsCurrentFile(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	for i := range 3 {
		write(t, filepath.Join(lib, fmt.Sprintf("audio/music/Slow/%03d.flac", i)), encodedFLAC(t, "Slow", int64(i), 4096))
	}
	// Held before its second file: the first is the one it reports.
	at, gate := make(chan struct{}), make(chan struct{})
	calls := 0
	c.hashFileHook = func() {
		if calls++; calls == 2 {
			close(at)
			<-gate
		}
	}
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	select {
	case <-at:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass never reached its second file")
	}
	h := c.Status().AudioHashes
	close(gate)
	// The hook runs before a file is taken up: the pass's first file is
	// still the one shown, after the files the sync had already hashed.
	if h == nil || !h.Running || !strings.HasSuffix(h.Current, ".flac") || h.Total < 3 ||
		h.Position != h.Hashed+h.Damaged-1 {
		t.Fatalf("while running: %+v, want the first file being checked", h)
	}
	c.waitHashPass()
	if h := c.Status().AudioHashes; h == nil || h.Running || h.Current != "" || h.Position != 0 {
		t.Fatalf("after the pass: %+v, want no current file", h)
	}
}

func TestHashPassMakesMissingFileHashes(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	files := map[string][]byte{}
	for i := range 3 {
		p := fmt.Sprintf("audio/music/Rip/%02d.flac", i)
		files[p] = encodedFLAC(t, "Track", int64(i), 4096)
		write(t, filepath.Join(lib, p), files[p])
	}
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	// As on Proton, which lists no SHA-256: one file has its audio hash
	// already, the others nothing.
	db := c.currentDB()
	if _, err := db.SQL().Exec(`UPDATE file SET sha256 = NULL WHERE path LIKE 'audio/music/Rip/%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`UPDATE file SET audio_sha256 = NULL WHERE path != 'audio/music/Rip/00.flac'`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta("dirty", "0"); err != nil {
		t.Fatal(err)
	}
	// Forget the audio hashes this device kept, so the FLACs are decoded
	// again and summed as they are.
	c.mu.Lock()
	c.audioHashes = map[string]string{}
	c.mu.Unlock()
	if err := os.Remove(filepath.Join(c.dataDir, audioHashFile)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.startHashPassLocked()
	c.mu.Unlock()
	c.waitHashPass()
	if h := c.Status().AudioHashes; h == nil || h.FileHashed < 3 {
		t.Errorf("status = %+v, want 3 file hashes made", h)
	}
	if v, _ := db.Meta("dirty"); v != "1" {
		t.Errorf("dirty = %q, want the file hashes to go out with the next version", v)
	}
	for p, b := range files {
		var got []byte
		if err := db.SQL().QueryRow(`SELECT sha256 FROM file WHERE path = ?`, p).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := sha256.Sum256(b); !bytes.Equal(got, want[:]) {
			t.Errorf("%s: file hash %x, want %x", p, got, want)
		}
	}
	if todo, _ := db.FilesToHash(hashFormats...); len(todo) != 0 {
		t.Errorf("left to hash: %+v", todo)
	}
}

func TestJobStopsHashPassAndRestartsIt(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	release := slowLibrary(t, c, lib, 20)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.mu.Lock()
	if c.hash.cancel == nil {
		c.mu.Unlock()
		t.Fatal("no hash pass after a sync")
	}
	var stoppedInJob bool
	var hashedInJob int64 = -1
	err := c.startJobLocked(func(ctx context.Context) error {
		c.mu.Lock()
		stoppedInJob = c.hash.cancel == nil
		c.mu.Unlock()
		_, n, err := c.currentDB().AudioHashCounts(hashFormats...)
		hashedInJob = n
		// No pass write lands while the job runs.
		for range 20 {
			if _, m, _ := c.currentDB().AudioHashCounts(hashFormats...); m != n {
				return fmt.Errorf("hashes went from %d to %d during the job", n, m)
			}
		}
		return err
	})
	done := c.jobDone
	c.mu.Unlock()
	release()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if st := c.Status(); st.Job.Phase != PhaseDone || !stoppedInJob || hashedInJob < 0 {
		t.Fatalf("job = %+v, pass stopped in job: %v", st.Job, stoppedInJob)
	}
	// The pass starts again after the job and finishes the library.
	c.waitHashPass()
	if _, n, _ := c.currentDB().AudioHashCounts(hashFormats...); n != 20 {
		t.Fatalf("%d of 20 hashed after the pass started again", n)
	}
}

func TestCloseWaitsForHashPass(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	release := slowLibrary(t, c, lib, 20)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	// A job stops the pass, then Close comes while it may still be ending.
	c.mu.Lock()
	done := c.hash.done
	c.stopHashPassLocked()
	c.mu.Unlock()
	go func() { time.Sleep(50 * time.Millisecond); release() }()
	if done == nil {
		t.Fatal("no hash pass after a sync")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("Close returned while the hash pass ran")
	}
}

func TestOldAudioHashesAreCleared(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.sqlite")
	db, err := index.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`INSERT INTO file (id, path, size, mtime, format, audio_sha256) VALUES ('a', 'a.flac', 1, 1, 'flac', x'00')`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta("audio_hash_version", "1"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if db, err = index.Open(p); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if total, hashed, err := db.AudioHashCounts("flac"); err != nil || total != 1 || hashed != 0 {
		t.Fatalf("%d of %d hashed (%v), want the old hash cleared", hashed, total, err)
	}
	if v, _ := db.Meta("audio_hash_version"); v != index.AudioHashVersion {
		t.Fatalf("audio_hash_version = %q", v)
	}
}

func TestAudioMarksClearedWithFileAndVersion(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.sqlite")
	db, err := index.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	f := index.File{Path: "a.flac", Size: 10, MTime: 1000, Info: &media.Info{Format: "flac"}}
	if _, err := db.PutFile(f); err != nil {
		t.Fatal(err)
	}
	damaged := func() int64 {
		n, err := db.AudioDamagedCount("flac")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if ok, err := db.SetAudioError("a.flac", 10, 1000, "bad frame"); err != nil || !ok {
		t.Fatalf("SetAudioError = %v, %v", ok, err)
	}
	if damaged() != 1 {
		t.Fatal("not marked damaged")
	}
	// A hash made later (by the host helper, say) clears the mark.
	if ok, err := db.SetAudioSHA("a.flac", 10, 1000, make([]byte, 32)); err != nil || !ok || damaged() != 0 {
		t.Fatalf("SetAudioSHA = %v, %v; damaged %d", ok, err, damaged())
	}
	// A hash an older release recorded beside the mark wins.
	if _, err := db.SetAudioError("a.flac", 10, 1000, "bad frame"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`UPDATE file SET audio_sha256 = x'00'`); err != nil || damaged() != 0 {
		t.Fatalf("a hashed file counts as damaged (%v)", err)
	}
	// A file indexed again loses it.
	if _, err := db.SetAudioError("a.flac", 10, 1000, "bad frame"); err != nil {
		t.Fatal(err)
	}
	f.Size = 11
	if _, err := db.PutFile(f); err != nil {
		t.Fatal(err)
	}
	var checked sql.NullInt64
	_ = db.SQL().QueryRow(`SELECT audio_checked FROM file`).Scan(&checked)
	if damaged() != 0 || checked.Valid {
		t.Fatal("a changed file kept its damage mark")
	}
	// So does every file when the hash version changes.
	if _, err := db.SetAudioError("a.flac", 11, 1000, "bad frame"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta("audio_hash_version", "1"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if db, err = index.Open(p); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if damaged() != 0 {
		t.Fatal("a new hash version kept the damage mark")
	}
}

func TestOldIndexGetsAudioColumns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.sqlite")
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	// The file table as it was before the damage marks.
	if _, err := raw.Exec(`CREATE TABLE file (id TEXT PRIMARY KEY, path TEXT NOT NULL UNIQUE,
		size INTEGER NOT NULL, mtime INTEGER NOT NULL, sha256 BLOB, audio_sha256 BLOB, format TEXT NOT NULL,
		duration_ms INTEGER, sample_rate INTEGER, bit_depth INTEGER, channels INTEGER, header_pack TEXT,
		header_offset INTEGER, header_length INTEGER, missing INTEGER NOT NULL DEFAULT 0);
		INSERT INTO file (id, path, size, mtime, format, audio_sha256) VALUES ('a', 'a.flac', 1, 1, 'flac', x'00');
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO meta VALUES ('schema_version', '1'), ('audio_hash_version', '` + index.AudioHashVersion + `');`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	db, err := index.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ok, err := db.SetAudioError("a.flac", 1, 1, "bad"); err != nil || !ok {
		t.Fatalf("SetAudioError on an old index = %v, %v", ok, err)
	}
}

func TestReadErrorIsNotDamage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.flac")
	write(t, bad, []byte("fLaC not really"))
	good := encodedFLAC(t, "Cut", 1, 4096)
	write(t, filepath.Join(dir, "cut.flac"), good)
	f, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.NewObject(ctx, "bad.flac")
	if err != nil {
		t.Fatal(err)
	}
	var d *audioDamage
	if _, err := hashAudio(ctx, o); !errors.As(err, &d) {
		t.Errorf("a file that isn't FLAC: %v, want damage", err)
	}
	o, err = f.NewObject(ctx, "cut.flac")
	if err != nil {
		t.Fatal(err)
	}
	// The connection drops halfway through.
	cut := failingObject{Object: o, after: int64(len(good) / 2)}
	if _, err := hashAudio(ctx, cut); err == nil || errors.As(err, &d) {
		t.Errorf("a read that failed: %v, want an error that isn't damage", err)
	}
	// The body ends early without an error.
	short := failingObject{Object: o, after: int64(len(good) / 2), clean: true}
	if _, err := hashAudio(ctx, short); err == nil || errors.As(err, &d) {
		t.Errorf("a body that ended early: %v, want an error that isn't damage", err)
	}
	if sha, err := hashAudio(ctx, o); err != nil || len(sha) != 32 {
		t.Errorf("the whole file: %x, %v", sha, err)
	}
	// Read whole, a FLAC gives its file hash too, ID3v1 tag and all.
	tagged := append(bytes.Clone(good), append([]byte("TAG"), make([]byte, 125)...)...)
	write(t, filepath.Join(dir, "tagged.flac"), tagged)
	if o, err = f.NewObject(ctx, "tagged.flac"); err != nil {
		t.Fatal(err)
	}
	if _, file, err := hashAudioSum(ctx, o, true); err != nil || !bytes.Equal(file, sha256Of(tagged)) {
		t.Errorf("tagged FLAC: file hash %x, %v", file, err)
	}
	// A flipped bit in the audio is damage, and the reason says where.
	flipped := bytes.Clone(good)
	flipped[len(flipped)*3/4] ^= 0x10
	write(t, filepath.Join(dir, "flipped.flac"), flipped)
	if o, err = f.NewObject(ctx, "flipped.flac"); err != nil {
		t.Fatal(err)
	}
	if _, err := hashAudio(ctx, o); !errors.As(err, &d) || !strings.Contains(err.Error(), "decode FLAC at 0:") {
		t.Errorf("a flipped bit: %v, want damage that says where", err)
	}
}

// failingObject's reads fail after `after` bytes, or just end if clean.
type failingObject struct {
	fs.Object
	after int64
	clean bool
}

func (o failingObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	rc, err := o.Object.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	var r io.Reader = io.LimitReader(rc, o.after)
	if !o.clean {
		r = io.MultiReader(r, errReader{})
	}
	return struct {
		io.Reader
		io.Closer
	}{r, rc}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestIndexAndHashALAC(t *testing.T) {
	quietLease(t)
	c, lib, _ := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries = nil
	c.mu.Unlock()
	for name, to := range map[string]string{
		"alac16-tagged.m4a": "audio/music/M4A/01.m4a", "flac16.flac": "audio/music/M4A/same.flac", "aac-tagged.m4a": "audio/music/M4A/02.m4a",
		"alac16-mono.mp4": "audio/music/M4A/03.mp4", "alac16.caf": "audio/music/M4A/04.caf",
		"flac16.oga": "audio/music/M4A/05.oga", "opus.ogg": "audio/music/M4A/06.ogg",
	} {
		b, err := os.ReadFile(filepath.Join("..", "media", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(lib, to), b)
	}
	// PCM in CAF isn't a track MediaLayer reads: skipped, not a failure.
	pcm, err := os.ReadFile(filepath.Join("..", "media", "testdata", "alac16.caf"))
	if err != nil {
		t.Fatal(err)
	}
	copy(pcm[bytes.Index(pcm, []byte("desc"))+20:], "lpcm")
	write(t, filepath.Join(lib, "audio/music/M4A", "pcm.caf"), pcm)
	if st := runSync(t, c); st.Job.Phase != PhaseDone || st.Job.Failed != 0 {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	db := c.currentDB().SQL()
	var format, title string
	var bits int
	if err := db.QueryRow(`SELECT f.format, f.bit_depth, t.value FROM file f JOIN tag t ON t.file_id = f.id AND t.key = 'TITLE'
		WHERE f.path = 'audio/music/M4A/01.m4a'`).Scan(&format, &bits, &title); err != nil || format != "m4a" || bits != 16 || title != "A Title" {
		t.Fatalf("01.m4a indexed as %q, %d bits, %q (%v)", format, bits, title, err)
	}
	var art int
	_ = db.QueryRow(`SELECT count(*) FROM file_art a JOIN file f ON f.id = a.file_id WHERE f.path = 'audio/music/M4A/01.m4a'`).Scan(&art)
	if art != 1 {
		t.Errorf("01.m4a has %d covers", art)
	}
	hashes := map[string]string{}
	rows, err := db.Query(`SELECT path, hex(audio_sha256) FROM file WHERE path LIKE 'audio/music/M4A/%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p, h string
		_ = rows.Scan(&p, &h)
		hashes[p] = h
	}
	_ = rows.Close()
	if err := db.QueryRow(`SELECT f.format, f.bit_depth, t.value FROM file f JOIN tag t ON t.file_id = f.id AND t.key = 'TITLE'
		WHERE f.path = 'audio/music/M4A/04.caf'`).Scan(&format, &bits, &title); err != nil || format != "caf" || bits != 16 || title != "A Title" {
		t.Fatalf("04.caf indexed as %q, %d bits, %q (%v)", format, bits, title, err)
	}
	if err := db.QueryRow(`SELECT f.format, f.sample_rate FROM file f WHERE f.path = 'audio/music/M4A/06.ogg'`).Scan(&format, &bits); err != nil ||
		format != "opus" || bits != 48000 || hashes["audio/music/M4A/06.ogg"] == "" {
		t.Fatalf("06.ogg indexed as %q at %d Hz, hash %q (%v)", format, bits, hashes["audio/music/M4A/06.ogg"], err)
	}
	if len(hashes) != 7 || hashes["audio/music/M4A/05.oga"] != hashes["audio/music/M4A/same.flac"] || hashes["audio/music/M4A/01.m4a"] == "" || hashes["audio/music/M4A/01.m4a"] != hashes["audio/music/M4A/same.flac"] ||
		hashes["audio/music/M4A/04.caf"] != hashes["audio/music/M4A/same.flac"] ||
		hashes["audio/music/M4A/02.m4a"] == "" || hashes["audio/music/M4A/03.mp4"] == "" {
		t.Fatalf("hashes = %v, want ALAC and FLAC of the same audio to match", hashes)
	}
}

func sha256Of(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}
