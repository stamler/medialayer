package index

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/stamler/medialayer/internal/media"
)

// A cue sheet beside a FLAC file that is a whole CD splits it into
// tracks ("parts"). The file stays one file in the library; the index
// lists its parts, and the app shows and plays each part as a track of
// its own, with the id PartID gives it.
//
// The cue table holds each cue sheet the indexer read, so a sync reads
// only the sheets that are new or changed. The part and part_tag tables
// hold the tracks of each file a sheet names, placed again whenever the
// sheet or the file changes.

// PartID is the id of track n of a file a cue sheet splits. File ids are
// ULIDs, which never hold "-".
func PartID(fileID string, n int) string { return fileID + "-" + strconv.Itoa(n) }

// SplitPartID splits a track id into its file id and its part number:
// 0 for a whole file.
func SplitPartID(id string) (fileID string, n int, err error) {
	f, num, ok := strings.Cut(id, "-")
	if !ok {
		return id, 0, nil
	}
	n, err = strconv.Atoi(num)
	if err != nil || n < 1 || f == "" {
		return "", 0, fmt.Errorf("bad track id %q", id)
	}
	return f, n, nil
}

// Cue is a cue sheet as the indexer read it.
type Cue struct {
	Path  string
	Size  int64
	MTime int64 // Unix ms
	// Stem is the lower-case name without extension of the one file the
	// sheet describes (media.CueSheet.CueFileStem), or "" for a sheet that
	// describes several files or didn't parse.
	Stem  string
	Sheet *media.CueSheet // nil when Stem is ""
}

// Version names this reading of the sheet, for SetParts.
func (c Cue) Version() string { return fmt.Sprintf("%s\x00%d\x00%d", c.Path, c.Size, c.MTime) }

// Cues returns every cue sheet read, by path.
func (d *DB) Cues() (map[string]Cue, error) {
	rows, err := d.db.Query(`SELECT path, size, mtime, stem, sheet FROM cue`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Cue{}
	for rows.Next() {
		var c Cue
		var sheet sql.NullString
		if err := rows.Scan(&c.Path, &c.Size, &c.MTime, &c.Stem, &sheet); err != nil {
			return nil, err
		}
		if c.Stem != "" && sheet.Valid {
			c.Sheet = &media.CueSheet{}
			if err := json.Unmarshal([]byte(sheet.String), c.Sheet); err != nil {
				continue // left out, so the sheet is read again
			}
		}
		out[c.Path] = c
	}
	return out, rows.Err()
}

// PutCue records a cue sheet read, replacing what the index had for its
// path.
func (d *DB) PutCue(c Cue) error {
	var sheet any
	if c.Sheet != nil && c.Stem != "" {
		b, err := json.Marshal(c.Sheet)
		if err != nil {
			return err
		}
		sheet = string(b)
	}
	_, err := d.db.Exec(`INSERT INTO cue (path, size, mtime, stem, sheet) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (path) DO UPDATE SET size = excluded.size, mtime = excluded.mtime,
		  stem = excluded.stem, sheet = excluded.sheet`, c.Path, c.Size, c.MTime, c.Stem, sheet)
	return err
}

// DeleteCue forgets a cue sheet that is gone.
func (d *DB) DeleteCue(path string) error {
	_, err := d.db.Exec(`DELETE FROM cue WHERE path = ?`, path)
	return err
}

// PartFile is a present file a cue sheet could split.
type PartFile struct {
	ID         string
	Path       string
	DurationMS int64
	// Cue is the Version of the sheet its parts came from, "" if it has
	// none.
	Cue string
}

// PartFiles lists the present FLAC files (native or in Ogg), with the
// sheet their parts came from.
func (d *DB) PartFiles() ([]PartFile, error) {
	rows, err := d.db.Query(`SELECT f.id, f.path, coalesce(f.duration_ms, 0),
		  coalesce((SELECT p.cue FROM part p WHERE p.file_id = f.id LIMIT 1), '')
		FROM file f WHERE f.missing = 0 AND f.format IN ('flac', 'oga')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PartFile
	for rows.Next() {
		var f PartFile
		if err := rows.Scan(&f.ID, &f.Path, &f.DurationMS, &f.Cue); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetParts replaces a file's parts with these, from the sheet whose
// Version is cue. No parts clears them: the file is one track again.
func (d *DB) SetParts(fileID, cue string, parts []media.CuePart) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// audio_start too: the start cache entry is filled again, with the
	// starts of the new tracks.
	for _, q := range []string{`DELETE FROM part_tag WHERE file_id = ?`, `DELETE FROM part WHERE file_id = ?`,
		`UPDATE file SET audio_start = NULL WHERE id = ?`} {
		if _, err := tx.Exec(q, fileID); err != nil {
			return err
		}
	}
	for _, p := range parts {
		var end any
		if p.End >= 0 {
			end = p.End
		}
		if _, err := tx.Exec(`INSERT INTO part (file_id, number, start_frame, end_frame, cue) VALUES (?, ?, ?, ?, ?)`,
			fileID, p.Number, p.Start, end, cue); err != nil {
			return fmt.Errorf("write part: %w", err)
		}
		seqs := map[string]int{}
		for _, t := range p.Tags {
			seq := seqs[t.Key]
			seqs[t.Key]++
			if _, err := tx.Exec(`INSERT INTO part_tag (file_id, number, key, value, seq) VALUES (?, ?, ?, ?, ?)`,
				fileID, p.Number, t.Key, t.Value, seq); err != nil {
				return fmt.Errorf("write part tag: %w", err)
			}
		}
	}
	return tx.Commit()
}

// PartCount is how many parts a file has: 0 for a file no cue sheet
// splits.
func (d *DB) PartCount(fileID string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT count(*) FROM part WHERE file_id = ?`, fileID).Scan(&n)
	return n, err
}

// ErrNoPart is returned by Part for a track the index doesn't list.
var ErrNoPart = errors.New("no such track in the file")

// Part returns where part n of a file starts and ends, in CD frames; end
// is -1 for the last part, which runs to the end of the file.
func (d *DB) Part(fileID string, n int) (start, end int64, err error) {
	var e sql.NullInt64
	err = d.db.QueryRow(`SELECT start_frame, end_frame FROM part WHERE file_id = ? AND number = ?`,
		fileID, n).Scan(&start, &e)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ErrNoPart
	}
	if err != nil {
		return 0, 0, err
	}
	if !e.Valid {
		return start, -1, nil
	}
	return start, e.Int64, nil
}

// Parts returns a file's parts in order, with their tags; none for a
// file no cue sheet splits.
func (d *DB) Parts(fileID string) ([]media.CuePart, error) {
	rows, err := d.db.Query(`SELECT number, start_frame, coalesce(end_frame, -1) FROM part
		WHERE file_id = ? ORDER BY number`, fileID)
	if err != nil {
		return nil, err
	}
	var out []media.CuePart
	for rows.Next() {
		var p media.CuePart
		if err := rows.Scan(&p.Number, &p.Start, &p.End); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		tags, err := d.db.Query(`SELECT key, value FROM part_tag WHERE file_id = ? AND number = ? ORDER BY rowid`,
			fileID, out[i].Number)
		if err != nil {
			return nil, err
		}
		for tags.Next() {
			var t media.Tag
			if err := tags.Scan(&t.Key, &t.Value); err != nil {
				_ = tags.Close()
				return nil, err
			}
			out[i].Tags = append(out[i].Tags, t)
		}
		_ = tags.Close()
		if err := tags.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FileTags returns a file's tags, in the order the file holds them.
func (d *DB) FileTags(fileID string) ([]media.Tag, error) {
	rows, err := d.db.Query(`SELECT key, value FROM tag WHERE file_id = ? ORDER BY rowid`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []media.Tag
	for rows.Next() {
		var t media.Tag
		if err := rows.Scan(&t.Key, &t.Value); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
