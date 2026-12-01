package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestCompareGroupsTheOtherFolder(t *testing.T) {
	ctx := context.Background()
	pdir, odir := t.TempDir(), t.TempDir()
	put := func(dir, p string, b []byte) { write(t, filepath.Join(dir, p), b) }
	one, three := encodedFLAC(t, "One", 1, 4096), encodedFLAC(t, "Three", 3, 4096)
	put(pdir, "audio/music/A/1.flac", one)
	put(pdir, "audio/music/A/2.flac", encodedFLAC(t, "Two", 2, 4096))
	put(pdir, "audio/music/A/3.flac", three)
	put(pdir, "audio/music/B/4.flac", encodedFLAC(t, "Four", 4, 4096))
	put(pdir, "audio/music/B/6.flac", encodedFLAC(t, "Six", 6, 4096))

	put(odir, "a/1.flac", one)                                                // same, by another case
	put(odir, "A/2.flac", encodedFLAC(t, "Two, retagged at length", 2, 4096)) // same audio
	put(odir, "Moved/3.flac", three)                                          // same audio elsewhere
	put(odir, "B/4.flac", encodedFLAC(t, "Four", 9, 4096))                    // other audio, same path
	put(odir, "A/5.flac", encodedFLAC(t, "Five", 5, 4096))                    // only there
	put(odir, "A/cover.jpg", []byte("jpeg"))
	put(odir, "A/.DS_Store", []byte("x"))
	before := treeFiles(t, odir)
	// The primary keeps its music under audio/music; the other folder,
	// from outside MediaLayer, at its top.

	open := func(dir string) fs.Fs {
		f, err := fs.NewFs(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	res, err := Compare(ctx, CompareSide{Fs: open(pdir), Read: true}, CompareSide{Fs: open(odir), Read: true}, func(s string) { t.Log(s) })
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"a/1.flac": CompareSame, "A/2.flac": CompareRetagged, "Moved/3.flac": CompareElsewhere,
		"B/4.flac": CompareConflict, "A/5.flac": CompareOnly, "A/cover.jpg": CompareOther,
	}
	if len(res.Entries) != len(want) {
		t.Errorf("entries = %+v", res.Entries)
	}
	for _, e := range res.Entries {
		if want[e.Path] != e.Group {
			t.Errorf("%s: %s (%s), want %s", e.Path, e.Group, e.Primary, want[e.Path])
		}
	}
	if res.OnlyPrimary != 2 || res.PrimaryFiles != 5 || len(res.Notes) != 1 {
		t.Errorf("only primary %d, primary %d, notes %v", res.OnlyPrimary, res.PrimaryFiles, res.Notes)
	}
	if after := treeFiles(t, odir); len(after) != len(before) {
		t.Errorf("wrote to the other folder: %v", after)
	}

	// A slow primary without a helper: by path and size only, and said.
	res, err = Compare(ctx, CompareSide{Fs: open(pdir)}, CompareSide{Fs: open(odir), Read: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notes) != 2 || res.Counts[CompareElsewhere] != 0 || res.Counts[CompareOnly] != 2 {
		t.Errorf("slow primary: %v %v", res.Counts, res.Notes)
	}

	// With the primary's host helper: its hashes, without reading files.
	if err := os.Mkdir(filepath.Join(pdir, repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runHostOnce(t, pdir)
	res, err = Compare(ctx, CompareSide{Fs: open(pdir)}, CompareSide{Fs: open(odir), Read: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notes) != 1 || res.Counts[CompareElsewhere] != 1 || res.Counts[CompareConflict] != 1 || res.Counts[CompareOnly] != 1 {
		t.Errorf("with the helper: %v %v", res.Counts, res.Notes)
	}

	// A folder with its own audio/music is compared from it; music beside
	// it is listed, not compared.
	put(odir, "audio/music/A/1.flac", one)
	res, err = Compare(ctx, CompareSide{Fs: open(pdir), Read: true}, CompareSide{Fs: open(odir), Read: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notes) != 0 || res.Counts[CompareSame] != 1 || res.Counts[CompareOutside] != 5 || res.OnlyPrimary != 4 {
		t.Errorf("both with audio/music: %v %v, only primary %d", res.Counts, res.Notes, res.OnlyPrimary)
	}
}
