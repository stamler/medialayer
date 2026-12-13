package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
)

func TestInventoryFile(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join("..", "media", "testdata")
	dir := t.TempDir()
	for _, n := range []string{"alac16.m4a", "alac16-tagged.m4a", "aac.m4a"} {
		b, err := os.ReadFile(filepath.Join(src, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	get := func(name string) InventoryEntry {
		o, err := f.NewObject(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		e := InventoryFile(ctx, o)
		b, _ := os.ReadFile(filepath.Join(dir, name))
		if sum := sha256.Sum256(b); !bytes.Equal(e.FileSHA256, sum[:]) {
			t.Errorf("%s: file hash %x, want %x", name, e.FileSHA256, sum)
		}
		return e
	}
	plain, tagged := get("alac16.m4a"), get("alac16-tagged.m4a")
	if plain.Err != "" || plain.Codec != "alac" || plain.Info == nil || plain.Info.DurationMS <= 0 {
		t.Errorf("alac16.m4a: %+v", plain)
	}
	if len(plain.AudioSHA256) != sha256.Size || !bytes.Equal(plain.AudioSHA256, tagged.AudioSHA256) {
		t.Errorf("audio hashes %x and %x, want one, the same", plain.AudioSHA256, tagged.AudioSHA256)
	}
	if aac := get("aac.m4a"); aac.Err != "" || aac.Codec != "aac" || aac.AudioSHA256 == nil {
		t.Errorf("aac.m4a: %+v", aac)
	}
	if txt := get("notes.txt"); txt.Format != "txt" || txt.AudioSHA256 != nil || txt.Info != nil || txt.Err != "" {
		t.Errorf("notes.txt: %+v", txt)
	}
}
