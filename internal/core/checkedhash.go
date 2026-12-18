package core

import (
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/media"
)

// checkedHash is what the Check after an upload read of a file on the
// Primary: its SHA-256 and audio hash, kept until the index has a row
// for the file (the next index pass lists it), so the hash pass doesn't
// download the file again to make them.
type checkedHash struct {
	size, mtime int64 // milliseconds
	file, audio []byte
}

// maxCheckedHashes bounds the hashes waiting for their rows.
const maxCheckedHashes = 50_000

// rememberChecked keeps the hashes a Check read of fl, a file on the
// Primary.
func (c *Core) rememberChecked(fl library.File) {
	if !library.InMusic(fl.Path) || isImage(fl.Path) || media.FormatOf(fl.Path) == "" {
		return // a file the index has no row for: a cover, a log
	}
	h := checkedHash{size: fl.Size, mtime: fl.ModTime.UnixMilli()}
	if b, err := hex.DecodeString(fl.Hashes.SHA256); err == nil && len(b) == 32 {
		h.file = b
	}
	if b, err := hex.DecodeString(fl.AudioHash); err == nil && len(b) == 32 {
		h.audio = b
	}
	if h.file == nil && h.audio == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked == nil {
		c.checked = map[string]checkedHash{}
	}
	if _, ok := c.checked[fl.Path]; !ok && len(c.checked) >= maxCheckedHashes {
		c.factsPending = true // the facts file has it: the next storeFacts
		return
	}
	c.checked[fl.Path] = h
}

// factsPendingSet notes that the Primary's facts changed, for the next
// index pass (storeFacts).
func (c *Core) factsPendingSet() {
	c.mu.Lock()
	c.factsPending = true
	c.mu.Unlock()
}

// movedChecked keeps the hashes kept for from for to, a move on the
// Primary of the same file.
func (c *Core) movedChecked(from, to string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h, ok := c.checked[from]; ok {
		delete(c.checked, from)
		c.checked[to] = h
	}
}

// storeChecked writes the kept hashes into db wherever it now has the
// file's row at that size and time, and forgets them; the others wait
// for a later index pass.
func (c *Core) storeChecked(db *index.DB) error {
	c.mu.Lock()
	todo := make(map[string]checkedHash, len(c.checked))
	for p, h := range c.checked {
		todo[p] = h
	}
	c.mu.Unlock()
	if len(todo) == 0 {
		return nil
	}
	marked := false
	for p, h := range todo {
		stored := false
		if h.file != nil {
			ok, err := db.SetFileSHA(p, h.size, h.mtime, h.file)
			if err != nil {
				return err
			}
			stored = stored || ok
		}
		if h.audio != nil {
			ok, err := db.SetAudioSHA(p, h.size, h.mtime, h.audio)
			if err != nil {
				return err
			}
			stored = stored || ok
		}
		// Each one stored marks the index changed with it, so it goes
		// out with the next index version.
		marked = marked || stored
		has := stored
		if !has {
			var err error
			if has, err = db.HasFile(p); err != nil {
				return err
			}
		}
		if has {
			// Stored, or the row is another version of the file: kept
			// no longer either way.
			c.mu.Lock()
			if cur, ok := c.checked[p]; ok && cur.size == h.size && cur.mtime == h.mtime {
				delete(c.checked, p)
			}
			c.mu.Unlock()
		}
	}
	if marked {
		fs.Debugf(nil, "index: stored the hashes uploads' checks read")
	}
	return nil
}

// storeFacts writes into db the hashes the facts file has for the
// Primary's files that the index lacks them for: files a Sync uploaded
// and read back, or read, before the app restarted (which empties
// Core.checked), so the hash pass needn't download them again. A fact
// matches a row of the same path and size, its time within the row's
// millisecond (the index keeps milliseconds, the facts nanoseconds).
// It runs on the first index pass of a run of the app; after that,
// Core.checked and the Sync's own reads (storeProbed) give the hashes
// as they come.
// It runs again when the Primary's facts changed in ways those don't
// cover (factsPending): a move of a file read before, or more checked
// files than Core.checked holds.
func (c *Core) storeFacts(db *index.DB) (err error) {
	c.mu.Lock()
	done := c.factsStored && !c.factsPending
	c.factsPending = false
	c.mu.Unlock()
	if done {
		return nil
	}
	defer func() {
		if err != nil {
			c.factsPendingSet() // tried again by the next index pass
		}
	}()
	todo, err := db.FilesToHash(hashFormats...)
	if err != nil {
		return err
	}
	if len(todo) > 0 {
		if err := c.storeFactsFor(db, todo); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.factsStored = true
	c.mu.Unlock()
	return nil
}

func (c *Core) storeFactsFor(db *index.DB, todo []index.FileToHash) error {
	need := make(map[string]index.FileToHash, len(todo))
	for _, t := range todo {
		need[t.Path] = t
	}
	c.mu.Lock()
	folder := fsKey(source{Remote: c.primaryRemote(), Folder: c.settings.Folder})
	c.mu.Unlock()
	st := openFacts(filepath.Join(c.dataDir, factsFile))
	for k, e := range st.m {
		rest, ok := strings.CutPrefix(k, folder+"\x00")
		if !ok {
			continue
		}
		parts := strings.Split(rest, "\x00")
		if len(parts) != 3 {
			continue
		}
		t, ok := need[parts[0]]
		size, err1 := strconv.ParseInt(parts[1], 10, 64)
		nano, err2 := strconv.ParseInt(parts[2], 10, 64)
		if !ok || err1 != nil || err2 != nil || size != t.Size || !sameMilli(time.Unix(0, nano).UnixMilli(), t.MTime) {
			continue
		}
		f := library.File{Path: t.Path, Size: t.Size, ModTime: time.UnixMilli(t.MTime)}
		if t.NeedFile {
			f.Hashes.SHA256 = e.SHA256
		}
		if t.NeedAudio {
			f.AudioHash = e.Audio // only where it has none: a damage mark stays
		}
		storeProbed(db, f)
	}
	return nil
}

// sameMilli is the index's match of two modification times in
// milliseconds (index.SetFileSHA): equal, or within a second when either
// is a whole second (a cloud that keeps only seconds).
func sameMilli(a, b int64) bool {
	if a == b {
		return true
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	return (a%1000 == 0 || b%1000 == 0) && d < 1000
}
