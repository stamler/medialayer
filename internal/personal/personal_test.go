package personal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stamler/medialayer/internal/library"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func clock(t *time.Time) func() time.Time { return func() time.Time { return *t } }

func cat() *library.Catalog {
	c := library.NewCatalog("LIB")
	c.Tracks["A"] = &library.Track{FileID: "A", Path: "Blue/01.flac", Hashes: library.Hashes{SHA256: "a2"},
		History: []library.Hashes{{SHA256: "a1"}}, AudioHash: "aa"}
	c.Tracks["B"] = &library.Track{FileID: "B", Path: "Blue/02.flac", Hashes: library.Hashes{SHA256: "b1"}, AudioHash: "bb"}
	return c
}

func open(t *testing.T, folder, id, device string, now *time.Time) *Installation {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work.sqlite")
	in, got, err := Open(folder, work, id, device, clock(now))
	if err != nil {
		t.Fatal(err)
	}
	if got != id {
		t.Fatalf("id %s, want %s", got, id)
	}
	return in
}

// S42: two devices of one person in one Personal Folder see each other's
// playlists, ratings and plays; each writes only its own file.
func TestJoinTwoDevices(t *testing.T) {
	folder := t.TempDir()
	now := t0
	c := cat()
	phone := open(t, folder, "PHONE", "iPhone D", &now)
	ipad := open(t, folder, "IPAD", "iPad D", &now)
	a, b := c.RefOf(c.Tracks["A"]), c.RefOf(c.Tracks["B"])

	j := Join(phone.DB, nil, c)
	pl := phone.SetPlaylist(j, "", "Road Trip", []library.Ref{a}, false)
	phone.Rate(j, a, 5, false)
	phone.CountPlay(a)
	if err := phone.Save(); err != nil {
		t.Fatal(err)
	}
	// The iPad reads the phone's file and shows its data.
	others, warn := ipad.Others()
	if len(others) != 1 || len(warn) != 0 {
		t.Fatalf("others %v warn %v", others, warn)
	}
	j = Join(ipad.DB, others, c)
	if ps := j.Playlists(); len(ps) != 1 || ps[0].Name != "Road Trip" {
		t.Fatalf("playlists %+v", ps)
	}
	if s, possible, ok := j.Rating(a); !ok || s != 5 || possible {
		t.Errorf("rating %d %v %v", s, possible, ok)
	}
	// The iPad changes the playlist: a full new version in its own file,
	// with the same id, starting from the newest version.
	now = t0.Add(time.Minute)
	ipad.SetPlaylist(j, pl.ID, "Road Trip", []library.Ref{a, b}, false)
	ipad.CountPlay(a)
	if err := ipad.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(folder, "IPAD.sqlite")); err != nil {
		t.Fatal(err)
	}
	// The phone's file was not written by the iPad.
	ph, err := Read(filepath.Join(folder, "PHONE.sqlite"))
	if err != nil || len(ph.Playlists[pl.ID].Items) != 1 {
		t.Fatalf("the phone's file changed: %+v %v", ph, err)
	}
	others, _ = phone.Others()
	j = Join(phone.DB, others, c)
	if ps := j.Playlists(); len(ps) != 1 || len(ps[0].Items) != 2 {
		t.Errorf("the phone shows %+v", ps)
	}
	if n := j.PlayCount(a); n != 2 {
		t.Errorf("play count %d, want 2", n)
	}
}

// Times: a new version is later than the newest it read, even with a
// clock behind; a tie goes to the larger Installation id.
func TestJoinTimesAndTies(t *testing.T) {
	folder := t.TempDir()
	ahead, behind := t0.Add(time.Hour), t0
	c := cat()
	x := open(t, folder, "XA", "Mac", &ahead)
	y := open(t, folder, "YB", "iPhone", &behind)
	a := c.RefOf(c.Tracks["A"])
	j := Join(x.DB, nil, c)
	pl := x.SetPlaylist(j, "P1", "Mine", []library.Ref{a}, false)
	jy := Join(y.DB, []*DB{x.DB}, c)
	v := y.SetPlaylist(jy, "P1", "Mine, renamed", nil, false)
	if !v.UpdatedAt.Equal(pl.UpdatedAt.Add(time.Second)) {
		t.Errorf("updated_at %v, want a second after %v", v.UpdatedAt, pl.UpdatedAt)
	}
	if ps := Join(x.DB, []*DB{y.DB}, c).Playlists(); ps[0].Name != "Mine, renamed" {
		t.Errorf("shown %q", ps[0].Name)
	}
	// A tie: the larger Installation id.
	x.DB.Playlists["P2"] = Playlist{ID: "P2", Name: "from XA", UpdatedAt: t0}
	y.DB.Playlists["P2"] = Playlist{ID: "P2", Name: "from YB", UpdatedAt: t0}
	for _, p := range Join(x.DB, []*DB{y.DB}, c).Playlists() {
		if p.ID == "P2" && p.Name != "from YB" {
			t.Errorf("tie went to %q", p.Name)
		}
	}
	// A removed playlist is a version too.
	y.SetPlaylist(Join(y.DB, []*DB{x.DB}, c), "P1", "", nil, true)
	for _, p := range Join(x.DB, []*DB{y.DB}, c).Playlists() {
		if p.ID == "P1" {
			t.Error("a removed playlist is shown")
		}
	}
}

// R16 in the join: a rating follows a retagged and moved track by its
// file id or File Hash; one found only by its audio, from another
// device, is a possible match.
func TestJoinFindsTracksByR16(t *testing.T) {
	folder := t.TempDir()
	now := t0
	c := cat()
	x := open(t, folder, "XA", "Mac", &now)
	old := library.Ref{LibraryID: "LIB", FileID: "GONE", SHA256: "a1", Path: "Old/01.flac"}
	x.Rate(Join(x.DB, nil, c), old, 4, false)
	y := open(t, folder, "YB", "iPhone", &now)
	j := Join(y.DB, []*DB{x.DB}, c)
	if s, possible, ok := j.Rating(c.RefOf(c.Tracks["A"])); !ok || s != 4 || possible {
		t.Errorf("by the File Hash: %d %v %v", s, possible, ok)
	}
	byAudio := library.Ref{LibraryID: "LIB", FileID: "GONE2", AudioHash: "bb"}
	x.DB.Ratings = map[[2]string]Rating{{"LIB", "GONE2"}: {Ref: byAudio, Stars: 2, UpdatedAt: t0}}
	j = Join(y.DB, []*DB{x.DB}, c)
	if s, possible, ok := j.Rating(c.RefOf(c.Tracks["B"])); !ok || s != 2 || !possible {
		t.Errorf("by the audio: %d %v %v", s, possible, ok)
	}
	// Its own references are updated after steps 1 and 2.
	if n := x.UpdateRefs(c); n != 0 {
		t.Errorf("updated %d refs found only by audio", n)
	}
	x.DB.Ratings = map[[2]string]Rating{{"LIB", "GONE"}: {Ref: old, Stars: 4, UpdatedAt: t0}}
	if n := x.UpdateRefs(c); n != 1 {
		t.Errorf("updated %d", n)
	}
	if _, ok := x.DB.Ratings[[2]string{"LIB", "A"}]; !ok {
		t.Errorf("ratings %v", x.DB.Ratings)
	}
}

// Play counts: all files, after the newest reset; a play is counted once
// even when a restored device's new file has it too.
func TestPlayCountsResetAndBackupRestore(t *testing.T) {
	folder := t.TempDir()
	now := t0
	c := cat()
	a := c.RefOf(c.Tracks["A"])
	work := filepath.Join(t.TempDir(), "work.sqlite")
	mac, id, err := Open(folder, work, "MAC1", "Mac 1", clock(&now))
	if err != nil || id != "MAC1" {
		t.Fatal(id, err)
	}
	mac.CountPlay(a)
	mac.CountPlay(a)
	if err := mac.Save(); err != nil {
		t.Fatal(err)
	}
	backup, _ := os.ReadFile(work)
	now = t0.Add(time.Hour)
	mac.CountPlay(a)
	if err := mac.Save(); err != nil {
		t.Fatal(err)
	}
	// The Mac is restored from the backup: its working copy is older than
	// its file in the Personal Folder. A new id; the old file stays.
	if err := os.WriteFile(work, backup, 0o644); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(2 * time.Hour)
	mac2, id2, err := Open(folder, work, "MAC1", "Mac 1", clock(&now))
	if err != nil || id2 == "MAC1" {
		t.Fatalf("id %s %v", id2, err)
	}
	if err := mac2.Save(); err != nil {
		t.Fatal(err)
	}
	old, err := Read(filepath.Join(folder, "MAC1.sqlite"))
	if err != nil || len(old.Plays) != 3 {
		t.Fatalf("the old file was written again: %v %v", old, err)
	}
	others, _ := mac2.Others()
	j := Join(mac2.DB, others, c)
	if n := j.PlayCount(a); n != 3 {
		t.Errorf("play count %d, want 3 (each play once)", n)
	}
	mac2.ResetCount(a)
	now = t0.Add(3 * time.Hour)
	mac2.CountPlay(a)
	if n := Join(mac2.DB, others, c).PlayCount(a); n != 1 {
		t.Errorf("after a reset: %d", n)
	}
	// Another device name in the file of this id: also a new id.
	_, id3, _ := Open(folder, filepath.Join(t.TempDir(), "w.sqlite"), id2, "Other Mac", clock(&now))
	if id3 == id2 {
		t.Error("kept the id of a file a different device wrote")
	}
}

// The join reads only files named for an Installation id whose contents
// hold that id; a conflict copy or a temporary file is ignored, and a
// file that can't be read now gives its last good copy.
func TestJoinIgnoresOtherFiles(t *testing.T) {
	folder := t.TempDir()
	now := t0
	x := open(t, folder, "XA", "Mac", &now)
	x.DB.Playlists["P"] = Playlist{ID: "P", Name: "p", UpdatedAt: t0}
	if err := x.Save(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(folder, "XA.sqlite"))
	_ = os.WriteFile(filepath.Join(folder, "XA (conflict).sqlite"), b, 0o644)
	_ = os.WriteFile(filepath.Join(folder, "COPY.sqlite"), b, 0o644) // another name, the same contents
	_ = os.WriteFile(filepath.Join(folder, ".XA.sqlite.123.tmp"), b, 0o644)
	y := open(t, folder, "YB", "iPhone", &now)
	others, _ := y.Others()
	if len(others) != 1 || others[0].InstallationID != "XA" {
		t.Fatalf("others %v", others)
	}
	_ = os.WriteFile(filepath.Join(folder, "XA.sqlite"), []byte("not yet downloaded"), 0o644)
	others, warn := y.Others()
	if len(others) != 1 || len(warn) != 1 {
		t.Errorf("last good copy: %v %v", others, warn)
	}
}

// R23: a Personal Folder is never in a Source and never holds one; a
// folder the Host Helper primed is not a Source.
func TestPersonalFolderAndSources(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, ".medialayer"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, ".medialayer", "repo.json"), []byte("{}"), 0o644)
	inside := filepath.Join(src, "Personal")
	_ = os.MkdirAll(inside, 0o755)
	if err := CheckFolder(inside, nil); !errors.Is(err, ErrSourceInside) {
		t.Errorf("inside a Source: %v", err)
	}
	above := filepath.Dir(src)
	if err := CheckFolder(above, nil); !errors.Is(err, ErrSourceInside) {
		t.Errorf("holding a Source: %v", err)
	}
	primed := t.TempDir()
	_ = os.MkdirAll(filepath.Join(primed, ".medialayer", "host"), 0o755)
	if err := CheckFolder(primed, nil); err != nil {
		t.Errorf("a primed folder: %v", err)
	}
	free := t.TempDir()
	if err := CheckFolder(free, []string{filepath.Join(free, "Music")}); !errors.Is(err, ErrSourceInside) {
		t.Errorf("a local Source inside: %v", err)
	}
	if err := CheckSource(filepath.Join(free, "x"), free); !errors.Is(err, ErrSourceInside) {
		t.Errorf("a Source in the Personal Folder: %v", err)
	}
	if err := CheckSource(t.TempDir(), free); err != nil {
		t.Error(err)
	}
}

// When the Personal Folder can't be written, the changes stay in the
// working copy and are written later.
func TestSaveKeepsChangesWhenTheFolderIsAway(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "iCloud")
	_ = os.Mkdir(folder, 0o755)
	now := t0
	x := open(t, folder, "XA", "Mac", &now)
	_ = os.Chmod(folder, 0o500)
	defer os.Chmod(folder, 0o755)
	x.DB.Playlists["P"] = Playlist{ID: "P", Name: "p", UpdatedAt: t0}
	if os.Getuid() == 0 {
		t.Skip("root writes a read-only folder")
	}
	if err := x.Save(); err == nil || !x.Pending {
		t.Fatalf("save %v pending %v", err, x.Pending)
	}
	w, err := Read(x.Work)
	if err != nil || len(w.Playlists) != 1 {
		t.Fatalf("working copy %v %v", w, err)
	}
	_ = os.Chmod(folder, 0o755)
	if err := x.Save(); err != nil || x.Pending {
		t.Errorf("later: %v %v", err, x.Pending)
	}
}

// "Copy the playlists and ratings from the other devices in the old
// folder": the newest versions into this file; plays are not copied.
func TestCopyFromOldFolder(t *testing.T) {
	folder := t.TempDir()
	now := t0
	c := cat()
	a := c.RefOf(c.Tracks["A"])
	x := open(t, folder, "XA", "Mac", &now)
	x.SetPlaylist(Join(x.DB, nil, c), "P", "p", []library.Ref{a}, false)
	x.Rate(Join(x.DB, nil, c), a, 3, false)
	x.CountPlay(a)
	y := open(t, folder, "YB", "iPhone", &now)
	y.CopyFrom(Join(y.DB, []*DB{x.DB}, c))
	if len(y.DB.Playlists) != 1 || len(y.DB.Ratings) != 1 || len(y.DB.Plays) != 0 {
		t.Errorf("copied %+v", y.DB)
	}
}

// A quit between the working copy and the file in the folder: the next
// Open writes the folder's file, and removes the temporary files a cut
// write left.
func TestOpenFinishesASaveCutShort(t *testing.T) {
	folder := t.TempDir()
	now := t0
	c := cat()
	a := c.RefOf(c.Tracks["A"])
	work := filepath.Join(t.TempDir(), "work.sqlite")
	mac, _, err := Open(folder, work, "MAC1", "Mac 1", clock(&now))
	if err != nil {
		t.Fatal(err)
	}
	mac.CountPlay(a)
	if err := mac.Save(); err != nil {
		t.Fatal(err)
	}
	// The next change reached the working copy only.
	now = t0.Add(time.Hour)
	mac.CountPlay(a)
	mac.DB.WrittenAt = now
	if err := mac.DB.Write(work); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(folder, ".MAC1.sqlite.01ABC.tmp")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(folder, ".OTHER.sqlite.01ABC.tmp") // another Installation's
	if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(2 * time.Hour)
	if _, id, err := Open(folder, work, "MAC1", "Mac 1", clock(&now)); err != nil || id != "MAC1" {
		t.Fatal(id, err)
	}
	got, err := Read(filepath.Join(folder, "MAC1.sqlite"))
	if err != nil || len(got.Plays) != 2 {
		t.Fatalf("the folder's file has %v (%v), want both plays", got, err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Errorf("a cut write's temporary file is still there (%v)", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("removed another Installation's file: %v", err)
	}
}
