package personal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/library"
)

// R13: an old reference and the reference of the track it now names
// both have a rating: UpdateRefs keeps the newer one, whatever the order
// of the map.
func TestUpdateRefsKeepsTheNewerRating(t *testing.T) {
	c := cat()
	now := t0
	x := open(t, t.TempDir(), "XA", "Mac", &now)
	old := library.Ref{LibraryID: "LIB", FileID: "GONE", SHA256: "a1", Path: "Old/01.flac"}
	a := c.RefOf(c.Tracks["A"])
	for i := 0; i < 20; i++ {
		x.DB.Ratings = map[[2]string]Rating{
			{"LIB", "GONE"}: {Ref: old, Stars: 5, UpdatedAt: t0},
			{"LIB", "A"}:    {Ref: a, Stars: 3, UpdatedAt: t0.Add(time.Hour)},
		}
		x.UpdateRefs(c)
		if len(x.DB.Ratings) != 1 || x.DB.Ratings[[2]string{"LIB", "A"}].Stars != 3 {
			t.Fatalf("ratings %v", x.DB.Ratings)
		}
	}
	x.DB.Resets = map[[2]string]Reset{{"LIB", "GONE"}: {Ref: old, At: t0.Add(2 * time.Hour)},
		{"LIB", "A"}: {Ref: a, At: t0}}
	x.UpdateRefs(c)
	if r := x.DB.Resets[[2]string{"LIB", "A"}]; len(x.DB.Resets) != 1 || !r.At.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("resets %v", x.DB.Resets)
	}
}

// R23: the Installation's file in the Personal Folder is there but can't
// be read (a cloud file not downloaded): it may be newer than the
// working copy, so the Installation takes a new id and never writes over
// it.
func TestOpenWithAnUnreadableFolderFile(t *testing.T) {
	folder, work := t.TempDir(), filepath.Join(t.TempDir(), "w.sqlite")
	now := t0
	in, id, err := Open(folder, work, "MAC1", "Mac 1", clock(&now))
	if err != nil || id != "MAC1" {
		t.Fatal(id, err)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(folder, FileName("MAC1"))
	if err := os.Remove(theirs); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(theirs, 0o755); err != nil { // reads fail, and not with "does not exist"
		t.Fatal(err)
	}
	in, id, err = Open(folder, work, "MAC1", "Mac 1", clock(&now))
	if err != nil {
		t.Fatal(err)
	}
	if id == "MAC1" || in.DB.InstallationID != id {
		t.Fatalf("kept the id %s", id)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(theirs); err != nil || !st.IsDir() {
		t.Error("wrote over the file it could not read")
	}
}
