package core

import (
	"bytes"
	"context"
	"encoding/binary"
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
		entry, err := os.ReadFile(c.startPath(f.AudioSHA, f.Format))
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
	held := int64(len(startPrefix(t, c, f)))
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
	if _, err := os.Stat(c.startPath(f.AudioSHA, f.Format)); !os.IsNotExist(err) {
		t.Fatalf("stale entry kept: %v", err)
	}
	if _, body, err := get(""); err != nil || !bytes.Equal(body, changed) {
		t.Fatalf("after: %d bytes, %v, not the file", len(body), err)
	}
}

// startPrefix returns the bytes f's entry serves from the file's start.
func startPrefix(t *testing.T, c *Core, f index.FileToStart) []byte {
	t.Helper()
	e, err := c.loadStart(index.FileLocation{Path: f.Path, Size: f.Size, Format: f.Format, AudioSHA: f.AudioSHA, AudioStart: f.AudioStart})
	if err != nil {
		t.Fatal(err)
	}
	return e.prefix()
}

// The filler waits while a stream is served, and removes entries no
// track has.
func TestStartCacheFillerWaitsAndCleans(t *testing.T) {
	c, _, files := startLibrary(t)
	db := c.currentDB()
	for _, f := range files {
		if err := os.Remove(c.startPath(f.AudioSHA, f.Format)); err != nil {
			t.Fatal(err)
		}
	}
	stray := filepath.Join(c.startDir(), "ab", "ab01")
	write(t, stray, []byte("x"))
	c.stream.active.Add(1)
	done := make(chan error, 1)
	go func() { done <- c.fillStarts(context.Background(), db) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(c.startPath(files[0].AudioSHA, files[0].Format)); !os.IsNotExist(err) {
		t.Fatalf("filled while a stream was served: %v", err)
	}
	c.stream.active.Add(-1)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, err := os.Stat(c.startPath(f.AudioSHA, f.Format)); err != nil {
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
	prefix := startPrefix(t, c, files[0])
	if n := len(prefix) - int(audioStart); n < 15_000 || n > 20_000 || !bytes.Equal(prefix[audioStart:], file[audioStart:len(prefix)]) {
		t.Fatalf("entry of %d audio bytes, want the first second of audio", n)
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
	if _, err := os.Stat(c.startPath(files[0].AudioSHA, files[0].Format)); !os.IsNotExist(err) {
		t.Fatalf("an entry for both encodings: %v", err)
	}
	if err := c.fillStarts(context.Background(), c.currentDB()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.startPath(files[0].AudioSHA, files[0].Format)); !os.IsNotExist(err) {
		t.Fatalf("an entry after the next pass: %v", err)
	}
}

// Files played decoded (Ogg, 32-bit FLAC, FLAC in Ogg, the tracks of a
// cue sheet) decode the same from their entries as from the source, and,
// with entries that hold all of them, with the source gone.
func TestStartCacheDecoded(t *testing.T) {
	quietLease(t)
	old := startLength
	t.Cleanup(func() { startLength = old })
	startLength = 50 * time.Millisecond
	lib := t.TempDir()
	for name, to := range map[string]string{"vorbis.ogg": "O/vorbis.ogg", "opus.opus": "O/opus.opus", "flac32.flac": "F/32.flac",
		"flac16.oga": "F/16.oga", "flac16.flac": "CD/Album.flac"} {
		b, err := os.ReadFile(filepath.Join("..", "media", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(lib, "audio/music", to), b)
	}
	write(t, filepath.Join(lib, "audio/music/CD/Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 02 AUDIO\nINDEX 01 00:00:20\n"))
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 5 {
		t.Fatalf("files to start %+v %v", files, err)
	}
	var urls []string
	for _, f := range files {
		if _, err := os.Stat(c.startPath(f.AudioSHA, f.Format)); err != nil || f.AudioStart < 0 {
			t.Fatalf("%s: no entry (%v), audio start %d", f.Path, err, f.AudioStart)
		}
		if f.Parts == 0 {
			urls = append(urls, f.ID+".wav")
		}
		for n := 1; n <= f.Parts; n++ {
			urls = append(urls, index.PartID(f.ID, n)+".wav")
		}
	}
	if len(urls) != 6 {
		t.Fatalf("urls %v, want 4 files and 2 tracks", urls)
	}
	get := func(u string) []byte {
		t.Helper()
		resp, err := http.Get(c.Status().StreamBase + u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: status %d, %v", u, resp.StatusCode, err)
		}
		return b
	}
	fromEntries := map[string][]byte{}
	for _, u := range urls {
		fromEntries[u] = get(u)
	}
	if err := os.RemoveAll(c.startDir()); err != nil {
		t.Fatal(err)
	}
	c.stream.forgetAll()
	for _, u := range urls {
		if want := get(u); !bytes.Equal(fromEntries[u], want) {
			t.Errorf("%s: %d bytes from the entry, %d from the source, not the same", u, len(fromEntries[u]), len(want))
		}
	}

	// Entries of whole tracks need no source.
	startLength = time.Hour
	if err := c.fillStarts(context.Background(), c.currentDB()); err != nil {
		t.Fatal(err)
	}
	away := lib + ".away"
	if err := os.Rename(lib, away); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(away, lib) })
	c.stream.forgetAll()
	for _, u := range urls {
		if b := get(u); !bytes.Equal(b, fromEntries[u]) {
			t.Errorf("%s with the source gone: %d bytes, want %d", u, len(b), len(fromEntries[u]))
		}
	}
}

// MP4 and CAF entries keep the file's layout without its tags: served
// whole, a request gets the file's audio and boxes, and one past the
// audio (an MP4's moov at the end) the entry's copy, without the source.
func TestStartCacheMP4AndCAF(t *testing.T) {
	quietLease(t)
	old := startLength
	startLength = 50 * time.Millisecond
	t.Cleanup(func() { startLength = old })
	lib := t.TempDir()
	// alac16-tagged.m4a has its moov after the audio, aac-remux.m4a before.
	for to, name := range map[string]string{"01.m4a": "alac16-tagged.m4a", "02.m4a": "aac-remux.m4a", "03.caf": "alac24-51.caf"} {
		b, err := os.ReadFile(filepath.Join("..", "media", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(lib, "audio/music/A/Album", to), b)
	}
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 3 {
		t.Fatalf("files to start %+v %v", files, err)
	}
	tails := 0
	get := func(id, ext, rng string) []byte {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, c.Status().StreamBase+id+"."+ext, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatalf("%s: status %d, %v", rng, resp.StatusCode, err)
		}
		return body
	}
	for _, f := range files {
		path := filepath.Join(lib, f.Path)
		file, _ := os.ReadFile(path)
		if f.AudioStart <= 0 {
			t.Fatalf("%s: audio start %d", f.Path, f.AudioStart)
		}
		e, err := c.loadStart(index.FileLocation{Path: f.Path, Size: f.Size, Format: f.Format, AudioSHA: f.AudioSHA, AudioStart: f.AudioStart})
		if err != nil {
			t.Fatal(err)
		}
		prefix := e.prefix()
		if len(prefix) <= int(f.AudioStart) || !bytes.Equal(prefix[f.AudioStart:], file[f.AudioStart:len(prefix)]) {
			t.Fatalf("%s: entry of %d bytes doesn't hold the audio's start", f.Path, len(prefix))
		}
		var id string
		if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, f.Path).Scan(&id); err != nil {
			t.Fatal(err)
		}
		body := get(id, f.Format, "")
		if len(body) != len(file) || !bytes.Equal(body[f.AudioStart:], file[f.AudioStart:]) {
			t.Fatalf("%s: served %d of %d bytes, not the file", f.Path, len(body), len(file))
		}
		if bytes.Contains(body[:f.AudioStart], []byte("IHDR")) || f.Format == "caf" && bytes.Contains(body[:f.AudioStart], []byte("Lavf")) {
			t.Fatalf("%s: served the file's own picture or tags", f.Path)
		}
		if err := os.Rename(path, path+".away"); err != nil {
			t.Fatal(err)
		}
		if b := get(id, f.Format, fmt.Sprintf("bytes=0-%d", len(prefix)-1)); !bytes.Equal(b, prefix) {
			t.Fatalf("%s: without the source served %d bytes, want the entry's %d", f.Path, len(b), len(prefix))
		}
		if last := e.pieces[len(e.pieces)-1]; last.Off > 0 {
			b := get(id, f.Format, fmt.Sprintf("bytes=%d-", last.Off))
			if !bytes.Equal(b, last.B) || bytes.Contains(b, []byte("IHDR")) {
				t.Fatalf("%s: without the source served %d bytes past the audio, want the entry's %d", f.Path, len(b), len(last.B))
			}
			tails++
		}
		if err := os.Rename(path+".away", path); err != nil {
			t.Fatal(err)
		}
	}
	if tails != 2 { // the moov of 01.m4a, the pakt of 03.caf
		t.Errorf("%d entries with a moov or chunk after the audio, want 2", tails)
	}
}

// A damaged entry is refused before it is laid out.
func TestDecodeStartRefusesDamage(t *testing.T) {
	free := append([]byte{0, 0, 0, 8, 'f', 't', 'y', 'p'}, 0x78, 0, 0, 8, 'f', 'r', 'e', 'e')
	free = append(free, 0, 0, 0, 8, 'm', 'd', 'a', 't')
	for name, c := range map[string]struct {
		b                []byte
		format           string
		audioStart, size int64
	}{
		"a piece past the end":     {encodeStart(nil, []media.Piece{{Off: 90, B: make([]byte, 20)}}, 0), "vorbis", 0, 100},
		"an offset that overflows": {append(binary.AppendUvarint([]byte{0}, 1<<63), 1, 0), "vorbis", 0, 100},
		"a 2 GB free box":          {encodeStart(free, nil, 0x78000018), "m4a", 0x78000018, 0x80000000},
		"a header too long":        {[]byte{9, 1}, "flac", 4, 100},
	} {
		if _, err := decodeStart(c.b, c.format, c.audioStart, c.size); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A decoded track starts from its entry, and goes on from the source
// where the entry ends; with the source gone, it plays what the entry
// holds and is cut short, not silent to its end. The tracks of a cue
// sheet start far into the file, found by bisection.
func TestStartCacheDecodedHandsOff(t *testing.T) {
	quietLease(t)
	old := startLength
	t.Cleanup(func() { startLength = old })
	startLength = time.Second
	lib := t.TempDir()
	file := longFLAC(t, "Album", 1, 4096, 30*44100) // 30 s, 5 MB
	write(t, filepath.Join(lib, "audio/music/CD/Album.flac"), file)
	write(t, filepath.Join(lib, "audio/music/CD/Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 02 AUDIO\nINDEX 01 00:20:00\n"))
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 1 || files[0].Parts != 2 {
		t.Fatalf("files to start %+v %v", files, err)
	}
	f := files[0]
	st, err := os.Stat(c.startPath(f.AudioSHA, f.Format))
	if err != nil || st.Size() > 1<<20 {
		t.Fatalf("entry %v, want about 2 s of two tracks", err)
	}
	get := func(u string) ([]byte, error) {
		t.Helper()
		resp, err := http.Get(c.Status().StreamBase + u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}
	c.stream.forgetAll()
	whole := map[int][]byte{}
	for n := 1; n <= 2; n++ {
		b, err := get(index.PartID(f.ID, n) + ".wav")
		if err != nil || len(b) < 10*44100*4 {
			t.Fatalf("track %d: %d bytes, %v", n, len(b), err)
		}
		whole[n] = b
	}
	away := lib + ".away"
	if err := os.Rename(lib, away); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(away, lib) })
	c.stream.forgetAll()
	for n := 1; n <= 2; n++ {
		b, err := get(index.PartID(f.ID, n) + ".wav")
		if err == nil || len(b) < 44100*4 || len(b) >= len(whole[n]) || !bytes.Equal(b, whole[n][:len(b)]) {
			t.Errorf("track %d with the source gone: %d of %d bytes (%v), want its first second, cut short", n, len(b), len(whole[n]), err)
		}
	}
}

// A file played as it is and a copy a cue sheet splits share an entry,
// which starts both: the file, and each of the copy's tracks.
func TestStartCacheSharedByCueCopy(t *testing.T) {
	quietLease(t)
	old := startLength
	t.Cleanup(func() { startLength = old })
	startLength = time.Second
	lib := t.TempDir()
	file := longFLAC(t, "Album", 1, 4096, 30*44100)
	write(t, filepath.Join(lib, "audio/music/A/Album.flac"), file)
	write(t, filepath.Join(lib, "audio/music/B/Album.flac"), file)
	write(t, filepath.Join(lib, "audio/music/B/Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 02 AUDIO\nINDEX 01 00:20:00\n"))
	c := newTestCore(t, lib)
	if st := runSync(t, c); st.Job.Phase != PhaseDone {
		t.Fatalf("job = %+v", st.Job)
	}
	c.waitHashPass()
	files, err := c.currentDB().FilesToStart()
	if err != nil || len(files) != 2 || files[0].Parts != 0 || files[1].Parts != 2 || files[0].AudioStart < 0 || files[1].AudioStart < 0 {
		t.Fatalf("files to start %+v %v", files, err)
	}
	away := lib + ".away"
	if err := os.Rename(lib, away); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(away, lib) })
	c.stream.forgetAll()
	get := func(u, rng string) []byte {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, c.Status().StreamBase+u, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return b
	}
	a := files[0]
	if b := get(a.ID+".flac", "bytes=0-65535"); len(b) != 65536 || !bytes.Equal(b[a.AudioStart:], file[a.AudioStart:65536]) {
		t.Errorf("the file with the source gone: %d bytes, not its start", len(b))
	}
	for n := 1; n <= 2; n++ {
		if b := get(index.PartID(files[1].ID, n)+".wav", ""); len(b) < 44100*4 {
			t.Errorf("track %d with the source gone: %d bytes, want its first second", n, len(b))
		}
	}
}
