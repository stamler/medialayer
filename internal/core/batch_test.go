package core

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// A long import goes a batch a sync, and each batch asks for the next
// sync at once.
func TestImportGoesABatchASync(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	was := importBatch
	importBatch = 2
	defer func() { importBatch = was }()
	c.mu.Lock()
	c.settleWindow = 1                              // settled at once
	c.settings.Secondaries[0].Adopt = adoptApproved // a folder with music, the user said yes
	c.mu.Unlock()
	for i := 1; i <= 5; i++ {
		write(t, filepath.Join(sec, fmt.Sprintf("New/Album/%02d.flac", i)), encodedFLAC(t, fmt.Sprint("New", i), int64(i), 4096))
	}
	batches := 0
	for range 10 {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		more := c.moreImports
		c.moreImports = false
		c.mu.Unlock()
		if more {
			batches++
		}
	}
	if batches < 2 {
		t.Errorf("%d syncs asked for the next batch, want 2", batches)
	}
	for i := 1; i <= 5; i++ {
		if !exists(filepath.Join(lib, fmt.Sprintf("audio/music/New/Album/%02d.flac", i))) {
			t.Errorf("track %d not imported", i)
		}
	}
}

// The Check after an upload reads the file whole; its hashes go into
// the index once the index lists the file, so the hash pass has nothing
// left to download.
func TestUploadsCheckHashesGoIntoTheIndex(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settleWindow = 1
	c.settings.Secondaries[0].Adopt = adoptApproved
	c.mu.Unlock()
	write(t, filepath.Join(sec, "New/Album/01.flac"), encodedFLAC(t, "New1", 1, 4096))
	write(t, filepath.Join(sec, "New/Album/cover.jpg"), []byte("not much of a cover"))
	write(t, filepath.Join(sec, "New/Album/rip.log"), []byte("a log"))
	for range 3 {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	todo, err := c.currentDB().FilesToHash(hashFormats...)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range todo {
		if f.Path != "audio/music/New/Album/01.flac" {
			continue // the fixture's own files, never uploaded
		}
		t.Errorf("%s still to hash (audio %v, file %v)", f.Path, f.NeedAudio, f.NeedFile)
	}
	c.mu.Lock()
	left := len(c.checked)
	c.mu.Unlock()
	if left != 0 {
		t.Errorf("%d checked hashes kept after the index took them", left)
	}
}

// A restart between the upload and the index pass that lists the file
// loses the checked hashes kept in memory; the facts file has them.
func TestUploadsHashesSurviveARestart(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settleWindow = 1
	c.settings.Secondaries[0].Adopt = adoptApproved
	c.mu.Unlock()
	write(t, filepath.Join(sec, "New/Album/01.flac"), encodedFLAC(t, "New1", 1, 4096))
	for range 2 {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		c.checked, c.factsStored = nil, false // a restart
		c.mu.Unlock()
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	todo, err := c.currentDB().FilesToHash(hashFormats...)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range todo {
		if f.Path == "audio/music/New/Album/01.flac" {
			t.Errorf("%s still to hash (audio %v, file %v)", f.Path, f.NeedAudio, f.NeedFile)
		}
	}
}
