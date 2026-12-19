package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
)

// The hash pass gives every track of the primary its audio hash (see
// audiohash.go), in the background, one file at a time, then fills the
// start cache for the tracks that have one (startcache.go). It starts when a
// sync ends, well or not (while the app waits to try again), and stops when
// the next job starts, as jobs restore and
// rewrite the index; the next sync starts it again, carrying on with the
// files still without a hash. Hashes reach the index as they are made,
// and the index is marked changed so the next sync publishes them.
//
// It also makes the File Hash (the index's sha256) of each file whose
// cloud listed none (Proton lists only SHA-1), summing a FLAC as it
// decodes it and reading any other file whole once more.
//
// Each file is read in full, so the first pass downloads the library
// once. A file whose audio doesn't decode, though it was read in full, is
// marked damaged in the index, with the reason, and isn't tried again
// until it changes; one that couldn't be read is tried again only in a
// later session.

// hashFormats are the formats the pass hashes.
var hashFormats = []string{"flac", "mp3", "m4a", "caf", "oga", "vorbis", "opus"}

// AudioHashStatus is the hash pass's progress, as Status reports it.
type AudioHashStatus struct {
	Running bool  `json:"running"`
	Hashed  int64 `json:"hashed"`  // tracks with an audio hash
	Total   int64 `json:"total"`   // tracks the pass hashes
	Failed  int64 `json:"failed"`  // tracks it couldn't hash this session
	Damaged int64 `json:"damaged"` // tracks the index marks damaged
	// FileHashed counts the File Hashes this session's passes made, for
	// files whose cloud listed none.
	FileHashed int64 `json:"file_hashed"`
	// Current is the path of the file being checked, from the library
	// folder, and Position how many files of Total came before it this
	// pass (those already checked included); "" and 0 when no pass runs.
	Current  string `json:"current,omitempty"`
	Position int64  `json:"position,omitempty"`
}

// hashState is the hash pass's state in Core, under c.mu.
type hashState struct {
	cancel context.CancelFunc // stops the pass; nil once it was told to stop
	// done is closed when the pass's goroutine has ended; nil if none
	// runs. A stopped pass keeps it until it has ended, so no second pass
	// starts beside it and Close waits for it.
	done chan struct{}
	// again starts a new pass when the stopping one ends.
	again  bool
	status AudioHashStatus
	known  bool            // status has been counted
	failed map[string]bool // by hashFailKey, for this session
}

func hashFailKey(path string, size, mtime int64) string {
	return fmt.Sprintf("%s\x00%d\x00%d", path, size, mtime)
}

// startHashPassLocked starts the pass if it isn't running. The caller
// holds c.mu, and no job runs.
func (c *Core) startHashPassLocked() {
	if c.closed || c.settings.Folder == "" || c.db == nil || c.jobDone != nil {
		return
	}
	if c.hash.done != nil {
		if c.hash.cancel == nil {
			c.hash.again = true // after the stopping one ends
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.hash.cancel, c.hash.done, c.hash.again = cancel, done, false
	c.hash.status.Running = true
	db := c.db
	go func() {
		defer close(done)
		err := c.hashPass(ctx, db)
		if err != nil && ctx.Err() == nil {
			fs.Errorf(nil, "audio hash pass: %v", err)
		}
		if ctx.Err() == nil {
			c.mu.Lock()
			if c.db == db && c.hash.cancel != nil {
				// Filling isn't checking audio: the status says so.
				c.hash.status.Running, c.hash.status.Current, c.hash.status.Position = false, "", 0
			}
			c.mu.Unlock()
			if err := c.fillStarts(ctx, db); err != nil && ctx.Err() == nil {
				fs.Errorf(nil, "start cache: %v", err)
			}
		}
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.hash.cancel, c.hash.done = nil, nil
		c.hash.status.Running, c.hash.status.Current, c.hash.status.Position = false, "", 0
		if c.hash.again {
			c.hash.again = false
			c.startHashPassLocked()
		}
	}()
}

// stopHashPassLocked tells the pass to stop, if one runs. It ends soon
// after; waitHashPass waits for that. The caller holds c.mu.
func (c *Core) stopHashPassLocked() {
	if c.hash.cancel != nil {
		c.hash.cancel()
	}
	c.hash.cancel, c.hash.again = nil, false
	c.hash.status.Running, c.hash.status.Current, c.hash.status.Position = false, "", 0
}

// waitHashPass waits until no pass runs.
func (c *Core) waitHashPass() {
	for {
		c.mu.Lock()
		done := c.hash.done
		c.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// hashWriteOK runs write while holding hashWrite, unless the pass was
// told to stop. Jobs take hashWrite after stopping the pass, so no pass
// write lands during a job.
func (c *Core) hashWriteOK(ctx context.Context, write func() error) (bool, error) {
	c.hashWrite.Lock()
	defer c.hashWrite.Unlock()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return true, write()
}

// hashPass hashes the primary's files that have no audio hash yet,
// writing only to db, the index it started with.
func (c *Core) hashPass(ctx context.Context, db *index.DB) error {
	f, err := c.libraryFs(ctx)
	if err != nil {
		return err
	}
	total, hashed, err := db.AudioHashCounts(hashFormats...)
	if err != nil {
		return err
	}
	damaged, err := db.AudioDamagedCount(hashFormats...)
	if err != nil {
		return err
	}
	todo, err := db.FilesToHash(hashFormats...)
	if err != nil {
		return err
	}
	// update changes the status, unless another library replaced this one.
	update := func(u func(h *hashState)) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.db == db {
			u(&c.hash)
		}
	}
	update(func(h *hashState) {
		h.status.Total, h.status.Hashed, h.status.Damaged, h.known = total, hashed, damaged, true
		if h.failed == nil {
			h.failed = map[string]bool{}
		}
	})
	// Hashes the host helper made on the server's own disk, if it runs:
	// they go into the index only (see host.go).
	var inv *hostIndex
	if len(todo) > 0 {
		inv = loadHostIndex(ctx, f)
	}
	defer func() {
		if err := c.saveAudioHashes(nil); err != nil {
			fs.Errorf(nil, "save %s: %v", audioHashFile, err)
		}
	}()
	for i, t := range todo {
		if c.hashFileHook != nil {
			c.hashFileHook()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		update(func(h *hashState) {
			if h.cancel != nil { // not stopping
				h.status.Current, h.status.Position = t.Path, max(total-int64(len(todo)), 0)+int64(i)
			}
		})
		key := hashFailKey(t.Path, t.Size, t.MTime)
		c.mu.Lock()
		skip := c.hash.failed[key]
		c.mu.Unlock()
		if skip {
			continue
		}
		// record writes the file's hash or damage mark with set, which
		// reports whether a row took it.
		record := func(set func() (bool, error), counted func(h *hashState)) error {
			stored := false
			if _, err := c.hashWriteOK(ctx, func() error {
				// Each one stored marks the index changed with it, so the
				// hashes go out with the next index version.
				var err error
				stored, err = set()
				return err
			}); err != nil {
				return err
			}
			if stored {
				update(counted)
			}
			return nil
		}
		// store records sha for the file at p, as listed with size and mtime.
		store := func(p string, size, mtime int64, sha []byte) error {
			return record(func() (bool, error) { return db.SetAudioSHA(p, size, mtime, sha) },
				func(h *hashState) { h.status.Hashed++ })
		}
		// damage marks the file at p damaged, for reason.
		damage := func(p string, size, mtime int64, reason string) error {
			return record(func() (bool, error) { return db.SetAudioError(p, size, mtime, reason) },
				func(h *hashState) { h.status.Damaged++ })
		}
		// storeFile records the file's own SHA-256, which the cloud didn't
		// list.
		storeFile := func(p string, size, mtime int64, sha []byte) error {
			return record(func() (bool, error) { return db.SetFileSHA(p, size, mtime, sha) },
				func(h *hashState) { h.status.FileHashed++ })
		}
		needAudio, needFile := t.NeedAudio, t.NeedFile
		if needFile {
			if sha := inv.fileSHA(t.Path, t.Size, t.MTime); sha != nil {
				if err := storeFile(t.Path, t.Size, t.MTime, sha); err != nil {
					return err
				}
				needFile = false
			}
		}
		if needAudio {
			if sha := inv.audioSHA(t.Path, t.Size, t.MTime); sha != nil {
				if err := store(t.Path, t.Size, t.MTime, sha); err != nil {
					return err
				}
				needAudio = false
			} else if reason := inv.audioError(t.Path, t.Size, t.MTime); reason != "" {
				// The helper read the file on the server's own disk.
				if err := damage(t.Path, t.Size, t.MTime, reason); err != nil {
					return err
				}
				needAudio = false
			}
		}
		if !needAudio && !needFile {
			continue
		}
		o, err := f.NewObject(ctx, t.Path)
		if err != nil || o.Size() != t.Size || !sameTime(f, t.MTime, o.ModTime(ctx).UnixMilli()) {
			continue // changed since it was indexed: the next sync indexes it again
		}
		// From here the hashes are stored under the row's own path, size
		// and time, which the object was just checked against.
		fail := func(what string, err error) {
			fs.Errorf(o, "%s: %v", what, err)
			update(func(h *hashState) {
				h.failed[key] = true
				h.status.Failed++
			})
		}
		var fileSHA []byte
		if needAudio {
			sha, file, err := c.audioSHA(ctx, f, o, needFile)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				fail("audio hash", err)
				if d := (*audioDamage)(nil); errors.As(err, &d) {
					if err := damage(t.Path, t.Size, t.MTime, d.Error()); err != nil {
						return err
					}
				}
				// A damaged file's own hash waits for the next session.
				continue
			}
			if err := store(t.Path, t.Size, t.MTime, sha); err != nil {
				return err
			}
			fileSHA = file
		}
		if needFile && fileSHA == nil {
			// The audio hash was known, or its format isn't read whole.
			if fileSHA, err = hashFile(ctx, o); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				fail("file hash", err)
				continue
			}
		}
		if needFile {
			if err := storeFile(t.Path, t.Size, t.MTime, fileSHA); err != nil {
				return err
			}
		}
		if i%50 == 49 {
			if err := c.saveAudioHashes(nil); err != nil {
				fs.Errorf(nil, "save %s: %v", audioHashFile, err)
			}
		}
	}
	return nil
}
