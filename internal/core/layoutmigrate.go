package core

// TEMPORARY: the move of each library's music into audio/music/.
//
// Libraries made before library.MusicDir kept their music at the top of
// each Source. Each sync, under the sync lock, moves what is still at a
// Source's top into audio/music/ on the cloud's own servers (a folder
// at a time where the cloud can), and rewrites the paths this device
// keeps (the index, the Catalog, the facts read of files, settle.json
// and audio-hashes.json), so every track keeps its id, and nothing is
// read or copied again. Every step is idempotent: a path already under
// audio/, video/ or photos/ is left as it is.
//
// Delete this file and its calls (marked "TEMPORARY: layout") once every
// library has moved.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
)

// layoutTops are the top-level folders of the new layout.
var layoutTops = []string{"audio", "video", "photos"}

// layoutPath is where p goes in the new layout, and whether it moves.
// What is under a layout folder stays, and so do the names every Source
// ignores (.medialayer, the system's files) and the system folders at
// the top of a share.
func layoutPath(p string) (string, bool) {
	top, _, _ := strings.Cut(p, "/")
	if top == "" || library.Ignored(top) || systemTop(top) {
		return p, false
	}
	for _, t := range layoutTops {
		if strings.EqualFold(top, t) {
			return p, false
		}
	}
	return library.MusicDir + "/" + p, true
}

// systemTop reports the folders that disks, NAS and file servers keep
// at the top of a volume or share.
func systemTop(name string) bool {
	switch strings.ToLower(name) {
	case "lost+found", ".snapshot", ".snapshots", "#snapshot", "@recycle", "@recently-snapshot",
		"$recycle.bin", "system volume information", ".recycle", ".trash":
		return true
	}
	return strings.HasPrefix(name, ".Trash-")
}

// moveToLayout moves what is at the top of f into audio/music/, on the
// cloud's servers, and returns how many entries it moved. It refuses to
// copy: a Source that can't move files on its servers is left as it is.
func moveToLayout(ctx context.Context, f fs.Fs) (int, error) {
	entries, err := f.List(ctx, "")
	if err != nil {
		return 0, err
	}
	var todo fs.DirEntries
	for _, e := range entries {
		if _, ok := layoutPath(e.Remote()); !ok {
			continue
		}
		if _, ok := e.(fs.Directory); ok {
			// A library inside this one (a secondary set up in the
			// primary, say) is not moved: the paths this device keeps
			// would move without it.
			in, err := f.List(ctx, e.Remote()+"/"+repoDir)
			if err == nil && len(in) > 0 {
				return 0, fmt.Errorf("%s holds a MediaLayer library of its own; move it out of this folder first", e.Remote())
			}
			if err != nil && !absent(err) {
				return 0, fmt.Errorf("look in %s: %w", e.Remote(), err)
			}
		}
		todo = append(todo, e)
	}
	if len(todo) == 0 {
		return 0, nil
	}
	// The layout's folders must be spelled as the index looks for them:
	// on a Source that ignores case, "Audio" would take audio/music/ in.
	for _, e := range entries {
		for _, t := range layoutTops {
			if strings.EqualFold(e.Remote(), t) && e.Remote() != t {
				return 0, fmt.Errorf("rename %s to %s first", e.Remote(), t)
			}
		}
		if _, ok := e.(fs.Directory); ok && e.Remote() == "audio" {
			in, err := f.List(ctx, "audio")
			if err != nil {
				return 0, fmt.Errorf("list audio: %w", err)
			}
			for _, x := range in {
				if x.Remote() != library.MusicDir && !library.Ignored(x.Remote()) {
					return 0, fmt.Errorf("audio/ already holds %s; move it out of audio/ first", x.Remote())
				}
			}
		}
	}
	feat := f.Features()
	if feat.Move == nil {
		return 0, errors.New("this cloud can't move files on its servers")
	}
	if err := checkLease(ctx); err != nil {
		return 0, err
	}
	if err := f.Mkdir(ctx, library.MusicDir); err != nil {
		return 0, fmt.Errorf("make %s: %w", library.MusicDir, err)
	}
	moveObject := func(o fs.Object) error {
		if err := checkLease(ctx); err != nil {
			return err
		}
		dst, _ := layoutPath(o.Remote())
		if _, err := f.NewObject(ctx, dst); err == nil {
			return fmt.Errorf("both %s and %s exist; move or remove one of them by hand", o.Remote(), dst)
		} else if !errors.Is(err, fs.ErrorObjectNotFound) {
			return fmt.Errorf("look for %s: %w", dst, err)
		}
		if _, err := feat.Move(ctx, o, dst); err != nil {
			return fmt.Errorf("move %s: %w", o.Remote(), err)
		}
		return nil
	}
	n := 0
	for _, e := range todo {
		switch e := e.(type) {
		case fs.Object:
			if err := moveObject(e); err != nil {
				return n, err
			}
		case fs.Directory:
			if err := checkLease(ctx); err != nil {
				return n, err
			}
			dst, _ := layoutPath(e.Remote())
			if feat.DirMove != nil {
				err := feat.DirMove(ctx, f, e.Remote(), dst)
				if err == nil {
					fs.Logf(f, "moved %s to %s", e.Remote(), dst)
					n++
					continue
				}
				if !errors.Is(err, fs.ErrorDirExists) && !errors.Is(err, fs.ErrorCantDirMove) {
					return n, fmt.Errorf("move %s: %w", e.Remote(), err)
				}
			}
			// The folder is in audio/music/ already (a move cut short),
			// or the cloud moves files only: one file at a time.
			var objs []fs.Object
			err := walk.ListR(ctx, f, e.Remote(), true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
				for _, x := range entries {
					if o, ok := x.(fs.Object); ok {
						objs = append(objs, o)
					}
				}
				return nil
			})
			if err != nil {
				return n, fmt.Errorf("list %s: %w", e.Remote(), err)
			}
			for _, o := range objs {
				if err := moveObject(o); err != nil {
					return n, err
				}
			}
			if err := checkLease(ctx); err != nil {
				return n, err
			}
			if err := operations.Rmdirs(ctx, f, e.Remote(), false); err != nil {
				fs.Errorf(f, "remove the emptied %s: %v", e.Remote(), err)
			}
			fs.Logf(f, "moved the files of %s to %s", e.Remote(), dst)
		}
		n++
	}
	return n, nil
}

// layoutIndex rewrites the index's paths into the new layout, keeping
// each file's id, and marks the index changed so the next version
// carries them to the Sources and other devices.
func layoutIndex(db *index.DB) error {
	if db == nil {
		return nil
	}
	rows, err := db.SQL().Query(`SELECT id, path FROM file`)
	if err != nil {
		return err
	}
	moves := map[string]string{}
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			_ = rows.Close()
			return err
		}
		if np, ok := layoutPath(p); ok {
			moves[id] = np
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(moves) == 0 {
		return nil
	}
	// A path an older build already indexed in audio/music/ keeps that
	// row; the old one stays where it is, and indexing marks it missing.
	for id, p := range moves {
		var other string
		err := db.SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, p).Scan(&other)
		switch {
		case err == nil:
			fs.Logf(nil, "index: %s is indexed already; its old row stays", p)
			delete(moves, id)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	if len(moves) == 0 {
		return nil
	}
	// Marked first, so a crash after the commit still publishes the paths.
	if err := db.MarkFilesChanged(); err != nil {
		return err
	}
	tx, err := db.SQL().Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for id, p := range moves {
		if _, err := tx.Exec(`UPDATE file SET path = ? WHERE id = ?`, p, id); err != nil {
			return fmt.Errorf("move %s in the index: %w", p, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fs.Logf(nil, "index: moved %d paths into %s", len(moves), library.MusicDir)
	return nil
}

// layoutCatalog rewrites the Catalog's paths into the new layout.
func layoutCatalog(cat *library.Catalog) {
	n := 0
	for _, t := range cat.Tracks {
		if p, ok := layoutPath(t.Path); ok {
			t.Path = p
			n++
		}
	}
	for _, d := range cat.Deletions {
		if p, ok := layoutPath(d.Path); ok {
			d.Path = p
			n++
		}
	}
	if n > 0 {
		fs.Logf(nil, "Catalog: moved %d paths into %s", n, library.MusicDir)
	}
}

// layout rewrites the facts' paths into the new layout. A key is
// folder, path, size and time, joined by NULs; the folder holds one too.
func (st *factStore) layout() {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, e := range st.m {
		parts := strings.Split(k, "\x00")
		if len(parts) < 4 {
			continue
		}
		i := len(parts) - 3
		p, ok := layoutPath(parts[i])
		if !ok {
			continue
		}
		parts[i] = p
		nk := strings.Join(parts, "\x00")
		if _, taken := st.m[nk]; !taken {
			st.m[nk] = e
		}
		delete(st.m, k)
		st.dirty = true
	}
}

// layoutSettle rewrites settle.json's paths into the new layout.
func layoutSettle(st *library.Settle) {
	for _, m := range st.Seen {
		for p, v := range m {
			if np, ok := layoutPath(p); ok {
				if _, taken := m[np]; !taken {
					m[np] = v
				}
				delete(m, p)
			}
		}
	}
	for _, m := range st.Gone {
		for p, v := range m {
			if np, ok := layoutPath(p); ok {
				if _, taken := m[np]; !taken {
					m[np] = v
				}
				delete(m, p)
			}
		}
	}
}

// layoutAudioHashes rewrites the paths in audio-hashes.json's keys
// (those kept by path: v<n>:at:<config>NUL<path>:<size>:<time>). The
// caller holds c.mu.
func (c *Core) layoutAudioHashes() {
	c.loadAudioHashes()
	for k, v := range c.audioHashes {
		head, rest, ok := strings.Cut(k, "\x00")
		if !ok || !strings.Contains(head, ":at:") {
			continue
		}
		j := strings.LastIndexByte(rest, ':')
		if j < 0 {
			continue
		}
		i := strings.LastIndexByte(rest[:j], ':')
		if i < 0 {
			continue
		}
		if _, err := strconv.ParseInt(rest[i+1:j], 10, 64); err != nil {
			continue
		}
		p, moved := layoutPath(rest[:i])
		if !moved {
			continue
		}
		nk := head + "\x00" + p + rest[i:]
		if _, taken := c.audioHashes[nk]; !taken {
			c.audioHashes[nk] = v
		}
		delete(c.audioHashes, k)
		c.audioHashesDirty = true
	}
}
