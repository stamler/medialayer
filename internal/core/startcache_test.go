package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// startLibrary is a library of two decodable FLACs, hashed and with
// their start cache entries filled by the hash pass after a sync.
func startLibrary(t *testing.T) (c *Core, lib string, files []index.FileToStart) {
	t.Helper()
	quietLease(t)
	old := startLength
	startLength = 50 * time.Millisecond // of the files' 113 ms
	t.Cleanup(func() { startLength = old })
	lib = t.TempDir()
	write(t, filepath.Join(lib, "audio/music/A/Album/01.flac"), encodedFLAC(t, "One", 1, 1024))
	write(t, filepath.Join(lib, "audio/music/A/Album/02.flac"), encodedFLAC(t, "Two", 2, 1024))
	c = newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 2 {
		t.Fatalf("files to start %+v %v", files, err)
	}
	return c, lib, files
}

func TestStartCacheFillsAndServes(t *testing.T) {
	c, lib, files := startLibrary(t)
	for _, f := range files {
		file, _ := os.ReadFile(filepath.Join(lib, f.Path))
		var calls int
		header, _, err := media.FLACHeader(func(off, n int64) ([]byte, error) {
			calls++
			return file[off:min(off+n, int64(len(file)))], nil
		}, int64(len(file)), media.MaxHeader)
		if err != nil {
			t.Fatal(err)
		}
		if f.AudioStart != int64(len(header)) {
			t.Fatalf("%s: audio start %d, want %d", f.Path, f.AudioStart, len(header))
		}
		entry, err := os.ReadFile(c.startPath(f.AudioSHA))
		if err != nil {
			t.Fatal(err)
		}
		if audio := len(file) - len(header); len(entry) >= audio || len(entry) < audio/4 {
			t.Fatalf("%s: entry of %d bytes for %d audio bytes", f.Path, len(entry), audio)
		}
	}

	f := files[0]
	file, _ := os.ReadFile(filepath.Join(lib, f.Path))
	var id string
	if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, f.Path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	get := func(rng string) (*http.Response, []byte, error) {
		req, _ := http.NewRequest("GET", c.Status().StreamBase+id+".flac", nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp, b, err
	}
	// The whole file: the entry's padded header, then the file's own bytes
	// from where its audio starts, decoding to the same samples.
	want, err := media.HashFLACAudio(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	for _, rng := range []string{"", "bytes=0-"} {
		resp, body, err := get(rng)
		if err != nil || len(body) != len(file) || !bytes.Equal(body[f.AudioStart:], file[f.AudioStart:]) {
			t.Fatalf("%q: status %d, %d of %d bytes, %v", rng, resp.StatusCode, len(body), len(file), err)
		}
		if got, err := media.HashFLACAudio(bytes.NewReader(body)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%q: decodes to %x (%v), want %x", rng, got, err, want)
		}
	}
	entry, _ := os.ReadFile(c.startPath(f.AudioSHA))
	held := f.AudioStart + int64(len(entry)-len(mustStartHeader(t, file, f.AudioStart)))
	// A probe, and a range inside the entry, need no source: they are
	// served with the source gone, the file's tags padded over.
	full := filepath.Join(lib, f.Path)
	if err := os.Rename(full, full+".away"); err != nil {
		t.Fatal(err)
	}
	c.stream.forgetAll()
	if resp, body, err := get("bytes=0-1"); resp.StatusCode != 206 || err != nil || string(body) != "fL" {
		t.Fatalf("probe: status %d, %q, %v", resp.StatusCode, body, err)
	}
	if resp, body, err := get(fmt.Sprintf("bytes=0-%d", held-1)); resp.StatusCode != 206 || err != nil ||
		!bytes.Equal(body[f.AudioStart:], file[f.AudioStart:held]) || bytes.Contains(body, []byte("TITLE=")) {
		t.Fatalf("inside the entry: status %d, %d bytes, %v", resp.StatusCode, len(body), err)
	}
	if err := os.Rename(full+".away", full); err != nil {
		t.Fatal(err)
	}
	// Ranges across the entry's end and past it come from the file.
	for _, r := range [][2]int64{{held - 100, held + 100}, {held + 5, int64(len(file)) - 1}} {
		resp, body, err := get(fmt.Sprintf("bytes=%d-%d", r[0], r[1]))
		if resp.StatusCode != 206 || err != nil || int64(len(body)) != r[1]-r[0]+1 {
			t.Fatalf("%v: status %d, %d bytes, %v", r, resp.StatusCode, len(body), err)
		}
		if !bytes.Equal(body, file[r[0]:r[1]+1]) {
			t.Fatalf("%v: not the file's bytes", r)
		}
	}

	// A file replaced with its size and time kept: the response ends at
	// the join, the entry is removed, and the next request streams the
	// file as it is.
	st, _ := os.Stat(filepath.Join(lib, f.Path))
	changed := bytes.Clone(file)
	changed[held-10] ^= 0xff
	write(t, filepath.Join(lib, f.Path), changed)
	if err := os.Chtimes(filepath.Join(lib, f.Path), st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, body, _ := get(""); len(body) >= len(file) {
		t.Fatalf("a stale entry served all %d bytes", len(body))
	}
	if _, err := os.Stat(c.startPath(f.AudioSHA)); !os.IsNotExist(err) {
		t.Fatalf("stale entry kept: %v", err)
	}
	if _, body, err := get(""); err != nil || !bytes.Equal(body, changed) {
		t.Fatalf("after: %d bytes, %v, not the file", len(body), err)
	}
}

func mustStartHeader(t *testing.T, file []byte, audioStart int64) []byte {
	t.Helper()
	h, err := media.FLACStartHeader(file[:audioStart])
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// The filler waits while a stream is served, and removes entries no
// track has.
func TestStartCacheFillerWaitsAndCleans(t *testing.T) {
	c, _, files := startLibrary(t)
	db := c.currentDB()
	for _, f := range files {
		if err := os.Remove(c.startPath(f.AudioSHA)); err != nil {
			t.Fatal(err)
		}
	}
	stray := filepath.Join(c.startDir(), "ab", "ab01")
	write(t, stray, []byte("x"))
	c.stream.active.Add(1)
	done := make(chan error, 1)
	go func() { done <- c.fillStarts(context.Background(), db) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(c.startPath(files[0].AudioSHA)); !os.IsNotExist(err) {
		t.Fatalf("filled while a stream was served: %v", err)
	}
	c.stream.active.Add(-1)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, err := os.Stat(c.startPath(f.AudioSHA)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("stray entry kept: %v", err)
	}
}

// An MP3's entry is its first audio bytes; served, its tags become an
// ID3v2 tag of padding of the same length, and from there on the bytes
// are the file's.
func TestStartCacheMP3(t *testing.T) {
	quietLease(t)
	old := startLength
	startLength = time.Second // of about 5 s
	t.Cleanup(func() { startLength = old })
	title := append([]byte("TIT2\x00\x00\x00\x04\x00\x00\x00One"), make([]byte, 300)...)
	n := len(title)
	file := append([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}, title...)
	audioStart := int64(len(file))
	r := rand.New(rand.NewSource(1))
	for range 200 { // MPEG-1 Layer III, 128 kb/s, 44.1 kHz: 417-byte frames
		frame := make([]byte, 417)
		r.Read(frame)
		copy(frame, []byte{0xff, 0xfb, 0x90, 0x00})
		file = append(file, frame...)
	}
	lib := t.TempDir()
	write(t, filepath.Join(lib, "audio/music/A/Album/01.mp3"), file)
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 1 || files[0].AudioStart != audioStart {
		t.Fatalf("files to start %+v %v, want audio from %d", files, err, audioStart)
	}
	entry, err := os.ReadFile(c.startPath(files[0].AudioSHA))
	if err != nil || len(entry) < 15_000 || len(entry) > 20_000 || !bytes.Equal(entry, file[audioStart:audioStart+int64(len(entry))]) {
		t.Fatalf("entry of %d bytes (%v), want the first second of audio", len(entry), err)
	}
	var id string
	if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(c.Status().StreamBase + id + ".mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if len(body) != len(file) || !bytes.Equal(body[audioStart:], file[audioStart:]) || !bytes.Equal(body[:3], []byte("ID3")) {
		t.Fatalf("served %d of %d bytes, not the file's audio", len(body), len(file))
	}
	if bytes.Contains(body[:audioStart], []byte("One")) {
		t.Fatal("served the file's own tags, not the entry's padding")
	}
}

// The same samples encoded two ways share an audio hash but not their
// bytes: neither gets an entry.
func TestStartCacheSkipsOneHashEncodedTwice(t *testing.T) {
	quietLease(t)
	lib := t.TempDir()
	write(t, filepath.Join(lib, "audio/music/A/Album/01.flac"), encodedFLAC(t, "One", 1, 1024))
	write(t, filepath.Join(lib, "audio/music/B/Album/01.flac"), encodedFLAC(t, "One", 1, 512))
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 2 || !bytes.Equal(files[0].AudioSHA, files[1].AudioSHA) {
		t.Fatalf("files to start %+v %v, want two of one hash", files, err)
	}
	if _, err := os.Stat(c.startPath(files[0].AudioSHA)); !os.IsNotExist(err) {
		t.Fatalf("an entry for both encodings: %v", err)
	}
	if err := c.fillStarts(context.Background(), c.currentDB()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.startPath(files[0].AudioSHA)); !os.IsNotExist(err) {
		t.Fatalf("an entry after the next pass: %v", err)
	}
}
