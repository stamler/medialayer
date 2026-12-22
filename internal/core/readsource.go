package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
)

// Choosing a source for each read (milestone 10). A stream reads a file
// from the fastest source that holds a current copy. Writes still go
// only to the primary.
//
// A secondary holds a current copy when its last good sync, on this
// launch or an earlier one, copied the index's current version and no
// file row changed since, also while the next sync runs, until that sync
// changes it; a secondary whose sync on this launch paused or failed
// doesn't. Before a sync on this launch reaches it, the secondary's own
// .medialayer/member.json says which version it holds (seedMirrors). So
// after a launch the disk plays at once, trusted until the first sync
// checks it. Its copy must also be there at the index's size; anything
// else reads from the next source.

// readSource is a source a read may come from.
type readSource struct {
	source
	primary bool
}

// cloud reports a source over the internet: neither a disk nor a server
// on the local network.
func (s source) cloud() bool { return sourceRank(s.sourceType()) > sourceRank(smbType) }

// passOverFor is how long a source that failed a read is passed over.
const passOverFor = time.Minute

// primaryLocked is the primary as a source. The caller holds c.mu.
func (c *Core) primaryLocked() readSource {
	s, _, _ := c.sourceLocked(c.primaryID())
	return readSource{s, true}
}

// secondariesLocked are the secondaries as sources. The caller holds
// c.mu.
func (c *Core) secondariesLocked() []readSource {
	var out []readSource
	for _, s := range c.settings.Secondaries {
		out = append(out, readSource{s, false})
	}
	return out
}

// readSources lists the sources a stream may read from, fastest first:
// the primary, and each secondary that is current and not stopped. A
// stopped primary is read only when nothing else has the file.
func (c *Core) readSources() []readSource {
	version := publishedVersion(c.currentDB())
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []readSource{c.primaryLocked()}
	for _, s := range c.secondariesLocked() {
		if c.currentLocked(s.source, version) && !c.settings.Stopped[s.ID] {
			out = append(out, s)
		}
	}
	// By what they did lately once all are measured, and until then by
	// kind, the primary first of its kind.
	cost := map[string]time.Duration{}
	for _, s := range out {
		if d := c.stream.speedOf(s.ID).cost(); d > 0 {
			cost[s.ID] = d
		}
	}
	slices.SortStableFunc(out, func(a, b readSource) int {
		if len(cost) == len(out) {
			return cmp.Compare(cost[a.ID], cost[b.ID])
		}
		return cmp.Compare(sourceRank(a.sourceType()), sourceRank(b.sourceType()))
	})
	if c.settings.Stopped[c.primaryID()] {
		i := slices.IndexFunc(out, func(s readSource) bool { return s.primary })
		p := out[i]
		out = append(slices.Delete(out, i, i+1), p)
	}
	return out
}

// currentLocked reports whether a secondary holds every file of version,
// the index's (publishedVersion). The caller holds c.mu.
func (c *Core) currentLocked(s source, version int) bool {
	v, ok := c.mirrors[s.ID].readable()
	return ok && version != 0 && v == version && s.Adopt == ""
}

// stopped reports whether the user stopped a source.
func (c *Core) stopped(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings.Stopped[id]
}

// SetStopped stops playing from a source, or starts it again. What is
// streaming from it moves to another source at once, and nothing new is
// read from it. A secondary isn't synced either while it is stopped, so
// its disk or server can be taken away. It stays so until turned back on.
func (c *Core) SetStopped(id string, stopped bool) error {
	version := publishedVersion(c.currentDB())
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, _, ok := c.sourceLocked(id); !ok {
		return fmt.Errorf("no source %s", id)
	}
	old := c.settings.Stopped
	if old[id] == stopped {
		return nil
	}
	if stopped && c.relocating {
		return errors.New("the library is moving a source or changing its primary; wait for it to finish")
	}
	set := maps.Clone(old)
	if set == nil {
		set = map[string]bool{}
	}
	if stopped {
		set[id] = true
	} else {
		delete(set, id)
	}
	if stopped && set[c.primaryID()] && !slices.ContainsFunc(c.settings.Secondaries, func(s source) bool {
		return !set[s.ID] && c.currentLocked(s, version) && (s.Remote != "" || !diskOffline(s.Folder))
	}) {
		return errors.New("no other source has an up-to-date copy of the library to play from")
	}
	c.settings.Stopped = set
	if err := c.saveSettings(); err != nil {
		c.settings.Stopped = old
		return err
	}
	if !stopped {
		c.logActivity(ActivityUser, "You turned "+c.sourceLabelLocked(id)+" back on")
		c.stream.forgetAll()
		switch {
		case id == c.primaryID() || c.closed:
			return nil
		case c.jobDone != nil:
			c.approvedDuring = true // the running job starts a sync when it ends
			return nil
		}
		return c.startJobLocked(c.sync)
	}
	c.logActivity(ActivityUser, "You stopped playing from "+c.sourceLabelLocked(id))
	c.stream.leave(id)
	if m := c.mirrors[id]; c.cancel != nil && c.job.Phase == PhaseMirroring &&
		m != nil && m.state != MirrorOffline && m.state != MirrorError {
		c.cancel() // the sync that may be changing it; the job's end starts another
	}
	return nil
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
	stopped := c.settings.Stopped
	c.mu.Unlock()
	for _, s := range secs {
		c.mu.Lock()
		seen := c.mirrors[s.ID] != nil
		c.mu.Unlock()
		if seen || stopped[s.ID] || s.Adopt != "" || s.cloud() || s.Remote == "" && diskOffline(s.Folder) {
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

// sourceObject finds a file on a source, at path and, on a secondary,
// size. last says that src is the last source to choose.
func (s *streamServer) sourceObject(ctx context.Context, src readSource, last bool, path string, size int64) (fs.Object, error) {
	open := s.c.libraryFs
	if !src.primary {
		open = func(ctx context.Context) (fs.Fs, error) { return s.secondaryFs(ctx, src.source) }
	}
	o, err := answers(ctx, stallLimit(src.source, last), func() (fs.Object, error) {
		f, err := open(ctx)
		if err != nil {
			return nil, err
		}
		return f.NewObject(ctx, path)
	}, nil)
	if err != nil {
		if ctx.Err() == nil {
			fs.Debugf(nil, "stream: %s on %s: %v", path, src.Folder, err)
			if !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorIsDir) {
				s.passOver(fsKey(src.source)) // the server, not the file: skip it for a while
			}
		}
		return nil, err
	}
	if !src.primary && o.Size() != size {
		return nil, fmt.Errorf("%s: %d bytes on %s, the index says %d", path, o.Size(), src.Folder, size)
	}
	return o, nil
}

// secondaryFs opens a secondary for streams, once.
func (s *streamServer) secondaryFs(ctx context.Context, src source) (fs.Fs, error) {
	key := fsKey(src)
	s.mu.Lock()
	f, gen := s.srcFs[key], s.gen
	s.mu.Unlock()
	if f != nil {
		return f, nil
	}
	f, err := s.c.openJobSource(ctx, src)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.gen == gen && s.srcFs[key] == nil {
		s.srcFs[key] = f
	}
	s.mu.Unlock()
	return f, nil
}

// passOver marks a source as failing, so reads skip it for a while.
func (s *streamServer) passOver(key string) {
	s.mu.Lock()
	s.down[key] = time.Now()
	delete(s.srcFs, key) // looked up again when it is tried again
	s.mu.Unlock()
}

// failed is called when reading id's object e failed. It forgets e,
// passes its source over, and returns the object to read instead, of the
// same size, or false if there is none or the caller's request ended.
func (s *streamServer) failed(ctx context.Context, id string, e objEntry) (objEntry, bool) {
	if ctx.Err() != nil {
		return e, false
	}
	s.mu.Lock()
	cached := s.objs[id].o == e.o
	if cached {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	if cached { // else another request already moved on, or its client was replaced
		fs.Infof(e.o, "stream: reading from %s failed; trying the next source", e.src.Folder)
		s.passOver(fsKey(e.src.source))
	}
	next, _, err := s.object(ctx, id)
	if err != nil || next.o == e.o || cached && next.src.ID == e.src.ID || next.o.Size() != e.o.Size() {
		return e, false
	}
	return next, true
}

// servedFile is a file a stream served, and the source it read from.
type servedFile struct{ id, source string }

// maxServed bounds streamServer.served: the playing track and the one
// the player may be loading next, with room to spare.
const maxServed = 4

// noteServed records that id is being streamed from e's source.
func (s *streamServer) noteServed(id string, e objEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.served {
		if f.id == id {
			s.served = append(s.served[:i], s.served[i+1:]...)
			break
		}
	}
	s.served = append(s.served, servedFile{id, e.src.ID})
	if len(s.served) > maxServed {
		s.served = s.served[1:]
	}
}

// playing returns the files last streamed from a source.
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
