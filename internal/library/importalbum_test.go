package library

import (
	"database/sql"
	"strings"
	"testing"
)

func TestImportPathDropsTheFormatFolder(t *testing.T) {
	k := ProtonRules.Key
	for p, want := range map[string]string{
		"flac/A/X/01.flac":    "audio/music/A/X/01.flac",
		"ALAC/A/X/01.m4a":     "audio/music/A/X/01.m4a",
		"flac/01.flac":        "audio/music/01.flac",
		"flac":                "audio/music/flac",
		"A/X/01.flac":         "audio/music/A/X/01.flac",
		"Flacs/A/X/01.flac":   "audio/music/Flacs/A/X/01.flac",
		"audio/music/A/1.mp3": "audio/music/A/1.mp3",
	} {
		if got := ImportPath(MusicDir, p, k); got != want {
			t.Errorf("ImportPath(%q) = %q, want %q", p, got, want)
		}
	}
	src, rel, format, ok := ImportAlbum("alac/A/X/Disc 1/01.m4a")
	if !ok || src != "alac/A/X" || rel != "A/X" || format != "alac" {
		t.Errorf("ImportAlbum = %q %q %q %v", src, rel, format, ok)
	}
	if _, _, _, ok := ImportAlbum("A/01.flac"); ok {
		t.Error("a file in one folder, with no format folder, has no album folder")
	}
	if src, rel, _, ok := ImportAlbum("flac/A - X/01.flac"); !ok || src != "flac/A - X" || rel != "A - X" {
		t.Errorf("a flat album folder = %q %q %v", src, rel, ok)
	}
}

func musicInput(c *Catalog, pr *Source, secs ...*Source) Input {
	in := input(c, pr, secs...)
	in.MusicDir = MusicDir
	return in
}

// flac/ and alac/ merge into one Artist/Album tree; an album in both
// gets a folder of its own for the ALAC, and a FLAC album keeps the
// plain name.
func TestRule18FormatFoldersMerge(t *testing.T) {
	c := catalog()
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("alac/A/X/01.m4a", "x1a", "x1a"),
		file("alac/A/X/cover.jpg", "xca", ""),
		file("alac/A/Y/01.m4a", "y1", "y1"),
		file("flac/A/X/CD1/01.flac", "x1f", "x1f"),
		file("flac/B/Z/01.flac", "z1", "z1"),
		file("flac/loose.flac", "l", "l"))
	pl := MakePlan(musicInput(c, primaryOf(), ssd))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X (ALAC)/01.m4a<-ssd:alac/A/X/01.m4a",
		"18 import proton:audio/music/A/X (ALAC)/cover.jpg<-ssd:alac/A/X/cover.jpg",
		"18 import proton:audio/music/A/Y/01.m4a<-ssd:alac/A/Y/01.m4a",
		"18 import proton:audio/music/A/X/CD1/01.flac<-ssd:flac/A/X/CD1/01.flac",
		"18 import proton:audio/music/B/Z/01.flac<-ssd:flac/B/Z/01.flac",
		"18 import proton:audio/music/loose.flac<-ssd:flac/loose.flac",
		"15 move ssd:alac/A/X/01.m4a->audio/music/A/X (ALAC)/01.m4a",
		"15 move ssd:alac/A/X/cover.jpg->audio/music/A/X (ALAC)/cover.jpg",
		"15 move ssd:alac/A/Y/01.m4a->audio/music/A/Y/01.m4a",
		"15 move ssd:flac/A/X/CD1/01.flac->audio/music/A/X/CD1/01.flac",
		"15 move ssd:flac/B/Z/01.flac->audio/music/B/Z/01.flac",
		"15 move ssd:flac/loose.flac->audio/music/loose.flac",
	}, fileOps...)
	for _, tr := range pl.Catalog.Tracks {
		if strings.Contains(tr.Path, "(ALAC)") && tr.ImportedFrom != "ssd:alac/A/X/"+tr.Path[len("audio/music/A/X (ALAC)/"):] {
			t.Errorf("%s: imported from %q", tr.Path, tr.ImportedFrom)
		}
	}
}

// An album folder the Library has already, with other files, gets a
// suffix: the format's name, else a number.
func TestRule18AlbumFolderOnThePrimaryGetsASuffix(t *testing.T) {
	c := catalog(track("P", "audio/music/A/X/01.flac", "p", "p"), track("Q", "audio/music/A/W (FLAC)/01.flac", "q", "q"),
		track("R", "audio/music/A/W/01.flac", "r", "r"))
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("flac/A/X/01.flac", "x", "x"),
		file("flac/A/W/01.flac", "w", "w"),
		file("A/V/01.flac", "v", "v"), file("A/X/02.flac", "x2", "x2"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	var got []string
	for _, a := range pl.Of(OpImport) {
		got = append(got, a.From.Path+"->"+a.Path)
	}
	want := []string{
		"A/V/01.flac->audio/music/A/V/01.flac",
		"A/X/02.flac->audio/music/A/X (2)/02.flac",
		"flac/A/W/01.flac->audio/music/A/W (2)/01.flac",
		"flac/A/X/01.flac->audio/music/A/X (FLAC)/01.flac",
	}
	if !sameSet(got, want) {
		t.Errorf("imports = %v, want %v", got, want)
	}
}

// New files of an album that is in the Library already join it: by
// a file of it here that is a Library file, or by the files imported
// from it before (a Sync that stopped part way through the album).
func TestRule18AlbumFollowsItsFiles(t *testing.T) {
	x := track("X1", "audio/music/A/X/01.flac", "x1", "x1")
	a := track("A1", "audio/music/A/X (ALAC)/01.m4a", "a1", "a1")
	a.ImportedFrom = "ssd:alac/A/X/01.m4a"
	c := catalog(x, a)
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X (ALAC)/01.m4a", "a1", "a1"),
		file("alac/A/X/02.m4a", "a2", "a2"),
		file("flac/A/X/01.flac", "x1", "x1"),
		file("flac/A/X/02.flac", "x2", "x2"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	var got []string
	for _, a := range pl.Of(OpImport) {
		got = append(got, a.From.Path+"->"+a.Path)
	}
	want := []string{
		"alac/A/X/02.m4a->audio/music/A/X (ALAC)/02.m4a",
		"flac/A/X/02.flac->audio/music/A/X/02.flac",
	}
	if !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

func importsOf(pl *Plan) []string {
	var got []string
	for _, a := range pl.Of(OpImport) {
		got = append(got, a.From.Path+"->"+a.Path)
	}
	return got
}

// A Sync stopped part way through the ALAC album: its first track is
// imported and moved on the SSD, and the Catalog went through a save and
// a load. The rest of the album still joins it.
func TestRule18ResumeAfterACatalogReload(t *testing.T) {
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("alac/A/X/01.m4a", "a1", "a1"), file("alac/A/X/02.m4a", "a2", "a2"),
		file("flac/A/X/01.flac", "x1", "x1"))
	pl := MakePlan(musicInput(catalog(), primaryOf(), ssd))
	c := pl.Catalog
	var keep *Track
	for id, tr := range c.Tracks {
		if strings.HasSuffix(tr.Path, "02.m4a") {
			delete(c.Tracks, id) // not imported before the stop
		} else if strings.HasSuffix(tr.Path, "01.m4a") {
			keep = tr
		}
	}
	if keep == nil || keep.Path != "audio/music/A/X (ALAC)/01.m4a" {
		t.Fatalf("first plan: %v", importsOf(pl))
	}
	p := t.TempDir() + "/000001.sqlite"
	if err := SaveCatalog(p, c); err != nil {
		t.Fatal(err)
	}
	c, err := LoadCatalog(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tracks[keep.FileID].ImportedFrom != "ssd:alac/A/X/01.m4a" {
		t.Fatalf("imported from %q after a load", c.Tracks[keep.FileID].ImportedFrom)
	}
	ssd = secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X (ALAC)/01.m4a", "a1", "a1"), file("alac/A/X/02.m4a", "a2", "a2"),
		file("audio/music/A/X/01.flac", "x1", "x1"))
	pl = MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	if got, want := importsOf(pl), []string{"alac/A/X/02.m4a->audio/music/A/X (ALAC)/02.m4a"}; !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}

	// A Snapshot from before the imports table loads.
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE imports`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := LoadCatalog(p); err != nil {
		t.Errorf("an older Snapshot: %v", err)
	}
}

// The same cover in the FLAC and ALAC albums is in each, and doesn't
// take the ALAC album into the FLAC album's folder.
func TestRule18SameCoverInTwoAlbums(t *testing.T) {
	// First sync: both albums new.
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("alac/A/X/01.m4a", "a1", "a1"), file("alac/A/X/cover.jpg", "cov", ""),
		file("flac/A/X/01.flac", "x1", "x1"), file("flac/A/X/cover.jpg", "cov", ""))
	pl := MakePlan(musicInput(catalog(), primaryOf(), ssd))
	want := []string{
		"alac/A/X/01.m4a->audio/music/A/X (ALAC)/01.m4a",
		"alac/A/X/cover.jpg->audio/music/A/X (ALAC)/cover.jpg",
		"flac/A/X/01.flac->audio/music/A/X/01.flac",
		"flac/A/X/cover.jpg->audio/music/A/X/cover.jpg",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("first sync imports = %v, want %v\n%s", got, want, dump(pl))
	}
	if len(pl.Of(OpTrash)) != 0 {
		t.Errorf("trashed: %s", dump(pl))
	}

	// The FLAC album is in the Library already, with the cover.
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("CV", "audio/music/A/X/cover.jpg", "cov", ""))
	ssd = secondaryOf("ssd", LocalRules, 1,
		file("alac/A/X/01.m4a", "a1", "a1"), file("alac/A/X/cover.jpg", "cov", ""),
		file("flac/A/X/01.flac", "x1", "x1"), file("flac/A/X/cover.jpg", "cov", ""))
	pl = MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	want = []string{
		"alac/A/X/01.m4a->audio/music/A/X (ALAC)/01.m4a",
		"alac/A/X/cover.jpg->audio/music/A/X (ALAC)/cover.jpg",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
	if !hasMove(pl, "flac/A/X/cover.jpg", "audio/music/A/X/cover.jpg") || !hasMove(pl, "flac/A/X/01.flac", "audio/music/A/X/01.flac") {
		t.Errorf("the FLAC album isn't renamed into place: %s", dump(pl))
	}
	if len(pl.Of(OpTrash)) != 0 {
		t.Errorf("trashed: %s", dump(pl))
	}
}

func hasMove(pl *Plan, from, to string) bool {
	for _, a := range pl.Of(OpMove) {
		if a.Path == from && a.To == to {
			return true
		}
	}
	return false
}

// One track that is a copy of another album's doesn't take its album
// there.
func TestRule18OneSharedTrackDoesNotMoveAnAlbum(t *testing.T) {
	c := catalog(track("H", "audio/music/A/Hits/01.flac", "h", "h"))
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("flac/VA/Comp/01.flac", "h", "h"), file("flac/VA/Comp/02.flac", "c2", "c2"),
		file("flac/VA/Comp/03.flac", "c3", "c3"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	want := []string{
		"flac/VA/Comp/02.flac->audio/music/VA/Comp/02.flac",
		"flac/VA/Comp/03.flac->audio/music/VA/Comp/03.flac",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// Album folders clash as the Primary holds their names; a folder with
// no audio takes no album name.
func TestRule18ClashAfterSanitizeAndJunkFolders(t *testing.T) {
	c := catalog(track("W", "audio/music/A/Why_/01.flac", "w", "w"))
	pr := primaryOf(filesOf(c)...)
	pr.Rules = SMBRules
	ssd := secondaryOf("ssd", PosixRules, 1,
		file("flac/A/Why?/01.flac", "q", "q"),
		file("A/X/notes.txt", "n", ""),
		file("alac/A/X/01.m4a", "a1", "a1"))
	pl := MakePlan(musicInput(c, pr, ssd))
	want := []string{
		"flac/A/Why?/01.flac->audio/music/A/Why_ (FLAC)/01.flac",
		"alac/A/X/01.m4a->audio/music/A/X/01.m4a",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// A tree a level deeper than Artist/Album (Music/Artist/Album) keeps its
// path under music: its first folder is no artist. Its files that are
// Library files are renamed into place.
func TestRule18DeeperTreeKeepsItsPath(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("X2", "audio/music/A/X/02.flac", "x2", "x2"))
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("Music/A/X/01.flac", "x1", "x1"), file("Music/A/X/02.flac", "x2", "x2"), file("Music/A/Y/01.flac", "y1", "y1"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	if got, want := importsOf(pl), []string{"Music/A/Y/01.flac->audio/music/Music/A/Y/01.flac"}; !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
	if !hasMove(pl, "Music/A/X/01.flac", "audio/music/A/X/01.flac") {
		t.Errorf("not renamed into place: %s", dump(pl))
	}
}

// A second tree of an album that the SSD has in place already: its
// copies go to the Trash, its cover too, and nothing is imported.
func TestRule18DuplicateTreeImportsNothing(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("CV", "audio/music/A/X/cover.jpg", "cov", ""))
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "x1", "x1"), file("audio/music/A/X/cover.jpg", "cov", ""),
		file("flac/A/X/01.flac", "x1", "x1"), file("flac/A/X/cover.jpg", "cov", ""))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	if got := importsOf(pl); len(got) != 0 {
		t.Errorf("imports = %v\n%s", got, dump(pl))
	}
	expectActs(t, pl, []string{"15 trash ssd:flac/A/X/01.flac", "15 trash ssd:flac/A/X/cover.jpg"}, fileOps...)
}

// An older version of the Library's cover is renamed into place and
// replaced, not imported.
func TestRule18OlderCoverIsReplaced(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("CV", "audio/music/A/X/cover.jpg", "c2", "", "c1"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("flac/A/X/01.flac", "x1", "x1"), file("flac/A/X/cover.jpg", "c1", ""))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	if got := importsOf(pl); len(got) != 0 {
		t.Errorf("imports = %v\n%s", got, dump(pl))
	}
	if !hasMove(pl, "flac/A/X/cover.jpg", "audio/music/A/X/cover.jpg") {
		t.Errorf("the cover isn't renamed into place: %s", dump(pl))
	}
}

// A file that isn't a Companion File of an album is still rule 15's.
func TestRule18LooseCopyIsRule15s(t *testing.T) {
	c := catalog(track("B", "audio/music/A/X/booklet.pdf", "b", ""), track("X1", "audio/music/A/X/01.flac", "x1", "x1"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("audio/music/A/X/booklet.pdf", "b", ""),
		file("audio/music/A/X/01.flac", "x1", "x1"), file("stuff/booklet.pdf", "b", ""))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	expectActs(t, pl, []string{"15 trash ssd:stuff/booklet.pdf"}, fileOps...)
}

// In a deeper tree, a matched FLAC album doesn't take a new ALAC album
// of the same artist into the Library's folder of that name.
func TestRule18DeeperTreeDoesNotMix(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("Y1", "audio/music/A/Y/01.flac", "y1", "y1"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("Music/A/X/01.flac", "x1", "x1"), file("Music/A/Y/01.m4a", "ya", "ya"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	if got, want := importsOf(pl), []string{"Music/A/Y/01.m4a->audio/music/Music/A/Y/01.m4a"}; !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// A folder of scans inside an album goes with the album.
func TestRule18ScansGoWithTheirAlbum(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "xa", "xa"),
		file("alac/A/X/CD2/01.m4a", "xb", "xb"), file("alac/A/X/Scans/back.jpg", "bk", ""))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	for _, a := range pl.Of(OpImport) {
		if !strings.HasPrefix(a.Path, "audio/music/A/X (ALAC)/") {
			t.Errorf("%s imported to %s", a.From.Path, a.Path)
		}
	}
}

// Folders inside an album (Bonus, Disc One) stay inside it, in its own
// folder.
func TestRule18FoldersInsideAnAlbumStayInIt(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"))
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("flac/A/X/01.flac", "x1", "x1"), file("flac/A/X/Bonus/01.flac", "xb", "xb"),
		file("alac/A/X/01.m4a", "xa", "xa"), file("alac/A/X/Bonus/01.m4a", "xab", "xab"),
		file("alac/A/Y/Disc One/01.m4a", "y1", "y1"), file("alac/A/Y/Disc Two/01.m4a", "y2", "y2"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	want := []string{
		"flac/A/X/Bonus/01.flac->audio/music/A/X/Bonus/01.flac",
		"alac/A/X/01.m4a->audio/music/A/X (ALAC)/01.m4a",
		"alac/A/X/Bonus/01.m4a->audio/music/A/X (ALAC)/Bonus/01.m4a",
		"alac/A/Y/Disc One/01.m4a->audio/music/A/Y/Disc One/01.m4a",
		"alac/A/Y/Disc Two/01.m4a->audio/music/A/Y/Disc Two/01.m4a",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// Album folders right in the format folders (flac/Artist - Album) don't
// mix either.
func TestRule18FlatAlbumFolders(t *testing.T) {
	ssd := secondaryOf("ssd", LocalRules, 1,
		file("alac/A - X/01.m4a", "xa", "xa"), file("alac/A - X/cover.jpg", "cov", ""),
		file("flac/A - X/01.flac", "xf", "xf"), file("flac/A - X/cover.jpg", "cov", ""))
	pl := MakePlan(musicInput(catalog(), primaryOf(), ssd))
	want := []string{
		"alac/A - X/01.m4a->audio/music/A - X (ALAC)/01.m4a",
		"alac/A - X/cover.jpg->audio/music/A - X (ALAC)/cover.jpg",
		"flac/A - X/01.flac->audio/music/A - X/01.flac",
		"flac/A - X/cover.jpg->audio/music/A - X/cover.jpg",
	}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// A track loose in an artist's folder, beside the artist's albums, goes
// to the artist's folder, with no suffix.
func TestRule18LooseTrackInAnArtistFolder(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"))
	ssd := secondaryOf("ssd", LocalRules, 1, file("flac/A/single.flac", "s", "s"), file("flac/A/Y/01.flac", "y", "y"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), ssd))
	want := []string{"flac/A/single.flac->audio/music/A/single.flac", "flac/A/Y/01.flac->audio/music/A/Y/01.flac"}
	if got := importsOf(pl); !sameSet(got, want) {
		t.Errorf("imports = %v, want %v\n%s", got, want, dump(pl))
	}
}

// A batch: the first files are imported; the rest wait, kept, for the
// next Sync, and the Secondary isn't synced yet.
func TestRule18ImportBatch(t *testing.T) {
	ssd := secondaryOf("ssd", LocalRules, 1, file("flac/A/X/01.flac", "1", "1"), file("flac/A/X/02.flac", "2", "2"),
		file("flac/A/X/03.flac", "3", "3"))
	in := musicInput(catalog(), primaryOf(), ssd)
	in.ImportBatch = 2
	pl := MakePlan(in)
	if n := len(pl.Of(OpImport)); n != 2 || !pl.MoreImports {
		t.Fatalf("%d imports, more %v\n%s", n, pl.MoreImports, dump(pl))
	}
	if !hasAct(pl, 18, OpWait, "ssd", "flac/A/X/03.flac") || pl.States["ssd"] == StateSynced {
		t.Errorf("the third file doesn't wait, or ssd is synced (%s)\n%s", pl.States["ssd"], dump(pl))
	}
	if len(pl.Of(OpTrash)) != 0 || hasMove(pl, "flac/A/X/03.flac", "audio/music/A/X/03.flac") {
		t.Errorf("the waiting file is touched: %s", dump(pl))
	}
}

// A Sync that stopped before it saved the Catalog left part of an album
// on the Primary as files the Catalog doesn't know. The album waits
// until they are read, and then goes on in its folder: it is never
// imported a second time into "X (ALAC)".
func TestRule18AlbumWaitsForUnreadFilesInItsFolder(t *testing.T) {
	ssd := secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "a", "a"), file("alac/A/X/02.m4a", "b", "b"),
		file("alac/A/X/03.m4a", "c", "c"), file("alac/A/Y/01.m4a", "y", "y"))
	unread := func(p string) File {
		f := file(p, "", "")
		f.Hashes, f.Fresh, f.Decodes = Hashes{}, false, Unknown
		return f
	}
	pl := MakePlan(musicInput(catalog(), primaryOf(unread("audio/music/A/X/01.m4a"), unread("audio/music/A/X/02.m4a")), ssd))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/Y/01.m4a<-ssd:alac/A/Y/01.m4a",
	}, OpImport)
	if pl.States["ssd"] != StateCopying {
		t.Errorf("ssd is %s, want %s", pl.States["ssd"], StateCopying)
	}
	// Read: they are the album's first two files.
	pl = MakePlan(musicInput(catalog(), primaryOf(file("audio/music/A/X/01.m4a", "a", "a"), file("audio/music/A/X/02.m4a", "b", "b")),
		secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "a", "a"), file("alac/A/X/02.m4a", "b", "b"),
			file("alac/A/X/03.m4a", "c", "c"))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X/03.m4a<-ssd:alac/A/X/03.m4a",
	}, OpImport)
}

// Read, the album's first file, new to the Library, takes the rest of
// the album to its folder, though it is less than half of it.
func TestRule18CutShortAlbumGoesOnInItsFolder(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(file("audio/music/A/X/01.m4a", "a", "a")),
		secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "a", "a"), file("alac/A/X/02.m4a", "b", "b"),
			file("alac/A/X/03.m4a", "c", "c"), file("alac/A/X/04.m4a", "d", "d"),
			file("flac/A/X/01.flac", "f", "f"))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X/02.m4a<-ssd:alac/A/X/02.m4a",
		"18 import proton:audio/music/A/X/03.m4a<-ssd:alac/A/X/03.m4a",
		"18 import proton:audio/music/A/X/04.m4a<-ssd:alac/A/X/04.m4a",
		"18 import proton:audio/music/A/X (FLAC)/01.flac<-ssd:flac/A/X/01.flac",
	}, OpImport)
}

// A cover of an album that waits waits too, rather than going to the
// plain folder.
func TestRule18CompanionOfAWaitingAlbumWaits(t *testing.T) {
	unread := file("audio/music/A/X/02.flac", "", "")
	unread.Hashes, unread.Fresh, unread.Decodes = Hashes{}, false, Unknown
	c := catalog(track("P", "audio/music/A/X/01.flac", "p", "p"), track("C", "audio/music/A/X/cover.jpg", "cov", ""))
	pr := primaryOf(append(filesOf(c), unread)...)
	pl := MakePlan(musicInput(c, pr, secondaryOf("ssd", LocalRules, 1,
		file("alac/A/X/01.m4a", "a", "a"), file("alac/A/X/cover.jpg", "cov", ""))))
	expectActs(t, pl, nil, OpImport, OpMove, OpTrash)
}

// An album cut short in its suffixed folder goes on there, or waits
// while its file there is unread: never a third folder.
func TestRule18CutShortInASuffixedFolder(t *testing.T) {
	ssd := func() *Source {
		return secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "a", "a"), file("alac/A/X/02.m4a", "b", "b"),
			file("alac/A/X/03.m4a", "c", "c"), file("alac/A/X/04.m4a", "d", "d"),
			file("flac/A/X/01.flac", "f", "f"), file("flac/A/X/02.flac", "g", "g"))
	}
	pl := MakePlan(musicInput(catalog(), primaryOf(file("audio/music/A/X (ALAC)/01.m4a", "a", "a")), ssd()))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X (ALAC)/02.m4a<-ssd:alac/A/X/02.m4a",
		"18 import proton:audio/music/A/X (ALAC)/03.m4a<-ssd:alac/A/X/03.m4a",
		"18 import proton:audio/music/A/X (ALAC)/04.m4a<-ssd:alac/A/X/04.m4a",
		"18 import proton:audio/music/A/X/01.flac<-ssd:flac/A/X/01.flac",
		"18 import proton:audio/music/A/X/02.flac<-ssd:flac/A/X/02.flac",
	}, OpImport)
	unread := file("audio/music/A/X (ALAC)/01.m4a", "", "")
	unread.Hashes, unread.Fresh, unread.Decodes = Hashes{}, false, Unknown
	pl = MakePlan(musicInput(catalog(), primaryOf(unread), ssd()))
	expectActs(t, pl, nil, OpImport)
}

// An album whose own name ends in parentheses, cut short in its
// suffixed folder, goes on there too.
func TestRule18CutShortAlbumNamedWithParentheses(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(file("audio/music/A/X (2010) (ALAC)/01.m4a", "a", "a")),
		secondaryOf("ssd", LocalRules, 1, file("alac/A/X (2010)/01.m4a", "a", "a"), file("alac/A/X (2010)/02.m4a", "b", "b"),
			file("alac/A/X (2010)/03.m4a", "c", "c"), file("flac/A/X (2010)/01.flac", "f", "f"))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X (2010) (ALAC)/02.m4a<-ssd:alac/A/X (2010)/02.m4a",
		"18 import proton:audio/music/A/X (2010) (ALAC)/03.m4a<-ssd:alac/A/X (2010)/03.m4a",
		"18 import proton:audio/music/A/X (2010)/01.flac<-ssd:flac/A/X (2010)/01.flac",
	}, OpImport)
	// An unread file in another album, "X (Deluxe)", holds up nothing.
	unread := file("audio/music/A/X (Deluxe)/01.m4a", "", "")
	unread.Hashes, unread.Fresh, unread.Decodes = Hashes{}, false, Unknown
	pl = MakePlan(musicInput(catalog(), primaryOf(unread), secondaryOf("ssd", LocalRules, 1, file("alac/A/X/01.m4a", "a", "a"))))
	expectActs(t, pl, []string{"18 import proton:audio/music/A/X/01.m4a<-ssd:alac/A/X/01.m4a"}, OpImport)
}

// An album whose audio went in one batch, its cover and rip log left for
// the next: in the next Sync its folder here holds no audio, and they
// still follow it.
func TestRule18CompanionsFollowAnAlbumImportedInAnEarlierBatch(t *testing.T) {
	ssd := secondaryOf("ssd", LocalRules, 1, file("flac/A/X/01.flac", "1", "1"), file("flac/A/X/02.flac", "2", "2"),
		file("flac/A/X/cover.jpg", "cov", ""), file("flac/A/X/rip.log", "log", ""))
	in := musicInput(catalog(), primaryOf(), ssd)
	in.ImportBatch = 2
	pl := MakePlan(in)
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X/01.flac<-ssd:flac/A/X/01.flac",
		"18 import proton:audio/music/A/X/02.flac<-ssd:flac/A/X/02.flac",
	}, OpImport)
	c := pl.Catalog
	in = musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "1", "1"), file("audio/music/A/X/02.flac", "2", "2"),
		file("flac/A/X/cover.jpg", "cov", ""), file("flac/A/X/rip.log", "log", "")))
	in.ImportBatch = 2
	expectActs(t, MakePlan(in), []string{
		"18 import proton:audio/music/A/X/cover.jpg<-ssd:flac/A/X/cover.jpg",
		"18 import proton:audio/music/A/X/rip.log<-ssd:flac/A/X/rip.log",
	}, OpImport)
}

// The same, for an album in a suffixed folder: the cover goes there, not
// to the plain folder that is another album's.
func TestRule18CompanionsFollowASuffixedAlbumImportedBefore(t *testing.T) {
	x := track("X1", "audio/music/A/X/01.flac", "x1", "x1")
	a := track("A1", "audio/music/A/X (ALAC)/01.m4a", "a1", "a1")
	a.ImportedFrom = "ssd:alac/A/X/01.m4a"
	c := catalog(x, a)
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "x1", "x1"), file("audio/music/A/X (ALAC)/01.m4a", "a1", "a1"),
		file("alac/A/X/cover.jpg", "cov", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X (ALAC)/cover.jpg<-ssd:alac/A/X/cover.jpg",
	}, OpImport)
}

// Artwork and scans in an album's subfolders, a box set's booklet beside
// its disc folders, an artist's picture and synced lyrics go with the
// music. Images in a folder with no audio anywhere in it, and files of
// other kinds, don't.
func TestRule18AlbumSubfoldersBookletsAndLyrics(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(), secondaryOf("ssd", LocalRules, 1,
		file("flac/A/X/01.flac", "1", "1"), file("flac/A/X/01.lrc", "lrc", ""),
		file("flac/A/X/Artwork/front.jpg", "front", ""), file("flac/A/X/Scans/booklet.PDF", "pdf", ""),
		file("flac/A/X/info.nfo", "nfo", ""),
		file("flac/Box/CD1/01.flac", "b1", "b1"), file("flac/Box/booklet.pdf", "bpdf", ""),
		file("flac/Box/Artwork/cd1.png", "png", ""),
		file("flac/A/artist.jpg", "artist", ""),
		file("flac/Z/Y/Artwork/lonely.jpg", "lonely", ""), file("flac/lonely.jpg", "top", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X/01.flac<-ssd:flac/A/X/01.flac",
		"18 import proton:audio/music/A/X/01.lrc<-ssd:flac/A/X/01.lrc",
		"18 import proton:audio/music/A/X/Artwork/front.jpg<-ssd:flac/A/X/Artwork/front.jpg",
		"18 import proton:audio/music/A/X/Scans/booklet.PDF<-ssd:flac/A/X/Scans/booklet.PDF",
		"18 import proton:audio/music/Box/CD1/01.flac<-ssd:flac/Box/CD1/01.flac",
		"18 import proton:audio/music/Box/booklet.pdf<-ssd:flac/Box/booklet.pdf",
		"18 import proton:audio/music/Box/Artwork/cd1.png<-ssd:flac/Box/Artwork/cd1.png",
		"18 import proton:audio/music/A/artist.jpg<-ssd:flac/A/artist.jpg",
	}, OpImport)
	for _, p := range []string{"flac/A/X/info.nfo", "flac/Z/Y/Artwork/lonely.jpg", "flac/lonely.jpg"} {
		if !hasAct(pl, 18, OpNotImported, "ssd", p) {
			t.Errorf("%s is not shown as not imported\n%s", p, dump(pl))
		}
	}
}

// Scans in a folder inside an album of one folder ("flac/X") go with
// that album, into its suffixed folder when it has one.
func TestRule18ScansFollowAOneFolderAlbum(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(), secondaryOf("ssd", LocalRules, 1,
		file("flac/X/01.flac", "f", "f"), file("flac/X/Scans/b.jpg", "fb", ""),
		file("alac/X/01.m4a", "a", "a"), file("alac/X/Scans/b.jpg", "ab", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/X/01.flac<-ssd:flac/X/01.flac",
		"18 import proton:audio/music/X/Scans/b.jpg<-ssd:flac/X/Scans/b.jpg",
		"18 import proton:audio/music/X (ALAC)/01.m4a<-ssd:alac/X/01.m4a",
		"18 import proton:audio/music/X (ALAC)/Scans/b.jpg<-ssd:alac/X/Scans/b.jpg",
	}, OpImport)
}

// A cover left from an album whose tracks are now in two folders of the
// Library has no folder of its own: it isn't imported into another
// album's.
func TestRule18CompanionOfASplitAlbumIsNotImported(t *testing.T) {
	a1 := track("A1", "audio/music/A/X (ALAC)/01.m4a", "a1", "a1")
	a1.ImportedFrom = "ssd:alac/A/X/01.m4a"
	a2 := track("A2", "audio/music/A/Other/02.m4a", "a2", "a2")
	a2.ImportedFrom = "ssd:alac/A/X/02.m4a"
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), a1, a2)
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "x1", "x1"), file("audio/music/A/X (ALAC)/01.m4a", "a1", "a1"),
		file("audio/music/A/Other/02.m4a", "a2", "a2"), file("alac/A/X/cover.jpg", "cov", ""))))
	expectActs(t, pl, nil, OpImport)
	if !hasAct(pl, 18, OpNotImported, "ssd", "alac/A/X/cover.jpg") {
		t.Errorf("the cover is not shown as not imported\n%s", dump(pl))
	}
}

// Outside a format folder, a document is a Companion File only beside
// audio: a top folder of any kind isn't swept.
func TestRule18NoFormatFolderOnlyBesideAudio(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(), secondaryOf("ssd", LocalRules, 1,
		file("Music/A/X/01.flac", "1", "1"), file("Music/A/X/cover.jpg", "c", ""),
		file("Music/Receipts/2024/r.pdf", "r", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/Music/A/X/01.flac<-ssd:Music/A/X/01.flac",
		"18 import proton:audio/music/Music/A/X/cover.jpg<-ssd:Music/A/X/cover.jpg",
	}, OpImport)
}

// Scans left after the rest of their album went in earlier batches
// follow it to its suffixed folder; those of an album now in two
// folders are not imported.
func TestRule18ScansLeftAfterTheirAlbum(t *testing.T) {
	a := track("A1", "audio/music/X (ALAC)/01.m4a", "a1", "a1")
	a.ImportedFrom = "ssd:alac/X/01.m4a"
	c := catalog(track("X1", "audio/music/X/01.flac", "x1", "x1"), a)
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/X/01.flac", "x1", "x1"), file("audio/music/X (ALAC)/01.m4a", "a1", "a1"),
		file("alac/X/Scans/b.jpg", "ab", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/X (ALAC)/Scans/b.jpg<-ssd:alac/X/Scans/b.jpg",
	}, OpImport)

	a2 := track("A2", "audio/music/Other/02.m4a", "a2", "a2")
	a2.ImportedFrom = "ssd:alac/X/02.m4a"
	c = catalog(track("X1", "audio/music/X/01.flac", "x1", "x1"), a, a2)
	pl = MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/X/01.flac", "x1", "x1"), file("audio/music/X (ALAC)/01.m4a", "a1", "a1"),
		file("audio/music/Other/02.m4a", "a2", "a2"), file("alac/X/cover.jpg", "cov", ""),
		file("alac/X/Scans/b.jpg", "ab", ""))))
	expectActs(t, pl, nil, OpImport)
	for _, p := range []string{"alac/X/cover.jpg", "alac/X/Scans/b.jpg"} {
		if !hasAct(pl, 18, OpNotImported, "ssd", p) {
			t.Errorf("%s is not shown as not imported\n%s", p, dump(pl))
		}
	}
}

// A box of disc folders in flac/ and alac/: the discs get folders of
// their own, and the booklet beside them is the FLAC edition's.
func TestRule18BoxBookletInTwoFormats(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(), secondaryOf("ssd", LocalRules, 1,
		file("flac/X/CD1/01.flac", "f", "f"), file("flac/X/booklet.pdf", "fb", ""),
		file("alac/X/CD1/01.m4a", "a", "a"), file("alac/X/booklet.pdf", "ab", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/X/CD1/01.flac<-ssd:flac/X/CD1/01.flac",
		"18 import proton:audio/music/X/booklet.pdf<-ssd:flac/X/booklet.pdf",
		"18 import proton:audio/music/X/CD1 (ALAC)/01.m4a<-ssd:alac/X/CD1/01.m4a",
	}, OpImport)
	if !hasAct(pl, 18, OpNotImported, "ssd", "alac/X/booklet.pdf") {
		t.Errorf("the ALAC booklet is not shown as not imported\n%s", dump(pl))
	}
}

// With no FLAC edition, the booklet is the edition's whose discs took
// the plain names; an artist's picture isn't held back by another
// format's other albums.
func TestRule18BoxBookletWithoutFLACAndArtistPicture(t *testing.T) {
	pl := MakePlan(musicInput(catalog(), primaryOf(), secondaryOf("ssd", LocalRules, 1,
		file("alac/X/CD1/01.m4a", "a", "a"), file("alac/X/booklet.pdf", "ab", ""),
		file("mp3/X/CD1/01.mp3", "m", "m"), file("mp3/X/booklet.pdf", "mb", ""),
		file("flac/A/X/01.flac", "f", "f"), file("alac/A/Y/01.m4a", "y", "y"), file("alac/A/artist.jpg", "art", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/X/CD1/01.m4a<-ssd:alac/X/CD1/01.m4a",
		"18 import proton:audio/music/X/booklet.pdf<-ssd:alac/X/booklet.pdf",
		"18 import proton:audio/music/X/CD1 (MP3)/01.mp3<-ssd:mp3/X/CD1/01.mp3",
		"18 import proton:audio/music/A/X/01.flac<-ssd:flac/A/X/01.flac",
		"18 import proton:audio/music/A/Y/01.m4a<-ssd:alac/A/Y/01.m4a",
		"18 import proton:audio/music/A/artist.jpg<-ssd:alac/A/artist.jpg",
	}, OpImport)
	if !hasAct(pl, 18, OpNotImported, "ssd", "mp3/X/booklet.pdf") {
		t.Errorf("the MP3 booklet is not shown as not imported\n%s", dump(pl))
	}
}

// An album the Library had already, its audio here moved into place
// rather than imported: its lyrics and artwork left here go to its
// folder by name. Artwork of an album the Library hasn't stays.
func TestRule18CompanionsOfAnAlbumTheLibraryHad(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "x1", "x1"),
		file("flac/A/X/01.lrc", "lrc", ""), file("flac/A/X/Artwork/front.jpg", "front", ""),
		file("flac/A/Z/Artwork/z.jpg", "z", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/A/X/01.lrc<-ssd:flac/A/X/01.lrc",
		"18 import proton:audio/music/A/X/Artwork/front.jpg<-ssd:flac/A/X/Artwork/front.jpg",
	}, OpImport)
	if !hasAct(pl, 18, OpNotImported, "ssd", "flac/A/Z/Artwork/z.jpg") {
		t.Errorf("z.jpg is not shown as not imported\n%s", dump(pl))
	}
}

// The name match leaves alone an album the Library has in two editions
// ("X" and "X (ALAC)"), and an artist's folder with no audio here, even
// one with a loose track in it.
func TestRule18NameMatchSkipsTwoEditionsAndArtists(t *testing.T) {
	c := catalog(track("X1", "audio/music/A/X/01.flac", "x1", "x1"), track("A1", "audio/music/A/X (ALAC)/01.m4a", "a1", "a1"),
		track("L1", "audio/music/A/loose.flac", "l1", "l1"), track("B1", "audio/music/B Best Of/01.flac", "b1", "b1"))
	pl := MakePlan(musicInput(c, primaryOf(filesOf(c)...), secondaryOf("ssd", LocalRules, 1,
		file("audio/music/A/X/01.flac", "x1", "x1"), file("audio/music/A/X (ALAC)/01.m4a", "a1", "a1"),
		file("audio/music/B Best Of/01.flac", "b1", "b1"), file("audio/music/A/loose.flac", "l1", "l1"),
		file("flac/A/Z/Artwork/z.jpg", "z", ""),
		file("alac/A/X/01.lrc", "lrc", ""), file("alac/A/X/Artwork/front.jpg", "front", ""),
		file("flac/A/artist.jpg", "art", ""),
		file("flac/B Best Of/Artwork/b.jpg", "bart", ""), file("flac/B Best Of/folder.jpg", "bf", ""))))
	expectActs(t, pl, []string{
		"18 import proton:audio/music/B Best Of/Artwork/b.jpg<-ssd:flac/B Best Of/Artwork/b.jpg",
		"18 import proton:audio/music/B Best Of/folder.jpg<-ssd:flac/B Best Of/folder.jpg",
	}, OpImport)
	for _, p := range []string{"alac/A/X/01.lrc", "alac/A/X/Artwork/front.jpg", "flac/A/artist.jpg", "flac/A/Z/Artwork/z.jpg"} {
		if !hasAct(pl, 18, OpNotImported, "ssd", p) {
			t.Errorf("%s is not shown as not imported\n%s", p, dump(pl))
		}
	}
}
