package core

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"

	"github.com/stamler/medialayer/internal/library"
)

// A file on a cloud (here rclone's memory backend, which is not local)
// is read through a temporary copy on this disk: its hashes, format and
// Audio Hash come back, and it decodes.
func TestProberReadsACloudFile(t *testing.T) {
	ctx := context.Background()
	f, err := fs.NewFs(ctx, ":memory:bucket")
	if err != nil {
		t.Fatal(err)
	}
	if f.Features().IsLocal {
		t.Fatal("the memory backend says it is local")
	}
	b := encodedFLAC(t, "Cloud", 1, 4096)
	o, err := f.Put(ctx, bytes.NewReader(b), object.NewStaticObjectInfo("audio/music/A/01.flac", time.Now(), int64(len(b)), true, nil, f))
	if err != nil {
		t.Fatal(err)
	}
	got, err := coreProber{tmp: filepath.Join(t.TempDir(), "tmp")}.Probe(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got.Decodes != library.Yes || got.AudioHash == "" || got.Format == "" || got.Hashes.SHA256 == "" {
		t.Fatalf("probe = %+v, want a decoded FLAC with its hashes", got)
	}
	if got.Tags["title"] != "Cloud" {
		t.Errorf("tags = %v", got.Tags)
	}
}
