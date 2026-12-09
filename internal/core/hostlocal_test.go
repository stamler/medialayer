package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A folder on a disk of this Mac where the helper ran (an external
// drive): a sync takes the hashes from its inventory instead of reading
// each file again.
func TestLocalFolderUsesTheHelpersInventory(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	c.mu.Lock()
	c.settings.Secondaries[0].Adopt = adoptReview
	c.mu.Unlock()
	write(t, filepath.Join(sec, "flac/New/Album/01.flac"), encodedFLAC(t, "New", 7, 4096))
	write(t, filepath.Join(sec, "flac/New/Album/02.flac"), encodedFLAC(t, "Two", 8, 4096))
	runHostOnce(t, sec)
	reads := readsUnder(c, "flac/")
	for range 3 {
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := reads(); len(got) != 0 {
		t.Errorf("read again for their hashes: %s", strings.Join(got, ", "))
	}
	if s := mirrorOf(t, c, "sec1"); s.Imports != 2 {
		t.Errorf("sec1 = %+v, want 2 imports waiting for the yes", s)
	}
}
