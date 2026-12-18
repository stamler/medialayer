package library

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// The path model (docs/library-spec.md, Part 1, "The path model").
//
// A path here is always a Relative Path: slash separated, from the top
// folder of its Source, with no leading slash.

// PathRules is what one Source can hold, and how it compares names.
type PathRules struct {
	// CaseInsensitive: the Source ignores the case of letters, so
	// "Blue" and "blue" are one name there (statement 7).
	CaseInsensitive bool
	// Refused are the characters the Source refuses in a name, for
	// example `:` on an SMB share.
	Refused string
	// MaxName is the longest name, in bytes, that the Source holds; 0 is
	// no limit.
	MaxName int
	// MaxPath is the longest Relative Path, in bytes; 0 is no limit.
	MaxPath int
}

// Rules for the kinds of Source MediaLayer knows.
var (
	// LocalRules: a Mac disk (APFS, case-insensitive by default).
	LocalRules = PathRules{CaseInsensitive: true, MaxName: 255}
	// SMBRules: an SMB share. Windows' and Samba's refused characters,
	// the ones that a share maps or refuses, whatever the server.
	SMBRules = PathRules{CaseInsensitive: true, Refused: `\:*?"<>|`, MaxName: 255}
	// ProtonRules: Proton Drive, which is not known to tell names apart
	// by case.
	ProtonRules = PathRules{CaseInsensitive: true, MaxName: 255}
	// DriveRules: Google Drive, which keeps any name and tells case apart.
	DriveRules = PathRules{}
	// PosixRules: a Linux disk.
	PosixRules = PathRules{MaxName: 255}
)

var fold = cases.Fold()

// NFC is p in Unicode NFC form (statement 6).
func NFC(p string) string { return norm.NFC.String(p) }

// Key is the form in which two paths are one path on a Source with
// these rules: NFC always, and with case folded where the Source
// ignores case.
func (r PathRules) Key(p string) string {
	k := NFC(p)
	if r.CaseInsensitive {
		k = fold.String(k)
	}
	return k
}

// PrimaryKey is the key of a path on the Primary: NFC only. On the
// Primary, names that differ only in case are different names, so a
// rename of "blue" to "Blue" is a move (statement 7).
func PrimaryKey(p string) string { return NFC(p) }

// CanHold reports why the Source can't hold p, or nil.
func (r PathRules) CanHold(p string) error {
	if r.MaxPath > 0 && len(p) > r.MaxPath {
		return fmt.Errorf("the path is longer than %d bytes", r.MaxPath)
	}
	for _, name := range strings.Split(p, "/") {
		if name == "" || name == "." || name == ".." {
			return fmt.Errorf("the path has an empty or relative name")
		}
		if r.MaxName > 0 && len(name) > r.MaxName {
			return fmt.Errorf("the name %q is longer than %d bytes", name, r.MaxName)
		}
		for _, c := range name {
			if c < 0x20 || strings.ContainsRune(r.Refused, c) {
				return fmt.Errorf("the name %q has the character %q", name, c)
			}
		}
		if r.windowsNames() && (strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".")) {
			// SMB (Windows rules) drops a trailing space or dot.
			return fmt.Errorf("the name %q ends in a space or a dot", name)
		}
	}
	return nil
}

// windowsNames: the Source follows Windows' naming rules (an SMB share),
// which also drop a trailing space or dot from a name.
func (r PathRules) windowsNames() bool { return strings.ContainsRune(r.Refused, '\\') }

// Sanitize makes p a path the Source can hold: each refused character
// becomes "_", and a name that is too long is shortened, keeping its
// extension (statement 7, last item). A path the Source can hold comes
// back unchanged.
func (r PathRules) Sanitize(p string) string {
	if r.CanHold(p) == nil {
		return p
	}
	names := strings.Split(p, "/")
	for i, name := range names {
		var b strings.Builder
		for _, c := range name {
			if c < 0x20 || strings.ContainsRune(r.Refused, c) {
				b.WriteByte('_')
			} else {
				b.WriteRune(c)
			}
		}
		name = b.String()
		if r.windowsNames() {
			for strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
				name = name[:len(name)-1] + "_"
			}
		}
		if name == "" || name == "." || name == ".." {
			name = "_"
		}
		if r.MaxName > 0 && len(name) > r.MaxName {
			ext := ""
			if i == len(names)-1 {
				ext = path.Ext(name)
				if len(ext) > r.MaxName/2 {
					ext = ""
				}
			}
			name = truncUTF8(strings.TrimSuffix(name, ext), r.MaxName-len(ext)) + ext
		}
		names[i] = name
	}
	return strings.Join(names, "/")
}

// truncUTF8 cuts s to at most n bytes, at a character boundary.
func truncUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// WithSuffix is p with " (n)" before its extension: "A/Track.flac" and
// 2 give "A/Track (2).flac" (Part 3, "How MediaLayer copies, imports and
// restores").
func WithSuffix(p string, n int) string {
	dir, base := path.Split(p)
	ext := path.Ext(base)
	if ext == base { // ".flac" alone, or no extension: no stem to keep apart
		ext = ""
	}
	return dir + strings.TrimSuffix(base, ext) + fmt.Sprintf(" (%d)", n) + ext
}

// FreePath returns p, or p with the first suffix that is free by taken,
// which is called with the Primary's key of each candidate.
func FreePath(p string, taken func(key string) bool, key func(string) string) string {
	if !taken(key(p)) {
		return p
	}
	for n := 2; ; n++ {
		q := WithSuffix(p, n)
		if !taken(key(q)) {
			return q
		}
	}
}

// MusicDir is the folder of a Source that holds its music. The index
// shows only the audio files under it. The folders beside it are for
// the media to come: video/movies, video/shows, video/personal and
// photos.
const MusicDir = "audio/music"

// InMusic reports whether p is under MusicDir.
func InMusic(p string) bool { return strings.HasPrefix(p, MusicDir+"/") }

// MediaRoots are the top folders of a Source that hold media: audio
// (MusicDir) and the folders to come beside it.
var MediaRoots = []string{"audio", "video", "photos"}

// FormatFolders are top folder names that only sort music by format, as
// in a folder with flac/ and alac/ beside each other. An import drops
// such a folder, so the formats share one Artist/Album tree.
var FormatFolders = []string{"flac", "alac", "mp3", "aac", "m4a", "wav", "aiff", "aif",
	"ogg", "opus", "wma", "ape", "dsd", "dsf", "lossless", "lossy"}

// formatFolder is p's first name if it is a format folder (FormatFolders,
// any case) with something under it, and p without it.
func formatFolder(p string) (format, rest string) {
	top, rest, ok := strings.Cut(p, "/")
	if ok {
		for _, f := range FormatFolders {
			if strings.EqualFold(top, f) {
				return top, rest
			}
		}
	}
	return "", p
}

// inMediaRoot reports whether p is under one of the MediaRoots.
func inMediaRoot(p string, key func(string) string) bool {
	top, _, ok := strings.Cut(p, "/")
	if !ok {
		return false
	}
	for _, r := range MediaRoots {
		if key(top) == key(r) {
			return true
		}
	}
	return false
}

// ImportPath is where a file new on a Secondary at p goes on the
// Primary: its own path, under music (MusicDir, when set) if it is
// outside the media folders, as in a folder of music added as a source,
// laid out as Artist/Album/... A format folder at the top (flac/,
// alac/, FormatFolders) is dropped there, so its artists merge with the
// Library's. The file on the Secondary is then moved there too, on its
// own server (rule 18, statement 7). key is the Primary's name key
// (PathRules.Key), which may ignore case. The plan may put an album in
// another folder than this (ImportAlbum).
func ImportPath(music, p string, key func(string) string) string {
	if music == "" || inMediaRoot(p, key) {
		return p
	}
	_, rest := formatFolder(p)
	return music + "/" + rest
}

// ImportAlbum is the album folder of p, a file that ImportPath puts
// under music: Artist/Album, the first two folders under the format
// folder, with any disc or bonus folders inside it; or, right in a
// format folder, the one folder there ("flac/Artist - Album"). src is
// that folder on the Secondary ("alac/Artist/Album"), rel the same
// folder as it is under music ("Artist/Album"), and format the format
// folder's name, if any. ok is false for a file that is in no such
// folder.
func ImportAlbum(p string) (src, rel, format string, ok bool) {
	format, rest := formatFolder(p)
	parts := strings.SplitN(rest, "/", 3)
	switch {
	case len(parts) == 3:
		rel = parts[0] + "/" + parts[1]
	case len(parts) == 2 && format != "":
		rel = parts[0]
	default:
		return "", "", "", false
	}
	src = rel
	if format != "" {
		src = format + "/" + rel
	}
	return src, rel, format, true
}

// Ignored reports a path that MediaLayer ignores on every Source (Part
// 3, "Files that MediaLayer ignores"): each top-level folder whose name
// starts with ".medialayer" (the folder itself, and the renamed folders
// of other Libraries), and operating-system files anywhere.
func Ignored(p string) bool {
	names := strings.Split(p, "/")
	if strings.HasPrefix(names[0], ".medialayer") {
		return true
	}
	for _, n := range names {
		if SystemName(n) {
			return true
		}
	}
	return PartialUpload(names[len(names)-1])
}

// PartialUpload reports a name rclone gives a file while it copies it to
// a backend that writes in place (name.<8 hex>.partial): a copy cut
// short, never a file of the Library. The hex depends on the file
// copied, so a later copy of a changed file doesn't write over one left
// behind; a Secondary's sync removes those, a Primary's are left alone.
func PartialUpload(base string) bool {
	rest, ok := strings.CutSuffix(base, ".partial")
	if !ok || len(rest) < 10 || rest[len(rest)-9] != '.' {
		return false
	}
	for _, r := range rest[len(rest)-8:] {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// SystemName reports a name that an operating system keeps in folders.
func SystemName(base string) bool {
	switch base {
	case ".DS_Store", ".Spotlight-V100", ".fseventsd", ".Trashes", ".TemporaryItems",
		".DocumentRevisions-V100", ".localized", "Icon\r", "desktop.ini", "Thumbs.db", "@eaDir", "#recycle":
		return true
	}
	return strings.HasPrefix(base, "._")
}

// sameButCase reports whether a and b are the same name in NFC except
// for the case of letters.
func sameButCase(a, b string) bool {
	return NFC(a) != NFC(b) && fold.String(NFC(a)) == fold.String(NFC(b))
}
