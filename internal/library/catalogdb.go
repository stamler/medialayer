package library

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the SQLite driver
)

// The Catalog as a SQLite database (Part 5, "The Catalog"). Each
// Snapshot is a whole file: SaveCatalog writes a new one, through a
// temporary name. The Catalog holds no playlists, ratings, play counts
// or facts about one device.

// CatalogSchema is the version of the schema below.
const CatalogSchema = "1"

const catalogSchema = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE files (
	file_id    TEXT PRIMARY KEY,
	path       TEXT NOT NULL,
	size       INTEGER NOT NULL,
	sha256     TEXT, sha1 TEXT, md5 TEXT,
	audio_hash TEXT,
	format     TEXT,
	state      TEXT NOT NULL DEFAULT '',
	verified   INTEGER NOT NULL DEFAULT 0,
	from_trash INTEGER NOT NULL DEFAULT 0,
	tags       TEXT,
	art        TEXT,
	added_at   INTEGER NOT NULL
);
CREATE INDEX files_path ON files(path);
CREATE INDEX files_sha256 ON files(sha256);
CREATE INDEX files_audio ON files(audio_hash);
CREATE TABLE file_history (
	file_id TEXT NOT NULL,
	seq     INTEGER NOT NULL,
	sha256  TEXT, sha1 TEXT, md5 TEXT, audio_hash TEXT,
	PRIMARY KEY (file_id, seq)
);
CREATE INDEX file_history_sha256 ON file_history(sha256);
CREATE TABLE deletions (
	id         INTEGER PRIMARY KEY,
	file_id    TEXT NOT NULL,
	path       TEXT NOT NULL,
	audio_hash TEXT,
	format     TEXT,
	tags       TEXT,
	art        TEXT,
	deleted_at INTEGER NOT NULL,
	device     TEXT NOT NULL,
	emptied_at INTEGER
);
CREATE TABLE deletion_history (
	deletion_id INTEGER NOT NULL,
	seq         INTEGER NOT NULL,
	sha256      TEXT, sha1 TEXT, md5 TEXT, audio_hash TEXT,
	PRIMARY KEY (deletion_id, seq)
);
CREATE TABLE relinks (old_id TEXT PRIMARY KEY, new_id TEXT NOT NULL);
CREATE TABLE imports (file_id TEXT PRIMARY KEY, from_folder TEXT NOT NULL);
CREATE TABLE not_duplicates (a TEXT NOT NULL, b TEXT NOT NULL, PRIMARY KEY (a, b));
`

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func jsonStr(v any) any {
	b, _ := json.Marshal(v)
	if string(b) == "null" || string(b) == "{}" || string(b) == "[]" {
		return nil
	}
	return string(b)
}

// SaveCatalog writes c as a new Snapshot at p.
func SaveCatalog(p string, c *Catalog) error {
	tmp := filepath.Join(filepath.Dir(p), "."+filepath.Base(p)+".tmp")
	// A write cut short by a quit can leave its journal beside the
	// temporary file: SQLite would take it as this new file's own.
	for _, x := range []string{tmp, tmp + "-journal", tmp + "-wal", tmp + "-shm"} {
		_ = os.Remove(x)
	}
	db, err := sql.Open("sqlite", tmp)
	if err != nil {
		return err
	}
	err = func() error {
		if _, err := db.Exec(catalogSchema); err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for k, v := range map[string]string{"schema": CatalogSchema, "library_id": c.LibraryID,
			"next_deletion": fmt.Sprint(c.nextDeletion), "saves": fmt.Sprint(c.Saves)} {
			if _, err := tx.Exec(`INSERT INTO meta VALUES (?, ?)`, k, v); err != nil {
				return err
			}
		}
		for _, t := range c.Sorted() {
			if _, err := tx.Exec(`INSERT INTO files VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.FileID, t.Path, t.Size,
				nullStr(t.Hashes.SHA256), nullStr(t.Hashes.SHA1), nullStr(t.Hashes.MD5), nullStr(t.AudioHash),
				nullStr(t.Format), string(t.State), t.Verified, t.FromTrash, jsonStr(t.Tags), jsonStr(t.Art),
				t.AddedAt.UnixMilli()); err != nil {
				return err
			}
			if t.ImportedFrom != "" {
				if _, err := tx.Exec(`INSERT INTO imports VALUES (?,?)`, t.FileID, t.ImportedFrom); err != nil {
					return err
				}
			}
			for i, h := range t.History {
				if _, err := tx.Exec(`INSERT INTO file_history VALUES (?,?,?,?,?,?)`, t.FileID, i, nullStr(h.SHA256),
					nullStr(h.SHA1), nullStr(h.MD5), nullStr(h.Audio)); err != nil {
					return err
				}
			}
		}
		for _, d := range c.Deletions {
			var emptied any
			if !d.EmptiedAt.IsZero() {
				emptied = d.EmptiedAt.UnixMilli()
			}
			if _, err := tx.Exec(`INSERT INTO deletions VALUES (?,?,?,?,?,?,?,?,?,?)`, d.ID, d.FileID, d.Path,
				nullStr(d.AudioHash), nullStr(d.Format), jsonStr(d.Tags), jsonStr(d.Art), d.DeletedAt.UnixMilli(),
				d.Device, emptied); err != nil {
				return err
			}
			for i, h := range d.History {
				if _, err := tx.Exec(`INSERT INTO deletion_history VALUES (?,?,?,?,?,?)`, d.ID, i, nullStr(h.SHA256),
					nullStr(h.SHA1), nullStr(h.MD5), nullStr(h.Audio)); err != nil {
					return err
				}
			}
		}
		for o, n := range c.Relinks {
			if _, err := tx.Exec(`INSERT INTO relinks VALUES (?,?)`, o, n); err != nil {
				return err
			}
		}
		for k := range c.NotDuplicates {
			if _, err := tx.Exec(`INSERT INTO not_duplicates VALUES (?,?)`, k[0], k[1]); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, p)
}

// LoadCatalog reads a Snapshot.
func LoadCatalog(p string) (*Catalog, error) {
	if _, err := os.Stat(p); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	meta := map[string]string{}
	rows, err := db.Query(`SELECT key, value FROM meta`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		meta[k] = v
	}
	_ = rows.Close()
	if meta["schema"] != CatalogSchema {
		return nil, fmt.Errorf("catalog schema %q, want %s", meta["schema"], CatalogSchema)
	}
	c := NewCatalog(meta["library_id"])
	_, _ = fmt.Sscan(meta["next_deletion"], &c.nextDeletion)
	_, _ = fmt.Sscan(meta["saves"], &c.Saves)
	ns := func(s sql.NullString) string { return s.String }
	rows, err = db.Query(`SELECT file_id, path, size, sha256, sha1, md5, audio_hash, format, state, verified,
		from_trash, tags, art, added_at FROM files`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t Track
		var s256, s1, m5, ah, format, tags, art sql.NullString
		var added int64
		var state string
		if err := rows.Scan(&t.FileID, &t.Path, &t.Size, &s256, &s1, &m5, &ah, &format, &state, &t.Verified,
			&t.FromTrash, &tags, &art, &added); err != nil {
			_ = rows.Close()
			return nil, err
		}
		t.Hashes = Hashes{SHA256: ns(s256), SHA1: ns(s1), MD5: ns(m5), Audio: ns(ah)}
		t.AudioHash, t.Format, t.State = ns(ah), ns(format), TrackState(state)
		t.AddedAt = time.UnixMilli(added).UTC()
		if tags.Valid {
			_ = json.Unmarshal([]byte(tags.String), &t.Tags)
		}
		if art.Valid {
			_ = json.Unmarshal([]byte(art.String), &t.Art)
		}
		c.Tracks[t.FileID] = &t
	}
	_ = rows.Close()
	// Where rule 18 imported files from (Track.ImportedFrom). A Snapshot
	// written before this table has none.
	if rows, err := db.Query(`SELECT file_id, from_folder FROM imports`); err == nil {
		for rows.Next() {
			var id, from string
			if err := rows.Scan(&id, &from); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if t := c.Tracks[id]; t != nil {
				t.ImportedFrom = from
			}
		}
		_ = rows.Close()
	} else if !strings.Contains(err.Error(), "no such table") {
		return nil, err
	}
	hist := func(q string, each func(id any, h Hashes)) error {
		rows, err := db.Query(q)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id any
			var s256, s1, m5, ah sql.NullString
			if err := rows.Scan(&id, &s256, &s1, &m5, &ah); err != nil {
				return err
			}
			each(id, Hashes{SHA256: ns(s256), SHA1: ns(s1), MD5: ns(m5), Audio: ns(ah)})
		}
		return rows.Err()
	}
	if err := hist(`SELECT file_id, sha256, sha1, md5, audio_hash FROM file_history ORDER BY file_id, seq`,
		func(id any, h Hashes) {
			if t := c.Tracks[fmt.Sprint(asString(id))]; t != nil {
				t.History = append(t.History, h)
			}
		}); err != nil {
		return nil, err
	}
	rows, err = db.Query(`SELECT id, file_id, path, audio_hash, format, tags, art, deleted_at, device, emptied_at
		FROM deletions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*Deletion{}
	for rows.Next() {
		var d Deletion
		var ah, format, tags, art sql.NullString
		var deleted int64
		var emptied sql.NullInt64
		if err := rows.Scan(&d.ID, &d.FileID, &d.Path, &ah, &format, &tags, &art, &deleted, &d.Device,
			&emptied); err != nil {
			_ = rows.Close()
			return nil, err
		}
		d.AudioHash, d.Format = ns(ah), ns(format)
		d.DeletedAt = time.UnixMilli(deleted).UTC()
		if emptied.Valid {
			d.EmptiedAt = time.UnixMilli(emptied.Int64).UTC()
		}
		if tags.Valid {
			_ = json.Unmarshal([]byte(tags.String), &d.Tags)
		}
		if art.Valid {
			_ = json.Unmarshal([]byte(art.String), &d.Art)
		}
		c.Deletions = append(c.Deletions, &d)
		byID[d.ID] = &d
	}
	_ = rows.Close()
	if err := hist(`SELECT deletion_id, sha256, sha1, md5, audio_hash FROM deletion_history ORDER BY deletion_id, seq`,
		func(id any, h Hashes) {
			var n int64
			switch v := id.(type) {
			case int64:
				n = v
			}
			if d := byID[n]; d != nil {
				d.History = append(d.History, h)
			}
		}); err != nil {
		return nil, err
	}
	for _, q := range []struct {
		sql string
		add func(a, b string)
	}{
		{`SELECT old_id, new_id FROM relinks`, func(a, b string) { c.Relinks[a] = b }},
		{`SELECT a, b FROM not_duplicates`, func(a, b string) { c.NotDuplicates[[2]string{a, b}] = true }},
	} {
		rows, err := db.Query(q.sql)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a, b string
			if err := rows.Scan(&a, &b); err != nil {
				_ = rows.Close()
				return nil, err
			}
			q.add(a, b)
		}
		_ = rows.Close()
	}
	return c, nil
}

func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	}
	return fmt.Sprint(v)
}

// ErrNoCatalog is returned for a path with no Snapshot.
var ErrNoCatalog = errors.New("no catalog")
