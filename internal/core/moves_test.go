package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// readsUnder records the files a Sync reads under a folder.
func readsUnder(c *Core, prefix string) func() []string {
	var mu sync.Mutex
	var got []string
	c.mu.Lock()
	c.onRead = func(p string) {
		if strings.HasPrefix(p, prefix) {
			mu.Lock()
			got = append(got, p)
			mu.Unlock()
		}
	}
	c.mu.Unlock()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func moveFile(t *testing.T, lib, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(lib, to)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(lib, from), filepath.Join(lib, to)); err != nil {
		t.Fatal(err)
	}
}

func movesAsked(c *Core) int {
	if q := c.Status().Moves; q != nil {
		return q.Count
	}
	return 0
}

// Files moved on the Primary, same name, size and time: the Sync asks
// before reading them, and a yes moves the tracks with nothing read.
func TestMovedFilesYesSkipsTheReads(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	one, two := indexID(t, c, "audio/music/A/Album/01.flac"), indexID(t, c, "audio/music/A/Album/02.flac")
	moveFile(t, lib, "audio/music/A/Album/01.flac", "audio/music/Moved/01.flac")
	moveFile(t, lib, "audio/music/A/Album/02.flac", "audio/music/Moved/02.flac")
	reads := readsUnder(c, "audio/music/Moved/")
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := movesAsked(c); n != 2 {
		t.Fatalf("asked about %d moved files, want 2", n)
	}
	if r := reads(); len(r) != 0 {
		t.Errorf("read before the answer: %v", r)
	}
	if err := c.AnswerMoves(true); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if n := movesAsked(c); n != 0 {
		t.Errorf("still asking about %d files", n)
	}
	if r := reads(); len(r) != 0 {
		t.Errorf("read after a yes: %v", r)
	}
	ids := fileIDs(t, c)
	if ids["audio/music/Moved/01.flac"] != one || ids["audio/music/Moved/02.flac"] != two {
		t.Errorf("tracks not moved with their ids: %v", ids)
	}
	if _, ok := ids["audio/music/A/Album/01.flac"]; ok {
		t.Error("the old path is still in the index")
	}
	// The next Sync knows them at their new paths: no question, no read.
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := movesAsked(c); n != 0 || len(reads()) != 0 {
		t.Errorf("asked about %d, read %v", n, reads())
	}
}

// A no reads them, and the moves are found from what was read.
func TestMovedFilesNoReadsThem(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	one := indexID(t, c, "audio/music/A/Album/01.flac")
	moveFile(t, lib, "audio/music/A/Album/01.flac", "audio/music/Moved/01.flac")
	reads := readsUnder(c, "audio/music/Moved/")
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := movesAsked(c); n != 1 {
		t.Fatalf("asked about %d moved files, want 1", n)
	}
	if err := c.AnswerMoves(false); err != nil {
		t.Fatal(err)
	}
	waitJob(c)
	if n := movesAsked(c); n != 0 {
		t.Errorf("asked again about %d files", n)
	}
	if r := reads(); len(r) != 1 {
		t.Errorf("reads after a no = %v, want the moved file", r)
	}
	if id := fileIDs(t, c)["audio/music/Moved/01.flac"]; id != one {
		t.Errorf("audio/music/Moved/01.flac = %q, want the track %q", id, one)
	}
}

// Two gone files and two new ones with the same name, size and time
// can't be paired: they are read, with no question.
func TestMovedFilesNotOneToOneAreRead(t *testing.T) {
	ctx := context.Background()
	c, lib, _ := newMirrorCore(t)
	b, err := os.ReadFile(filepath.Join(lib, "audio/music/A/Album/01.flac"))
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, p := range []string{"audio/music/X/Same.flac", "audio/music/Y/Same.flac"} {
		write(t, filepath.Join(lib, p), b)
		if err := os.Chtimes(filepath.Join(lib, p), when, when); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	moveFile(t, lib, "audio/music/X/Same.flac", "audio/music/Z1/Same.flac")
	moveFile(t, lib, "audio/music/Y/Same.flac", "audio/music/Z2/Same.flac")
	reads := readsUnder(c, "audio/music/Z")
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := movesAsked(c); n != 0 {
		t.Errorf("asked about %d files that can't be paired", n)
	}
	if r := reads(); len(r) != 2 {
		t.Errorf("reads = %v, want both", r)
	}
}
