// Package library is the Library model of docs/library-spec.md: the
// path model, the Catalog, the Deletions Log, the Trash and the 18
// ordered sync rules.
//
// The planner (Plan) is pure: it takes what MediaLayer knows (the
// Catalog, a listing of each Source and of each Trash, and the facts
// about each file) and returns the actions of one Sync, each with the
// rule that chose it, and the Catalog as it is after those actions. The
// executor (Apply) does the actions on rclone file systems. The tests
// drive both with fake files.
package library

import (
	"path"
	"sort"
	"strings"
	"time"
)

// Hashes are the content hashes of one version of a file, in lower-case
// hex. An empty field is not known.
type Hashes struct {
	SHA256 string `json:"sha256,omitempty"` // the File Hash
	SHA1   string `json:"sha1,omitempty"`   // Proton Drive lists it
	MD5    string `json:"md5,omitempty"`    // Google Drive lists it
	// Audio is the Audio Hash of this version, if known. Compare and
	// Same ignore it: it says what the bytes hold, not which bytes.
	Audio string `json:"audio,omitempty"`
}

// Known reports whether any hash is known.
func (h Hashes) Known() bool { return h.SHA256 != "" || h.SHA1 != "" || h.MD5 != "" }

// The hashes of no bytes.
const (
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	emptySHA1   = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	emptyMD5    = "d41d8cd98f00b204e9800998ecf8427e"
)

// Empty reports whether h are the hashes of an empty file. Every empty
// file has them, so they don't say which file it is: an empty file is
// never taken for a copy of a Library file at another path.
func (h Hashes) Empty() bool {
	return h.SHA256 == emptySHA256 || h.SHA1 == emptySHA1 || h.MD5 == emptyMD5
}

// Compare reports whether h and o are the same bytes, using the
// strongest hash that both know. known is false when they share none.
func (h Hashes) Compare(o Hashes) (same, known bool) {
	switch {
	case h.SHA256 != "" && o.SHA256 != "":
		return h.SHA256 == o.SHA256, true
	case h.SHA1 != "" && o.SHA1 != "":
		return h.SHA1 == o.SHA1, true
	case h.MD5 != "" && o.MD5 != "":
		return h.MD5 == o.MD5, true
	}
	return false, false
}

// Same reports whether h and o are known to be the same bytes.
func (h Hashes) Same(o Hashes) bool {
	s, k := h.Compare(o)
	return s && k
}

// Merge fills the hashes h lacks from o, which must be the same bytes.
func (h Hashes) Merge(o Hashes) Hashes {
	if h.SHA256 == "" {
		h.SHA256 = o.SHA256
	}
	if h.SHA1 == "" {
		h.SHA1 = o.SHA1
	}
	if h.MD5 == "" {
		h.MD5 = o.MD5
	}
	if h.Audio == "" {
		h.Audio = o.Audio
	}
	return h
}

// Tri is a fact that may not be known yet.
type Tri int8

const (
	Unknown Tri = iota
	Yes
	No
)

// Formats of an Audio File.
const (
	FormatFLAC = "flac"
	FormatALAC = "alac"
	FormatMP3  = "mp3"
	FormatAAC  = "aac"
	// Vorbis and Opus, in Ogg.
	FormatVorbis = "vorbis"
	FormatOpus   = "opus"
)

// audioExt are the extensions of files that can be Audio Files.
var audioExt = map[string]bool{".flac": true, ".oga": true, ".ogg": true, ".opus": true, ".m4a": true,
	".mp4": true, ".m4b": true, ".caf": true, ".mp3": true}

// companionExt are the extensions of Companion Files: images, booklets,
// cue sheets, rip logs, notes and synced lyrics.
var companionExt = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
	".bmp": true, ".tif": true, ".tiff": true, ".pdf": true, ".cue": true, ".log": true, ".txt": true, ".lrc": true}

// AudioName reports whether p has the extension of an Audio File.
func AudioName(p string) bool { return audioExt[strings.ToLower(path.Ext(p))] }

// CompanionName reports whether p has the extension of a Companion File.
func CompanionName(p string) bool { return companionExt[strings.ToLower(path.Ext(p))] }

// File is one file in a listing, with what MediaLayer knows about it.
type File struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	Hashes  Hashes    `json:"hashes"`
	// Format is the Audio File format ("flac", "alac", "mp3", "aac", "vorbis", "opus") once
	// the file is read, or "" for a file that is not audio or not read.
	Format string `json:"format,omitempty"`
	// AudioHash is the hash of the audio without the tags, if known.
	AudioHash string `json:"audio_hash,omitempty"`
	// Decodes: MediaLayer can read (for FLAC and ALAC, decode) the file.
	Decodes Tri `json:"decodes,omitempty"`
	// Settled: two listings, 2 minutes or more apart, showed the same
	// size and modification time (rule 3), or MediaLayer itself put the
	// file there as listed (Settle.wrote).
	Settled bool `json:"settled"`
	// Fresh: the hashes come from this Sync's listing, from a read made
	// in this Sync, or from an Inventory scan that started after this
	// Sync's listing (Part 3, "Fresh facts"; R20). MediaLayer removes or
	// replaces a file only on fresh hashes.
	Fresh bool              `json:"fresh"`
	Tags  map[string]string `json:"tags,omitempty"`
}

// version is the file's hashes with its Audio Hash.
func (f *File) version() Hashes {
	h := f.Hashes
	h.Audio = f.AudioHash
	return h
}

// IsAudio reports whether the file is an Audio File: one MediaLayer can
// read, and for FLAC and ALAC decode. The second result is false when
// that is not known yet.
func (f *File) IsAudio() (audio, known bool) {
	if !AudioName(f.Path) {
		return false, true
	}
	switch f.Decodes {
	case Yes:
		return f.Format != "", true
	case No:
		return false, true
	}
	return false, false
}

// TrackState is the state of a track in the Catalog.
type TrackState string

const (
	Present TrackState = ""        // the file is on the Primary
	Missing TrackState = "missing" // gone from the Primary, no copy found (rule 9)
	Damaged TrackState = "damaged" // damaged on the Primary, no good copy found (rule 10)
)

// Track is the Catalog entry of one Library file.
type Track struct {
	FileID string `json:"file_id"`
	Path   string `json:"path"` // the Library Path
	Size   int64  `json:"size"`
	Hashes Hashes `json:"hashes"` // the current version
	// History are the older versions, oldest first.
	History   []Hashes          `json:"history,omitempty"`
	Format    string            `json:"format,omitempty"`
	AudioHash string            `json:"audio_hash,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
	Art       []string          `json:"art,omitempty"`
	State     TrackState        `json:"state,omitempty"`
	// Verified: MediaLayer read the current version back from the
	// Primary after it wrote it, or the version came from the Primary
	// itself (Part 3, "Check"). A Library file that is not Verified never
	// replaces a different file on a Secondary.
	Verified bool `json:"verified"`
	// FromTrash: put back by "Restore from Trash"; a Sync looks in each
	// Secondary's Trash for a copy before it copies the file.
	FromTrash bool `json:"from_trash,omitempty"`
	// ImportedFrom is the file that rule 18 imported this from, into an
	// album folder under music, as "source id:path"
	// ("ssd:alac/Artist/Album/01.m4a"), so that the rest of that album
	// follows it to the same folder.
	ImportedFrom string    `json:"imported_from,omitempty"`
	AddedAt      time.Time `json:"added_at"`
}

// Versions are the current version and the history, newest first.
func (t *Track) Versions() []Hashes {
	v := []Hashes{t.Hashes}
	for i := len(t.History) - 1; i >= 0; i-- {
		v = append(v, t.History[i])
	}
	return v
}

// Has reports whether h is in the File History of t (the current
// version included).
func (t *Track) Has(h Hashes) bool {
	for _, v := range t.Versions() {
		if v.Same(h) {
			return true
		}
	}
	return false
}

// IsCurrent reports whether h is the current version of t.
func (t *Track) IsCurrent(h Hashes) bool { return t.Hashes.Same(h) }

// sameAudioVersion reports whether h is a version of t with the audio
// t has now (or one whose audio is not known). A version with other
// audio is a different recording that was once at this path, not an
// older copy of this track.
func (t *Track) sameAudioVersion(h Hashes) bool {
	for _, v := range t.Versions() {
		if v.Same(h) && (v.Audio == "" || t.AudioHash == "" || v.Audio == t.AudioHash) {
			return true
		}
	}
	return false
}

// setVersion makes h the current version, keeping the old one in the
// File History.
func (t *Track) setVersion(h Hashes) {
	if t.Hashes.Same(h) {
		t.Hashes = t.Hashes.Merge(h)
		return
	}
	if t.Hashes.Known() {
		old := t.Hashes
		if old.Audio == "" {
			old.Audio = t.AudioHash
		}
		t.History = append(t.History, old)
	}
	t.Hashes = h
	if h.Audio != "" {
		t.AudioHash = h.Audio
	}
}

// Lossless reports a format whose damage MediaLayer finds by decoding.
func Lossless(format string) bool { return format == FormatFLAC || format == FormatALAC }

// Deletion is an entry in the Deletions Log.
type Deletion struct {
	ID     int64  `json:"id"`
	FileID string `json:"file_id"`
	Path   string `json:"path"`
	// History is the File History at the delete, the current version
	// last.
	History   []Hashes          `json:"history"`
	AudioHash string            `json:"audio_hash,omitempty"`
	Format    string            `json:"format,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
	Art       []string          `json:"art,omitempty"`
	DeletedAt time.Time         `json:"deleted_at"`
	Device    string            `json:"device"`
	// EmptiedAt is the time of "Empty Trash" for this track, or zero.
	EmptiedAt time.Time `json:"emptied_at,omitzero"`
}

// Has reports whether h is in the File History of the entry.
func (d *Deletion) Has(h Hashes) bool {
	for _, v := range d.History {
		if v.Same(h) {
			return true
		}
	}
	return false
}

// Catalog is the database of the Library, in memory. catalogdb.go keeps
// it in SQLite.
type Catalog struct {
	LibraryID string
	Tracks    map[string]*Track // by file id
	Deletions []*Deletion
	// Relinks: an old file id and the file id it now names (Part 3,
	// "Missing Tracks").
	Relinks map[string]string
	// NotDuplicates are pairs of file ids, the smaller first (R14).
	NotDuplicates map[[2]string]bool
	// Saves counts the saves of the Catalog: of two copies, the one with
	// more is the newer. The caller adds one before each save.
	Saves        int64
	nextDeletion int64
}

// NewCatalog is an empty Catalog for the Library id.
func NewCatalog(libraryID string) *Catalog {
	return &Catalog{LibraryID: libraryID, Tracks: map[string]*Track{}, Relinks: map[string]string{},
		NotDuplicates: map[[2]string]bool{}}
}

// Clone is a deep copy of c.
func (c *Catalog) Clone() *Catalog {
	n := NewCatalog(c.LibraryID)
	n.nextDeletion, n.Saves = c.nextDeletion, c.Saves
	for id, t := range c.Tracks {
		tt := *t
		tt.History = append([]Hashes(nil), t.History...)
		tt.Tags = cloneMap(t.Tags)
		tt.Art = append([]string(nil), t.Art...)
		n.Tracks[id] = &tt
	}
	for _, d := range c.Deletions {
		dd := *d
		dd.History = append([]Hashes(nil), d.History...)
		dd.Tags = cloneMap(d.Tags)
		dd.Art = append([]string(nil), d.Art...)
		n.Deletions = append(n.Deletions, &dd)
	}
	for k, v := range c.Relinks {
		n.Relinks[k] = v
	}
	for k, v := range c.NotDuplicates {
		n.NotDuplicates[k] = v
	}
	return n
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	n := make(map[string]string, len(m))
	for k, v := range m {
		n[k] = v
	}
	return n
}

// Sorted is the tracks in path order (and file id, for a Missing Track
// that shares a path).
func (c *Catalog) Sorted() []*Track {
	out := make([]*Track, 0, len(c.Tracks))
	for _, t := range c.Tracks {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].FileID < out[j].FileID
	})
	return out
}

// ByPath is the track that is the Library file at p (on the Primary's
// terms), or nil. A Missing Track is not a Library file at its path.
func (c *Catalog) ByPath(p string) *Track {
	k := PrimaryKey(p)
	for _, t := range c.Tracks {
		if t.State != Missing && PrimaryKey(t.Path) == k {
			return t
		}
	}
	return nil
}

// Resolve follows the relinks from a file id.
func (c *Catalog) Resolve(id string) string {
	for i := 0; i < 32; i++ {
		n, ok := c.Relinks[id]
		if !ok {
			return id
		}
		id = n
	}
	return id
}

// addDeletion adds an entry to the Deletions Log.
func (c *Catalog) addDeletion(d *Deletion) {
	for _, e := range c.Deletions {
		c.nextDeletion = max(c.nextDeletion, e.ID)
	}
	c.nextDeletion++
	d.ID = c.nextDeletion
	c.Deletions = append(c.Deletions, d)
}

// removeDeletion removes the entry with the id.
func (c *Catalog) removeDeletion(id int64) {
	for i, d := range c.Deletions {
		if d.ID == id {
			c.Deletions = append(c.Deletions[:i], c.Deletions[i+1:]...)
			return
		}
	}
}

// Duplicates are the groups of two or more Library files with the same
// Audio Hash, less the pairs marked "Not duplicates" (R14).
func (c *Catalog) Duplicates() [][]*Track {
	by := map[string][]*Track{}
	for _, t := range c.Sorted() {
		if t.AudioHash != "" && t.State != Missing {
			by[t.AudioHash] = append(by[t.AudioHash], t)
		}
	}
	var out [][]*Track
	for _, g := range by {
		var keep []*Track
		for _, t := range g {
			apart := true // from each other member, by a mark
			for _, u := range g {
				if u != t && !c.NotDuplicates[pairKey(t.FileID, u.FileID)] {
					apart = false
				}
			}
			if !apart {
				keep = append(keep, t)
			}
		}
		if len(keep) > 1 {
			out = append(out, keep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0].Path < out[j][0].Path })
	return out
}

func pairKey(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// MarkNotDuplicates records that two files are not Duplicates (R14).
func (c *Catalog) MarkNotDuplicates(a, b string) { c.NotDuplicates[pairKey(a, b)] = true }
