package index

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stamler/medialayer/internal/media"
)

func TestPartIDs(t *testing.T) {
	id := NewID()
	f, n, err := SplitPartID(PartID(id, 12))
	if err != nil || f != id || n != 12 {
		t.Errorf("SplitPartID(PartID) = %q, %d, %v", f, n, err)
	}
	if f, n, err := SplitPartID(id); err != nil || f != id || n != 0 {
		t.Errorf("whole file: %q, %d, %v", f, n, err)
	}
	for _, bad := range []string{id + "-", id + "-0", id + "-x", "-3"} {
		if _, _, err := SplitPartID(bad); err == nil {
			t.Errorf("SplitPartID(%q) took it", bad)
		}
	}
}

// Parts are kept with their cue's version, counted as tracks, and
// dropped when the file is read again.
func TestParts(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id, err := d.PutFile(File{Path: "CD/a.flac", Size: 1, MTime: 1, Info: &media.Info{Format: "flac", DurationMS: 60000}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutFile(File{Path: "b.mp3", Size: 1, MTime: 1, Info: &media.Info{Format: "mp3"}}); err != nil {
		t.Fatal(err)
	}
	sheet := &media.CueSheet{Files: []string{"a.wav"}, Title: "Album"}
	c := Cue{Path: "CD/a.cue", Size: 10, MTime: 5, Stem: "a", Sheet: sheet}
	if err := d.PutCue(c); err != nil {
		t.Fatal(err)
	}
	cues, err := d.Cues()
	if err != nil || cues["CD/a.cue"].Sheet == nil || cues["CD/a.cue"].Sheet.Title != "Album" {
		t.Fatalf("Cues = %+v, %v", cues, err)
	}
	parts := []media.CuePart{
		{Number: 1, Start: 0, End: 750, Tags: []media.Tag{{Key: "TITLE", Value: "One"}}},
		{Number: 2, Start: 750, End: -1, Tags: []media.Tag{{Key: "TITLE", Value: "Two"}}},
	}
	if err := d.SetParts(id, c.Version(), parts); err != nil {
		t.Fatal(err)
	}
	files, err := d.PartFiles()
	if err != nil || len(files) != 1 || files[0].ID != id || files[0].Cue != c.Version() || files[0].DurationMS != 60000 {
		t.Fatalf("PartFiles = %+v, %v", files, err)
	}
	if n, err := d.TrackCount(); err != nil || n != 3 {
		t.Errorf("TrackCount = %d, %v; want 3", n, err)
	}
	if got, err := d.Parts(id); err != nil || len(got) != 2 || got[0].End != 750 || got[1].End != -1 ||
		got[1].Tags[0].Value != "Two" {
		t.Errorf("Parts = %+v, %v", got, err)
	}
	if s, e, err := d.Part(id, 2); err != nil || s != 750 || e != -1 {
		t.Errorf("Part 2 = %d, %d, %v", s, e, err)
	}
	if _, _, err := d.Part(id, 3); !errors.Is(err, ErrNoPart) {
		t.Errorf("Part 3: %v", err)
	}
	if _, err := d.PutFile(File{Path: "CD/a.flac", Size: 2, MTime: 2, Info: &media.Info{Format: "flac"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Part(id, 1); !errors.Is(err, ErrNoPart) {
		t.Errorf("after reindex Part 1: %v", err)
	}
	if n, err := d.TrackCount(); err != nil || n != 2 {
		t.Errorf("TrackCount = %d, %v; want 2", n, err)
	}
	if err := d.DeleteCue(c.Path); err != nil {
		t.Fatal(err)
	}
	if cues, _ := d.Cues(); len(cues) != 0 {
		t.Errorf("cue kept: %+v", cues)
	}
}
