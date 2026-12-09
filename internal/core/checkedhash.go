package core

import (
	"encoding/hex"

	"github.com/rclone/rclone/fs"
	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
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
	if !library.InMusic(fl.Path) || isImage(fl.Path) || mediaFormat(fl.Path) == "" {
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
		return // the hash pass makes it instead
	}
	c.checked[fl.Path] = h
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
		if stored && !marked {
			if err := db.SetMeta("dirty", "1"); err != nil { // out with the next index version
				return err
			}
			marked = true
		}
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
