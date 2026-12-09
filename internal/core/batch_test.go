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
