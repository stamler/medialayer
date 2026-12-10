package core

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// A cue sheet beside a FLAC file splits it into tracks: the index lists
// them, the stream server plays each as the samples the sheet places it
// at, and changing or removing the sheet places them again.
func TestCueSheetSplitsAFile(t *testing.T) {
	ctx := context.Background()
	lib := writeLibrary(t, nil)
	b, err := os.ReadFile(filepath.Join("..", "media", "testdata", "flac32.flac"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(lib, "audio/music/CD")
	write(t, filepath.Join(dir, "Album.flac"), b)
	write(t, filepath.Join(dir, "Other.flac"), b) // no sheet names it
	c := newTestCore(t, lib)
	if err := c.index(ctx, c.fsys); err != nil {
		t.Fatal(err)
	}
	db := c.currentDB()
	var id string
	var durationMS int64
	if err := db.SQL().QueryRow(`SELECT id, duration_ms FROM file WHERE path = ?`, "audio/music/CD/Album.flac").
		Scan(&id, &durationMS); err != nil {
		t.Fatal(err)
	}
	frames := durationMS * media.CueFramesPerSecond / 1000
	if frames < 3 {
		t.Fatalf("test file of %d ms is too short", durationMS)
	}
	split := frames / 2
	sheet := func(title string) []byte {
		return fmt.Appendf(nil, "PERFORMER \"Band\"\r\nTITLE \"Album\"\r\nFILE \"Album.wav\" WAVE\r\n"+
			"  TRACK 01 AUDIO\r\n    TITLE \"%s\"\r\n    INDEX 01 00:00:00\r\n"+
			"  TRACK 02 AUDIO\r\n    TITLE \"Two\"\r\n    INDEX 00 00:00:%02d\r\n    INDEX 01 00:%02d:%02d\r\n",
			title, split/2, split/75, split%75)
	}
	before, err := db.TrackCount()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "Album.cue"), sheet("One"))
	if err := c.index(ctx, c.fsys); err != nil {
		t.Fatal(err)
	}
	if s, e, err := db.Part(id, 2); err != nil || s != split || e != -1 {
		t.Fatalf("part 2 = %d, %d, %v; want %d, -1", s, e, err, split)
	}
	if n, err := db.TrackCount(); err != nil || n != before+1 {
		t.Errorf("TrackCount = %d, %v; want %d (Album's two tracks for its one)", n, err, before+1)
	}
	var title string
	if err := db.SQL().QueryRow(`SELECT value FROM part_tag WHERE file_id = ? AND number = 1 AND key = 'TITLE'`, id).
		Scan(&title); err != nil || title != "One" {
		t.Errorf("title %q, %v", title, err)
	}

	get := func(name string) []byte {
		t.Helper()
		resp, err := http.Get(c.Status().StreamBase + name)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", name, resp.StatusCode, body)
		}
		return body
	}
	whole := get(id + ".wav")
	one, two := get(index.PartID(id, 1)+".wav"), get(index.PartID(id, 2)+".wav")
	data := whole[wavHeaderLen:]
	if len(data)%2 == 1 {
		data = data[:len(data)-1] // the pad byte
	}
	strip := func(w []byte) []byte {
		n := int(uint32(w[64]) | uint32(w[65])<<8 | uint32(w[66])<<16 | uint32(w[67])<<24)
		return w[wavHeaderLen : wavHeaderLen+n]
	}
	if !bytes.Equal(append(bytes.Clone(strip(one)), strip(two)...), data) {
		t.Errorf("tracks of %d and %d bytes aren't the file's %d", len(strip(one)), len(strip(two)), len(data))
	}
	rate := int64(uint32(whole[24]) | uint32(whole[25])<<8 | uint32(whole[26])<<16 | uint32(whole[27])<<24)
	frameBytes := int64(uint16(whole[32]) | uint16(whole[33])<<8)
	if want := split * rate / 75 * frameBytes; int64(len(strip(one))) != want {
		t.Errorf("track 1 has %d bytes, want %d", len(strip(one)), want)
	}
	for _, bad := range []string{index.PartID(id, 3) + ".wav", index.PartID(id, 1) + ".flac", id + "-x.wav"} {
		resp, err := http.Get(c.Status().StreamBase + bad)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", bad, resp.StatusCode)
		}
	}

	// A changed sheet is read again.
	time.Sleep(10 * time.Millisecond)
	write(t, filepath.Join(dir, "Album.cue"), sheet("Uno"))
	if err := c.index(ctx, c.fsys); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRow(`SELECT value FROM part_tag WHERE file_id = ? AND number = 1 AND key = 'TITLE'`, id).
		Scan(&title); err != nil || title != "Uno" {
		t.Errorf("after the change, title %q, %v", title, err)
	}
	// Without its sheet the file is one track again.
	if err := os.Remove(filepath.Join(dir, "Album.cue")); err != nil {
		t.Fatal(err)
	}
	if err := c.index(ctx, c.fsys); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.Part(id, 1); err == nil {
		t.Error("tracks kept after the sheet went")
	}
	if cues, err := db.Cues(); err != nil || len(cues) != 0 {
		t.Errorf("cues %v, %v", cues, err)
	}
}

// Where two sheets name one file, the one named as the file wins; a
// sheet for several files, or one naming no file in its folder, splits
// nothing.
func TestCueSheetChoice(t *testing.T) {
	ctx := context.Background()
	lib := writeLibrary(t, nil)
	b, err := os.ReadFile(filepath.Join("..", "media", "testdata", "flac32.flac"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(lib, "audio/music/CD")
	write(t, filepath.Join(dir, "Album.flac"), b)
	write(t, filepath.Join(dir, "01 Split.flac"), b)
	two := func(file, title string) []byte {
		return fmt.Appendf(nil, "FILE \"%s\" WAVE\nTRACK 01 AUDIO\nTITLE \"%s\"\nINDEX 01 00:00:00\n"+
			"TRACK 02 AUDIO\nINDEX 01 00:00:01\n", file, title)
	}
	write(t, filepath.Join(dir, "A copy.cue"), two("Album.flac", "copy"))
	write(t, filepath.Join(dir, "Album.cue"), two("Album.flac", "own"))
	write(t, filepath.Join(dir, "Image.cue"), two("Gone.flac", "gone"))
	write(t, filepath.Join(lib, "audio/music/CD2/Range.flac.bak"), []byte("x"))
	write(t, filepath.Join(lib, "audio/music/CD2/Album2.flac"), b)
	write(t, filepath.Join(lib, "audio/music/CD2/Album2.cue"), two("Range.wav", "range"))
	write(t, filepath.Join(dir, "Split.cue"), []byte("FILE \"01 Split.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"FILE \"02 Split.flac\" WAVE\nTRACK 02 AUDIO\nINDEX 01 00:00:00\n"))
	c := newTestCore(t, lib)
	if err := c.index(ctx, c.fsys); err != nil {
		t.Fatal(err)
	}
	rows, err := c.currentDB().SQL().Query(`SELECT f.path, t.value FROM part_tag t JOIN file f ON f.id = t.file_id
		WHERE t.key = 'TITLE'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var p, v string
		if err := rows.Scan(&p, &v); err != nil {
			t.Fatal(err)
		}
		got[p] = v
	}
	if len(got) != 2 || got["audio/music/CD/Album.flac"] != "own" || got["audio/music/CD2/Album2.flac"] != "range" {
		t.Errorf("titles %v, want Album.flac's own sheet and Album2.flac's", got)
	}
}

// A playlist keeps a cue sheet's track as that track of its file, and
// drops it as missing once the sheet no longer places it.
func TestPlaylistOfCueTracks(t *testing.T) {
	ctx := context.Background()
	lib := writeLibrary(t, nil)
	b, err := os.ReadFile(filepath.Join("..", "media", "testdata", "flac32.flac"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(lib, "audio/music/CD")
	write(t, filepath.Join(dir, "Album.flac"), b)
	write(t, filepath.Join(dir, "Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 02 AUDIO\nINDEX 01 00:00:01\n"))
	c := newTestCore(t, lib)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	usePersonalFolder(t, c)
	ids := fileIDs(t, c)
	album := ids["audio/music/CD/Album.flac"]
	pl, _ := c.CreatePlaylist("P")
	items := []string{index.PartID(album, 2), ids["audio/music/A/Album/01.flac"], index.PartID(album, 1)}
	if err := c.AddToPlaylist(pl, items, -1); err != nil {
		t.Fatal(err)
	}
	if err := c.AddToPlaylist(pl, []string{index.PartID(album, 3)}, -1); err == nil {
		t.Error("added a track the sheet doesn't place")
	}
	if got := playlistItems(t, c, pl); !slices.Equal(got, items) {
		t.Errorf("items = %v, want %v", got, items)
	}
	if err := c.RemoveMissingFromPlaylist(pl); err != nil {
		t.Fatal(err)
	}
	if got := playlistItems(t, c, pl); !slices.Equal(got, items) {
		t.Errorf("after removing missing, items = %v, want %v", got, items)
	}
	// One track left: the sheet splits nothing, and the items stand for
	// the whole file.
	write(t, filepath.Join(dir, "Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveMissingFromPlaylist(pl); err != nil {
		t.Fatal(err)
	}
	if got := playlistItems(t, c, pl); !slices.Equal(got, items) {
		t.Errorf("after the sheet went, items = %v, want %v", got, items)
	}
	// Three tracks: track 2 is still placed, a track 1 too; with only two
	// placed, an item for track 3 would be missing.
	write(t, filepath.Join(dir, "Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 02 AUDIO\nINDEX 01 00:00:01\n"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.AddToPlaylist(pl, []string{index.PartID(album, 2)}, -1); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n"+
		"TRACK 03 AUDIO\nINDEX 01 00:00:01\n"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveMissingFromPlaylist(pl); err != nil {
		t.Fatal(err)
	}
	if got, want := playlistItems(t, c, pl), items[1:]; !slices.Equal(got, want) {
		t.Errorf("after track 2 went, items = %v, want %v", got, want)
	}
}

// Split into Tracks writes a FLAC file for each track, whose audio is
// the track's (the first keeping the audio before its INDEX 01), and
// moves the CD's file to every source's Trash.
func TestSplitTracks(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	b, err := os.ReadFile(filepath.Join("..", "media", "testdata", "flac16.flac"))
	if err != nil {
		t.Fatal(err)
	}
	const p = "audio/music/CD/Album.flac"
	write(t, filepath.Join(lib, p), b)
	write(t, filepath.Join(lib, "audio/music/CD/Album.cue"), []byte("PERFORMER \"Band\"\nTITLE \"Album\"\n"+
		"FILE \"Album.wav\" WAVE\nTRACK 01 AUDIO\nTITLE \"One: the start\"\nINDEX 00 00:00:00\nINDEX 01 00:00:05\n"+
		"TRACK 02 AUDIO\nTITLE \"Two\"\nINDEX 01 00:00:20\n"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil { // the file's hashes, for the delete
		t.Fatal(err)
	}
	id := indexID(t, c, p)
	if err := c.SplitTracks([]string{index.PartID(id, 1)}); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if st := c.Status(); st.Job.Error != "" || st.Notice != "" {
		t.Fatalf("job = %+v, notice %q", st.Job, st.Notice)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	_, whole := decodeFile(t, b)
	var joined [][]int64
	for _, name := range []string{"01 One_ the start.flac", "02 Two.flac"} {
		for _, dir := range []string{lib, sec} {
			if !exists(filepath.Join(dir, "audio/music/CD", name)) {
				t.Errorf("%s isn't in %s", name, dir)
			}
		}
		nb, err := os.ReadFile(filepath.Join(lib, "audio/music/CD", name))
		if err != nil {
			t.Fatal(err)
		}
		info, chans := decodeFile(t, nb)
		if info.Channels != 2 && joined == nil {
			t.Logf("%d channels", info.Channels)
		}
		if joined == nil {
			joined = make([][]int64, len(chans))
		}
		for ch := range chans {
			joined[ch] = append(joined[ch], chans[ch]...)
		}
		m, err := media.ParseFLAC(nb[:min(len(nb), 1<<16)])
		if err != nil {
			t.Fatal(err)
		}
		tags := map[string]string{}
		for _, tg := range m.Tags {
			tags[tg.Key] = tg.Value
		}
		if tags["ARTIST"] != "Band" || tags["ALBUM"] != "Album" || tags["TRACKTOTAL"] != "2" || tags["TITLE"] == "" {
			t.Errorf("%s tags %v", name, tags)
		}
	}
	for ch := range whole {
		if !slices.Equal(joined[ch], whole[ch]) {
			t.Fatalf("channel %d: the tracks' %d samples aren't the file's %d", ch, len(joined[ch]), len(whole[ch]))
		}
	}
	for _, dir := range []string{lib, sec} {
		if exists(filepath.Join(dir, p)) {
			t.Errorf("%s is still in %s", p, dir)
		}
	}
	if !exists(filepath.Join(lib, "audio/music/CD/Album.cue")) {
		t.Error("the cue sheet went too")
	}
	// Split again: the file is gone, so nothing is.
	if err := c.SplitTracks([]string{index.PartID(id, 1)}); err == nil {
		t.Error("split a file that is gone")
	}
}

func decodeFile(t *testing.T, b []byte) (media.StreamInfo, [][]int64) {
	t.Helper()
	d, err := media.NewFLACDecoder(bufio.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := make([][]int64, d.Info.Channels)
	for {
		n, err := d.Next()
		if err != nil {
			break
		}
		for c := range out {
			out[c] = append(out[c], d.Samples[c][:n]...)
		}
	}
	return d.Info, out
}

// A split cut short leaves tracks behind; splitting again keeps those
// that are the same bytes, and stops at any other file in a track's place.
func TestSplitTracksAgain(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	b, err := os.ReadFile(filepath.Join("..", "media", "testdata", "flac16.flac"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(lib, "audio/music/CD")
	write(t, filepath.Join(dir, "Album.flac"), b)
	write(t, filepath.Join(dir, "Album.cue"), []byte("FILE \"Album.flac\" WAVE\nTRACK 01 AUDIO\nTITLE \"One\"\n"+
		"INDEX 01 00:00:00\nTRACK 02 AUDIO\nTITLE \"Two\"\nINDEX 01 00:00:20\n"))
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	id := indexID(t, c, "audio/music/CD/Album.flac")
	// What a first split would have written, made here without it.
	db := c.currentDB()
	if err := c.splitFile(ctx, c.fsys, db, id); err != nil {
		t.Fatal(err)
	}
	one, err := os.ReadFile(filepath.Join(dir, "01 One.flac"))
	if err != nil {
		t.Fatal(err)
	}
	// Splitting again keeps them.
	if err := c.splitFile(ctx, c.fsys, db, id); err != nil {
		t.Errorf("again: %v", err)
	}
	// Another file in a track's place stops it.
	write(t, filepath.Join(dir, "02 Two.flac"), one)
	if err := c.splitFile(ctx, c.fsys, db, id); err == nil {
		t.Error("split over another file")
	}
}
