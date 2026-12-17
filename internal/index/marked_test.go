package index

import (
	"path/filepath"
	"testing"

	"github.com/stamler/medialayer/internal/media"
)

// A hash stored marks the index changed in the same transaction; one
// that matches no row changes nothing.
func TestHashStoredMarksTheIndexChanged(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "i.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.PutFile(File{Path: "a.flac", Size: 10, MTime: 5000, Info: &media.Info{Format: "flac"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetMetas(map[string]string{"dirty": "0", "files_dirty": "0"}); err != nil {
		t.Fatal(err)
	}
	sha := make([]byte, 32)
	if ok, err := d.SetAudioSHA("b.flac", 10, 5000, sha); ok || err != nil {
		t.Fatalf("no such row: %v %v", ok, err)
	}
	if v, _ := d.Meta("dirty"); v != "0" {
		t.Fatalf("dirty = %q after a hash that matched no row", v)
	}
	if ok, err := d.SetAudioSHA("a.flac", 10, 5000, sha); !ok || err != nil {
		t.Fatalf("stored: %v %v", ok, err)
	}
	if v, _ := d.Meta("dirty"); v != "1" {
		t.Errorf("dirty = %q after a hash was stored", v)
	}
}
