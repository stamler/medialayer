package core

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/media"
)

// A file on the Primary that a Sync read whole gets both its audio hash
// and its own SHA-256 in the index, where the cloud listed no SHA-256.
func TestStoreProbedFillsBothHashes(t *testing.T) {
	db, err := index.Open(filepath.Join(t.TempDir(), "library.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mt := time.UnixMilli(1764189434000)
	p := "audio/music/A/X/01.m4a"
	if _, err := db.PutFile(index.File{Path: p, Size: 100, MTime: mt.UnixMilli(), Info: &media.Info{Format: "m4a"}}); err != nil {
		t.Fatal(err)
	}
	file, audio := sha256.Sum256([]byte("file")), sha256.Sum256([]byte("audio"))
	storeProbed(db, library.File{Path: p, Size: 100, ModTime: mt, AudioHash: hex.EncodeToString(audio[:]),
		Hashes: library.Hashes{SHA256: hex.EncodeToString(file[:])}})
	todo, err := db.FilesToHash(hashFormats...)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range todo {
		t.Errorf("%s still to hash (audio %v, file %v)", f.Path, f.NeedAudio, f.NeedFile)
	}
}
