// Package index is the library's SQLite index: the schema from the
// architecture proposal (meta, file, tag, art, file_art and location)
// and the writes the indexer makes to it. Playlists are not here: they
// are in each device's Personal Database (internal/personal).
//
// The local database is a cache. The cloud holds snapshots of it in
// .medialayer/snapshots, made with Snapshot. The Mac app reads the same
// database file directly, so it is kept in WAL mode: the app can read
// while the indexer writes.
package index

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/oklog/ulid/v2"
	_ "modernc.org/sqlite" // the database/sql driver "sqlite"

	"github.com/stamler/medialayer/internal/media"
)

// SchemaVersion is stored in meta as "schema_version".
const SchemaVersion = "1"

// AudioHashVersion names how file.audio_sha256 is made, stored in meta as
// "audio_hash_version": "3" hashes lossless files' decoded samples (see media.pcmHash) and lossy files' audio
// bytes. An index opened with another version has its audio hashes
// cleared, so they are made again, and its damage marks too (see
// SetAudioError), as the new way may read those files.
const AudioHashVersion = "3"

const schema = `
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS file (
  id            TEXT PRIMARY KEY,
  path          TEXT NOT NULL UNIQUE,
  size          INTEGER NOT NULL,
  mtime         INTEGER NOT NULL,
  sha256        BLOB,
  audio_sha256  BLOB,
  audio_error   TEXT,
  audio_checked INTEGER,
  audio_start   INTEGER,
  format        TEXT NOT NULL,
  duration_ms   INTEGER,
  sample_rate   INTEGER,
  bit_depth     INTEGER,
  channels      INTEGER,
  header_pack   TEXT,
  header_offset INTEGER,
  header_length INTEGER,
  missing       INTEGER NOT NULL DEFAULT 0,
  added_at      INTEGER
);

CREATE TABLE IF NOT EXISTS tag (
  file_id TEXT NOT NULL REFERENCES file(id),
  key     TEXT NOT NULL,
  value   TEXT NOT NULL,
  seq     INTEGER NOT NULL,
  PRIMARY KEY (file_id, key, seq)
);

CREATE TABLE IF NOT EXISTS art (
  sha256      BLOB PRIMARY KEY,
  mime        TEXT NOT NULL,
  width       INTEGER,
  height      INTEGER,
  pack        TEXT NOT NULL,
  pack_offset INTEGER NOT NULL,
  pack_length INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS file_art (
  file_id    TEXT NOT NULL REFERENCES file(id),
  art_sha256 BLOB NOT NULL REFERENCES art(sha256),
  role       INTEGER NOT NULL,
  PRIMARY KEY (file_id, role, art_sha256)
);

CREATE TABLE IF NOT EXISTS location (
  file_id     TEXT NOT NULL REFERENCES file(id),
  replica     TEXT NOT NULL,
  cloud_id    TEXT NOT NULL,
  verified_at INTEGER,
  PRIMARY KEY (file_id, replica)
);

CREATE TABLE IF NOT EXISTS cue (
  path   TEXT PRIMARY KEY,
  size   INTEGER NOT NULL,
  mtime  INTEGER NOT NULL,
  stem   TEXT NOT NULL,
  sheet  TEXT
);

CREATE TABLE IF NOT EXISTS part (
  file_id     TEXT NOT NULL REFERENCES file(id),
  number      INTEGER NOT NULL,
  start_frame INTEGER NOT NULL,
  end_frame   INTEGER,
  cue         TEXT NOT NULL,
  PRIMARY KEY (file_id, number)
);

CREATE TABLE IF NOT EXISTS part_tag (
  file_id TEXT NOT NULL,
  number  INTEGER NOT NULL,
  key     TEXT NOT NULL,
  value   TEXT NOT NULL,
  seq     INTEGER NOT NULL,
  PRIMARY KEY (file_id, number, key, seq),
  FOREIGN KEY (file_id, number) REFERENCES part(file_id, number)
);

CREATE INDEX IF NOT EXISTS tag_lookup ON tag (key, value);
CREATE INDEX IF NOT EXISTS file_sha ON file (sha256);
CREATE INDEX IF NOT EXISTS file_audio ON file (audio_sha256);
`

// DB is an open index.
type DB struct {
	db   *sql.DB
	path string
}

// Open opens or creates the index at path.
func Open(path string) (*DB, error) {
	// One connection: writes are serialised anyway, and it keeps
	// transactions and pragmas on the same connection.
	uri := url.URL{Scheme: "file", Path: path,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	d := &DB{db: db, path: path}
	if v, err := d.Meta("schema_version"); err != nil {
		_ = db.Close()
		return nil, err
	} else if v == "" {
		if err := d.SetMeta("schema_version", SchemaVersion); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else if v != SchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("index schema version %s, want %s", v, SchemaVersion)
	}
	if err := d.addColumns(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add columns: %w", err)
	}
	if err := d.stampAdded(time.Now()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("stamp added_at: %w", err)
	}
	if v, err := d.Meta("audio_hash_version"); err != nil || v != AudioHashVersion {
		if err == nil {
			_, err = db.Exec(`UPDATE file SET audio_sha256 = NULL, audio_error = NULL, audio_checked = NULL
				WHERE audio_sha256 IS NOT NULL OR audio_error IS NOT NULL OR audio_checked IS NOT NULL`)
		}
		if err == nil {
			err = d.SetMeta("audio_hash_version", AudioHashVersion)
		}
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("reset audio hashes: %w", err)
		}
	}
	if err := d.repairText(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("repair tag text: %w", err)
	}
	return d, nil
}

// repairText applies media.RepairText to the tag values the index holds,
// once for each media.TextRepairVersion, so text read before a repair
// existed is shown repaired without reading the files again.
func (d *DB) repairText() error {
	if v, err := d.Meta("text_repair_version"); err != nil || v == media.TextRepairVersion {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Write first, so the transaction holds the write lock before it
	// reads: a write after a read can fail with SQLITE_BUSY_SNAPSHOT if
	// another connection committed in between.
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('text_repair_version', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, media.TextRepairVersion); err != nil {
		return err
	}
	changed := false
	for _, table := range []string{"tag", "part_tag"} {
		rows, err := tx.Query(`SELECT rowid, value FROM ` + table)
		if err != nil {
			return err
		}
		type fix struct {
			id    int64
			value string
		}
		var fixes []fix
		for rows.Next() {
			var f fix
			if err := rows.Scan(&f.id, &f.value); err != nil {
				_ = rows.Close()
				return err
			}
			if v := media.RepairText(f.value); v != f.value {
				fixes = append(fixes, fix{f.id, v})
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range fixes {
			if _, err := tx.Exec(`UPDATE `+table+` SET value = ? WHERE rowid = ?`, f.value, f.id); err != nil {
				return err
			}
		}
		changed = changed || len(fixes) > 0
	}
	if changed { // as MarkFilesChanged: a new version is due
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('dirty', '1'), ('files_dirty', '1')
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// addedColumns are the file table's columns added since schema version
// 1 was first made, which an older index lacks. Adding a column keeps the
// schema version: a device on an older release ignores it.
var addedColumns = []struct{ name, decl string }{
	{"audio_error", "TEXT"},
	{"audio_checked", "INTEGER"},
	{"added_at", "INTEGER"},
	{"audio_start", "INTEGER"},
}

// stampAdded gives each file row without an added_at the time now. A
// row lacks one when it was indexed before the column existed, or by a
// device on an older release: either way it is in the library by now.
// It is the backfill for libraries made before added_at, and as it
// touches only rows without a date, running it again changes nothing.
// When it stamps any, the files count as changed, so the next version
// published carries the dates and other devices take them rather than
// stamping their own.
func (d *DB) stampAdded(now time.Time) error {
	res, err := d.db.Exec(`UPDATE file SET added_at = ? WHERE added_at IS NULL`, now.UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return d.MarkFilesChanged()
}

// addColumns adds the columns an older index lacks.
func (d *DB) addColumns() error {
	have := map[string]bool{}
	rows, err := d.db.Query(`SELECT name FROM pragma_table_info('file')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range addedColumns {
		if !have[c.name] {
			if _, err := d.db.Exec(`ALTER TABLE file ADD COLUMN ` + c.name + ` ` + c.decl); err != nil {
				return err
			}
		}
	}
	return nil
}

// FileToHash is an indexed file the background pass should hash:
// NeedAudio when it has no audio_sha256 and no damage mark, NeedFile
// when it has no sha256 (the cloud listed none).
type FileToHash struct {
	Path                string
	Size, MTime         int64
	NeedAudio, NeedFile bool
}

// FilesToHash lists the present files of these formats that lack an
// audio_sha256 (and aren't marked damaged) or a sha256, by path.
func (d *DB) FilesToHash(formats ...string) ([]FileToHash, error) {
	var out []FileToHash
	for _, format := range formats {
		rows, err := d.db.Query(`SELECT path, size, mtime, audio_sha256 IS NULL AND audio_error IS NULL, sha256 IS NULL
			FROM file WHERE missing = 0 AND format = ?
			  AND ((audio_sha256 IS NULL AND audio_error IS NULL) OR sha256 IS NULL) ORDER BY path`, format)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var f FileToHash
			if err := rows.Scan(&f.Path, &f.Size, &f.MTime, &f.NeedAudio, &f.NeedFile); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out = append(out, f)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AudioHashCounts returns how many present files of these formats the
// index has, and how many of them have an audio_sha256.
func (d *DB) AudioHashCounts(formats ...string) (total, hashed int64, err error) {
	for _, format := range formats {
		var t, h int64
		if err := d.db.QueryRow(`SELECT count(*), count(audio_sha256) FROM file WHERE missing = 0 AND format = ?`,
			format).Scan(&t, &h); err != nil {
			return 0, 0, err
		}
		total, hashed = total+t, hashed+h
	}
	return total, hashed, nil
}

// AudioDamagedCount returns how many present files of these formats are
// marked damaged. A file with a hash isn't, whatever its mark says: a
// device on an older release records a hash without clearing the mark.
func (d *DB) AudioDamagedCount(formats ...string) (int64, error) {
	var total int64
	for _, format := range formats {
		var n int64
		if err := d.db.QueryRow(`SELECT count(*) FROM file WHERE missing = 0 AND format = ? AND audio_error IS NOT NULL AND audio_sha256 IS NULL`,
			format).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// SQL is the underlying database, for queries this package has no
// method for.
func (d *DB) SQL() *sql.DB { return d.db }

// Path is the database file.
func (d *DB) Path() string { return d.path }

// Meta returns a meta value, or "" if it is not set.
func (d *DB) Meta(key string) (string, error) {
	var v string
	err := d.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta sets a meta value.
func (d *DB) SetMeta(key, value string) error {
	return d.SetMetas(map[string]string{key: value})
}

// SetMetas sets meta values in one transaction: a quit leaves all of
// them set or none.
func (d *DB) SetMetas(kv map[string]string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for k, v := range kv {
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Known is what the index holds about a file, for deciding whether it
// needs indexing again.
type Known struct {
	ID      string
	Size    int64
	MTime   int64 // Unix ms
	SHA256  []byte
	Missing bool
}

// KnownFiles returns every indexed file by path.
func (d *DB) KnownFiles() (map[string]Known, error) {
	rows, err := d.db.Query(`SELECT id, path, size, mtime, sha256, missing FROM file`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Known{}
	for rows.Next() {
		var k Known
		var path string
		if err := rows.Scan(&k.ID, &path, &k.Size, &k.MTime, &k.SHA256, &k.Missing); err != nil {
			return nil, err
		}
		out[path] = k
	}
	return out, rows.Err()
}

// HasFile reports whether the index has a row for the file at path.
func (d *DB) HasFile(path string) (bool, error) {
	var n int
	err := d.db.QueryRow(`SELECT count(*) FROM file WHERE path = ?`, path).Scan(&n)
	return n > 0, err
}

// HasArt reports whether an image with this hash is already stored.
func (d *DB) HasArt(sha []byte) (bool, error) {
	var n int
	err := d.db.QueryRow(`SELECT count(*) FROM art WHERE sha256 = ?`, sha).Scan(&n)
	return n > 0, err
}

// File is one file to write to the index.
type File struct {
	Path    string
	Size    int64
	MTime   int64  // Unix ms
	SHA256  []byte // nil if the cloud gave none
	Replica string // e.g. "gdrive"
	CloudID string // the provider's file id
	Info    *media.Info
	Art     []FileArt
}

// FileArt links a file to a stored image.
type FileArt struct {
	SHA256 []byte
	Role   int // picture type
}

// Art is an image stored in an art pack.
type Art struct {
	SHA256        []byte
	MIME          string
	Width, Height int
	Pack          string
	Offset        int64
	Length        int64
}

// PutArt records an image stored in a pack. An image already recorded is
// left as it is.
func (d *DB) PutArt(a Art) error {
	_, err := d.db.Exec(`INSERT INTO art (sha256, mime, width, height, pack, pack_offset, pack_length)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (sha256) DO NOTHING`,
		a.SHA256, a.MIME, nullInt(a.Width), nullInt(a.Height), a.Pack, a.Offset, a.Length)
	return err
}

// PutFile writes a file, its tags, art links and location, replacing what
// the index held for that path. The file keeps its id, and the time it
// entered the library (added_at), if the path was already indexed. It
// returns the file's id.
func (d *DB) PutFile(f File) (string, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var id string
	err = tx.QueryRow(`SELECT id FROM file WHERE path = ?`, f.Path).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		id = NewID()
	} else if err != nil {
		return "", err
	}
	info := f.Info
	_, err = tx.Exec(`INSERT INTO file (id, path, size, mtime, sha256, format, duration_ms, sample_rate, bit_depth, channels, missing, added_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
		ON CONFLICT (id) DO UPDATE SET size = excluded.size, mtime = excluded.mtime, sha256 = excluded.sha256,
		  audio_sha256 = NULL, audio_error = NULL, audio_checked = NULL, audio_start = NULL, format = excluded.format, duration_ms = excluded.duration_ms,
		  sample_rate = excluded.sample_rate, bit_depth = excluded.bit_depth, channels = excluded.channels,
		  header_pack = NULL, header_offset = NULL, header_length = NULL, missing = 0`,
		id, f.Path, f.Size, f.MTime, f.SHA256, info.Format, nullInt64(info.DurationMS),
		nullInt(info.SampleRate), nullInt(info.BitDepth), nullInt(info.Channels), time.Now().UnixMilli())
	if err != nil {
		return "", fmt.Errorf("write file row: %w", err)
	}
	// A file read again has its cue sheet's tracks placed again, from
	// the cue table (see SetParts): its length may have changed.
	for _, q := range []string{`DELETE FROM tag WHERE file_id = ?`, `DELETE FROM file_art WHERE file_id = ?`,
		`DELETE FROM part_tag WHERE file_id = ?`, `DELETE FROM part WHERE file_id = ?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return "", err
		}
	}
	seqs := map[string]int{}
	for _, t := range info.Tags {
		seq := seqs[t.Key]
		seqs[t.Key]++
		if _, err := tx.Exec(`INSERT INTO tag (file_id, key, value, seq) VALUES (?, ?, ?, ?)`, id, t.Key, t.Value, seq); err != nil {
			return "", fmt.Errorf("write tag: %w", err)
		}
	}
	for _, a := range f.Art {
		if _, err := tx.Exec(`INSERT INTO file_art (file_id, art_sha256, role) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, id, a.SHA256, a.Role); err != nil {
			return "", fmt.Errorf("write file_art: %w", err)
		}
	}
	if f.Replica != "" {
		if _, err := tx.Exec(`INSERT INTO location (file_id, replica, cloud_id, verified_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (file_id, replica) DO UPDATE SET cloud_id = excluded.cloud_id, verified_at = excluded.verified_at`,
			id, f.Replica, f.CloudID, time.Now().UnixMilli()); err != nil {
			return "", fmt.Errorf("write location: %w", err)
		}
	}
	return id, tx.Commit()
}

// MarkFilesChanged records that file rows changed: meta "dirty" (a new
// version is due) and "files_dirty" (the files differ from the last
// version).
func (d *DB) MarkFilesChanged() error {
	_, err := d.db.Exec(`INSERT INTO meta (key, value) VALUES ('dirty', '1'), ('files_dirty', '1')
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`)
	return err
}

// MoveFile gives a file row a new path, for a file that was moved or
// renamed: it keeps its id. The path must not be
// indexed already. The row's modification time is cleared and its cloud
// locations dropped, so the file counts as changed until indexing its new
// path succeeds: a failed read is retried by the next sync, not skipped.
func (d *DB) MoveFile(id, path string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE file SET path = ?, missing = 0, mtime = 0 WHERE id = ?`, path, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM location WHERE file_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetMTimes sets files' modification times, by id, for files whose
// time a cloud keeps less finely than the index had it.
func (d *DB) SetMTimes(mtimes map[string]int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for id, mtime := range mtimes {
		if _, err := tx.Exec(`UPDATE file SET mtime = ? WHERE id = ?`, mtime, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetMissing marks files as missing (true) or present (false) by id.
func (d *DB) SetMissing(ids []string, missing bool) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE file SET missing = ? WHERE id = ?`, missing, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FilesWithoutArt returns the ids of present files with no image linked,
// by path.
func (d *DB) FilesWithoutArt() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT path, id FROM file f WHERE missing = 0
		AND NOT EXISTS (SELECT 1 FROM file_art a WHERE a.file_id = f.id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, id string
		if err := rows.Scan(&p, &id); err != nil {
			return nil, err
		}
		out[p] = id
	}
	return out, rows.Err()
}

// AddFileArt links an image to files.
func (d *DB) AddFileArt(fileIDs []string, sha []byte, role int) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range fileIDs {
		if _, err := tx.Exec(`INSERT INTO file_art (file_id, art_sha256, role) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, id, sha, role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ArtPacks lists the art packs the index refers to.
func (d *DB) ArtPacks() ([]string, error) {
	rows, err := d.db.Query(`SELECT DISTINCT pack FROM art ORDER BY pack`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FileLocation is what streaming needs to find a file in the cloud.
type FileLocation struct {
	Path    string
	Size    int64
	MTime   int64
	Format  string
	CloudID string // "" if no location row for the replica
	// AudioSHA is the file's audio_sha256, nil if not made yet, and
	// AudioStart the byte where its audio starts, -1 if not known.
	AudioSHA   []byte
	AudioStart int64
}

// Locate looks up a file by id.
func (d *DB) Locate(id, replica string) (FileLocation, error) {
	var l FileLocation
	var cloudID sql.NullString
	var start sql.NullInt64
	err := d.db.QueryRow(`SELECT f.path, f.size, f.mtime, f.format, l.cloud_id, f.audio_sha256, f.audio_start FROM file f
		LEFT JOIN location l ON l.file_id = f.id AND l.replica = ?
		WHERE f.id = ?`, replica, id).Scan(&l.Path, &l.Size, &l.MTime, &l.Format, &cloudID, &l.AudioSHA, &start)
	l.CloudID = cloudID.String
	l.AudioStart = -1
	if start.Valid {
		l.AudioStart = start.Int64
	}
	return l, err
}

// FileToStart is a file the start cache keeps the start of (see
// FilesToStart).
type FileToStart struct {
	Path        string
	Size, MTime int64
	Format      string
	DurationMS  int64 // 0 if not known
	AudioSHA    []byte
	AudioStart  int64 // -1 if not known
}

// FilesToStart lists the present files that have an audio hash and that
// the player reads as they are: MP3, and FLAC at 16 or 24 bits that no
// cue sheet splits (the player gets other files decoded, as WAVE).
func (d *DB) FilesToStart() ([]FileToStart, error) {
	rows, err := d.db.Query(`SELECT path, size, mtime, format, coalesce(duration_ms, 0), audio_sha256, coalesce(audio_start, -1) FROM file f
		WHERE missing = 0 AND audio_sha256 IS NOT NULL
		  AND (format = 'mp3' OR (format = 'flac' AND bit_depth IN (16, 24)))
		  AND NOT EXISTS (SELECT 1 FROM part p WHERE p.file_id = f.id)
		ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FileToStart
	for rows.Next() {
		var f FileToStart
		if err := rows.Scan(&f.Path, &f.Size, &f.MTime, &f.Format, &f.DurationMS, &f.AudioSHA, &f.AudioStart); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetAudioStart records n, the byte where the audio of the file at path
// starts, if the index holds it at this size and modification time (as
// SetAudioSHA matches), and reports whether it changed the row.
func (d *DB) SetAudioStart(path string, size, mtime, n int64) (bool, error) {
	return d.updateMarked(`UPDATE file SET audio_start = ?
		WHERE path = ? AND size = ? AND audio_start IS NOT ? AND
		(mtime = ? OR ((mtime % 1000 = 0 OR ? % 1000 = 0) AND abs(mtime - ?) < 1000))`,
		n, path, size, n, mtime, mtime, mtime)
}

// SetAudioSHA records the audio_sha256 of the file at path, if the index
// holds it at this size and modification time, and reports whether it
// did. A time that is a whole second, on either side, matches within
// that second, as rows keep the time of the cloud they were indexed on
// and Proton keeps times to the second. It clears any damage mark and
// sets audio_checked to now. It doesn't make a new version: the hash
// goes out with the next one.
func (d *DB) SetAudioSHA(path string, size, mtime int64, sha []byte) (bool, error) {
	if sha == nil {
		return false, errors.New("no audio hash")
	}
	return d.setAudio(path, size, mtime, sha, nil)
}

// SetFileSHA records the sha256 of the file at path, made by reading it
// whole where the cloud lists none (Proton lists only SHA-1), if the
// index holds it at this size and modification time (as SetAudioSHA
// matches) without one, and reports whether it did.
func (d *DB) SetFileSHA(path string, size, mtime int64, sha []byte) (bool, error) {
	if len(sha) != 32 {
		return false, errors.New("no file hash")
	}
	return d.updateMarked(`UPDATE file SET sha256 = ? WHERE sha256 IS NULL AND path = ? AND size = ? AND
		(mtime = ? OR ((mtime % 1000 = 0 OR ? % 1000 = 0) AND abs(mtime - ?) < 1000))`,
		sha, path, size, mtime, mtime, mtime)
}

// updateMarked runs an update and, if it changed a row, marks the index
// changed (meta "dirty"), in one transaction: a quit never leaves a
// change in the index that the next version leaves out.
func (d *DB) updateMarked(query string, args ...any) (bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('dirty', '1')
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SetAudioError marks the file at path damaged, as SetAudioSHA records a
// hash: its audio didn't decode, for reason, though it was read in full.
// The hash pass doesn't try a damaged file again until it changes (and
// is indexed again) or the audio hash version does.
func (d *DB) SetAudioError(path string, size, mtime int64, reason string) (bool, error) {
	if reason == "" {
		reason = "the audio doesn't decode"
	}
	return d.setAudio(path, size, mtime, nil, reason)
}

func (d *DB) setAudio(path string, size, mtime int64, sha, reason any) (bool, error) {
	return d.updateMarked(`UPDATE file SET audio_sha256 = ?, audio_error = ?, audio_checked = ?
		WHERE path = ? AND size = ? AND
		(mtime = ? OR ((mtime % 1000 = 0 OR ? % 1000 = 0) AND abs(mtime - ?) < 1000))`,
		sha, reason, time.Now().UnixMilli(), path, size, mtime, mtime, mtime)
}

// TrackCount is the number of tracks of the files that are not missing:
// a file a cue sheet splits counts its tracks, and any other file is one.
func (d *DB) TrackCount() (int64, error) {
	var n int64
	err := d.db.QueryRow(`SELECT coalesce(sum(max(1, (SELECT count(*) FROM part p WHERE p.file_id = f.id))), 0)
		FROM file f WHERE missing = 0`).Scan(&n)
	return n, err
}

// Snapshot writes a compacted copy of the index to dst, which must not
// exist. It is written under another name first, so a quit never leaves
// part of one at dst.
func (d *DB) Snapshot(dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("snapshot %s already exists", dst)
	}
	tmp := dst + ".tmp"
	for _, x := range []string{tmp, tmp + "-journal", tmp + "-wal", tmp + "-shm"} {
		_ = os.Remove(x)
	}
	if _, err := d.db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := syncFile(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// syncFile flushes the file at p to disk.
func syncFile(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// NewID makes a file id: a ULID, which any device can create
// without asking another.
func NewID() string {
	return ulid.MustNew(ulid.Now(), rand.Reader).String()
}

// HexSHA decodes a hex SHA-256 as the cloud reports it, or returns nil.
func HexSHA(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil
	}
	return b
}

func nullInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
