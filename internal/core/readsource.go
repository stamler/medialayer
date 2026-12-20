package core

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
)

// Choosing a source for each read (milestone 10, part one). A stream
// reads a file from a secondary instead of the primary when the
// secondary is a faster kind of source and holds a current copy. Writes
// still go only to the primary.
//
// A secondary holds a current copy when its last good sync, on this
// launch or an earlier one, copied the index's current version and no
// file row changed since, also while the next sync runs, until that sync
// changes it; a secondary whose sync on this launch paused or failed
// doesn't. Before a sync on this launch reaches it, the secondary's own
// .medialayer/member.json says which version it holds (seedMirrors). So
// after a launch the disk plays at once, trusted until the first sync
// checks it. Its copy must also be there at the index's size; anything
// else reads from the next source, and the primary is always last.

// readRank orders kinds of source, fastest first, before anything is
// measured: a local disk or folder, then an SMB server, then a cloud.
func readRank(s source) int {
	switch {
	case s.Remote == "" || s.Remote == localPrimary:
		return 0
	case s.sourceType() == smbType:
		return 1
	}
	return 2
}

// passOverFor is how long a secondary that failed a read is passed over.
const passOverFor = time.Minute

// readSources lists the secondaries a stream may read from, fastest
// first, all ahead of the primary, which the caller reads from last.
// A cloud secondary never comes before a cloud primary, so for now only
// disks and SMB servers are read instead of the primary.
func (c *Core) readSources() []source {
	db := c.currentDB()
	version := publishedVersion(db)
	if version == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	primary := readRank(source{Remote: c.primaryRemote()})
	var out []source
	for _, s := range c.settings.Secondaries {
		if v, ok := c.mirrors[s.ID].readable(); !ok || v != version || s.Adopt != "" || readRank(s) >= primary {
			continue
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return readRank(out[i]) < readRank(out[j]) })
	return out
}

// publishedVersion returns the version db was last published as, or 0 if
// none was or its file rows changed since.
func publishedVersion(db *index.DB) int {
	if db == nil {
		return 0
	}
	version, err := metaInt(db, "version")
	if err != nil {
		return 0
	}
	if d, err := db.Meta("files_dirty"); err != nil || d == "1" {
		return 0 // file rows changed since the last version
	}
	return version
}

// seedWait is how long seedMirrors waits for each secondary.
const seedWait = 5 * time.Second

// seedMirrors gives each disk or SMB secondary that no sync on this
// launch has reached yet the state its own member.json records, when
// that says it is synced to the index's current version: so it counts
// as current (holds) from launch, until this launch's sync checks it.
func (c *Core) seedMirrors(ctx context.Context) {
	db := c.currentDB()
	if db == nil {
		return
	}
	version, _ := metaInt(db, "version")
	versionID, _ := db.Meta("version_id")
	if version == 0 || versionID == "" {
		return
	}
	c.mu.Lock()
	secs := append([]source(nil), c.settings.Secondaries...)
	primary := readRank(source{Remote: c.primaryRemote()})
	c.mu.Unlock()
	for _, s := range secs {
		c.mu.Lock()
		seen := c.mirrors[s.ID] != nil
		c.mu.Unlock()
		if seen || s.Adopt != "" || readRank(s) >= primary || s.Remote == "" && diskOffline(s.Folder) {
			continue
		}
		// A server that doesn't answer soon is left to the sync.
		sctx, cancel := context.WithTimeout(ctx, seedWait)
		var m memberRecord
		f, err := c.openJobSource(sctx, s)
		if err == nil {
			var b []byte
			if b, err = readSmall(sctx, f, repoDir+"/member.json"); err == nil {
				err = json.Unmarshal(b, &m)
			}
		}
		cancel()
		if err != nil || m.State != "synced" || m.VersionID != versionID || m.Replica != s.ID {
			continue
		}
		c.mu.Lock()
		if c.mirrors == nil {
			c.mirrors = map[string]*mirrorState{}
		}
		if c.mirrors[s.ID] == nil {
			c.mirrors[s.ID] = &mirrorState{state: MirrorSynced, version: version, synced: m.SyncedAt}
		}
		c.mu.Unlock()
	}
}

// secondaryObject finds a file on a secondary, at path and size, or
// returns nil.
func (s *streamServer) secondaryObject(ctx context.Context, src source, path string, size int64) fs.Object {
	key := fsKey(src)
	s.mu.Lock()
	down := time.Since(s.down[key]) < passOverFor
	f, gen := s.srcFs[key], s.gen
	s.mu.Unlock()
	if down || (src.Remote == "" && diskOffline(src.Folder)) {
		return nil
	}
	if f == nil {
		var err error
		if f, err = s.c.openJobSource(ctx, src); err != nil {
			if ctx.Err() == nil {
				fs.Debugf(nil, "stream: open %s: %v", src.Folder, err)
				s.passOver(key)
			}
			return nil
		}
		s.mu.Lock()
		if s.gen == gen && s.srcFs[key] == nil {
			s.srcFs[key] = f
		}
		s.mu.Unlock()
	}
	o, err := f.NewObject(ctx, path)
	if err != nil {
		if ctx.Err() == nil {
			fs.Debugf(nil, "stream: %s on %s: %v", path, src.Folder, err)
			if !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorIsDir) {
				s.passOver(key) // the server, not the file: skip it for a while
			}
		}
		return nil
	}
	if o.Size() != size {
		fs.Debugf(o, "stream: %d bytes on %s, the index says %d", o.Size(), src.Folder, size)
		return nil
	}
	return o
}

// passOver marks a secondary as failing, so reads skip it for a while.
func (s *streamServer) passOver(key string) {
	s.mu.Lock()
	s.down[key] = time.Now()
	delete(s.srcFs, key) // looked up again when it is tried again
	s.mu.Unlock()
}

// failed is called when reading id's object o failed. It forgets o and,
// if o was on a secondary, passes that secondary over, then returns the
// object to read instead, of the same size, or nil if there is none: the
// primary failed, or the caller's request ended.
func (s *streamServer) failed(ctx context.Context, id string, o fs.Object) fs.Object {
	if ctx.Err() != nil {
		return nil
	}
	s.mu.Lock()
	e, ok := s.objs[id]
	if ok && e.o == o {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	var next fs.Object
	switch {
	case ok && e.o != o:
		next = e.o // another request already moved on
	case ok && e.src == nil:
		return nil // the primary failed: nothing to fall back to
	default:
		if ok {
			fs.Infof(o, "stream: reading from %s failed; trying the next source", e.src.Folder)
			s.passOver(fsKey(*e.src))
		}
		var err error
		if next, _, err = s.object(ctx, id); err != nil {
			return nil
		}
	}
	if next == o || next.Size() != o.Size() {
		return nil
	}
	return next
}

// openNext runs open on o and, while it fails, on the object from the
// next source, returning the object it ended on.
func openNext[T any](s *streamServer, ctx context.Context, id string, o fs.Object, open func(fs.Object) (T, error)) (T, fs.Object, error) {
	for {
		v, err := open(o)
		if err == nil || ctx.Err() != nil {
			return v, o, err
		}
		next := s.failed(ctx, id, o)
		if next == nil {
			return v, o, err
		}
		o = next
	}
}

// servedFile is a file a stream served, and the source it read from
// ("" for the primary).
type servedFile struct{ id, source string }

// maxServed bounds streamServer.served: the playing track and the one
// the player may be loading next, with room to spare.
const maxServed = 4

// noteServed records that id is being streamed from o, if o is still
// the cached object that says which source it is on.
func (s *streamServer) noteServed(id string, o fs.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.objs[id]
	if !ok || e.o != o {
		return // forgotten meanwhile: where o is from isn't known
	}
	src := ""
	if e.src != nil {
		src = e.src.ID
	}
	for i, f := range s.served {
		if f.id == id {
			s.served = append(s.served[:i], s.served[i+1:]...)
			break
		}
	}
	s.served = append(s.served, servedFile{id, src})
	if len(s.served) > maxServed {
		s.served = s.served[1:]
	}
}

// playing returns the files last streamed from a source ("" for the
// primary).
func (s *streamServer) playing(source string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, f := range s.served {
		if f.source == source {
			out = append(out, f.id)
		}
	}
	return out
}
