package library

import "fmt"

// Ref is a reference to a track from a Personal Database: a playlist
// item, a rating, a play count or a play (R16).
type Ref struct {
	LibraryID string `json:"library_id"`
	FileID    string `json:"file_id"`
	SHA256    string `json:"sha256,omitempty"`
	AudioHash string `json:"audio_hash,omitempty"`
	Path      string `json:"path,omitempty"`
	// Part is the track's number in the file's cue sheet, for a track of
	// a file a cue sheet splits; 0 for a whole file. R16 finds the file;
	// the part stays the same.
	Part int `json:"part,omitempty"`
}

// TrackID is the id the app knows the track by, once R16 has found its
// file as fileID: the file id, or for a part the file id, "-" and the
// part's number (as index.PartID makes it).
func (r Ref) TrackID(fileID string) string {
	if r.Part == 0 {
		return fileID
	}
	return fmt.Sprintf("%s-%d", fileID, r.Part)
}

// RefOf is the reference to t.
func (c *Catalog) RefOf(t *Track) Ref {
	return Ref{LibraryID: c.LibraryID, FileID: t.FileID, SHA256: t.Hashes.SHA256, AudioHash: t.AudioHash, Path: t.Path}
}

// Match is what Find found.
type Match struct {
	Track *Track
	// Step is the R16 step that found the track (1 to 5), 0 for none.
	Step int
	// Exact: steps 1 and 2. A match by step 3, 4 or 5 is a possible
	// match, which the user accepts first.
	Exact bool
	// NotAvailable: the track is deleted, missing or in another Library.
	NotAvailable bool
}

// Find finds the track of a reference (R16), in this order: the file id
// (or the one it was relinked to), the File Hash in each File History,
// the Audio Hash when one Library file has it, the Audio Hash and the
// path, and the path when the reference has no hash.
func (c *Catalog) Find(r Ref) Match {
	if r.LibraryID != c.LibraryID {
		return Match{NotAvailable: true}
	}
	if t := c.Tracks[c.Resolve(r.FileID)]; t != nil {
		if t.State == Missing {
			return Match{Track: t, Step: 1, Exact: true, NotAvailable: true}
		}
		return Match{Track: t, Step: 1, Exact: true}
	}
	live := c.Sorted()
	if r.SHA256 != "" {
		for _, t := range live {
			if t.State != Missing && t.Has(Hashes{SHA256: r.SHA256}) {
				return Match{Track: t, Step: 2, Exact: true}
			}
		}
	}
	if r.AudioHash != "" {
		var same []*Track
		for _, t := range live {
			if t.State != Missing && t.AudioHash == r.AudioHash {
				same = append(same, t)
			}
		}
		if len(same) == 1 {
			return Match{Track: same[0], Step: 3}
		}
		for _, t := range same {
			if t.Path == r.Path {
				return Match{Track: t, Step: 4}
			}
		}
	}
	if r.SHA256 == "" && r.AudioHash == "" && r.Path != "" {
		if t := c.ByPath(r.Path); t != nil {
			return Match{Track: t, Step: 5}
		}
	}
	return Match{NotAvailable: true}
}
