package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
)

// Moving a source's folder (Move… on a source) puts the whole library
// folder, the primary's or a secondary's, inside another folder on the
// same account. The provider moves it on its servers in one step: a
// folder move on Google Drive and Proton Drive, a rename on an SMB share
// (within one share) or a local disk (within one disk). Where that
// isn't possible the move is refused, never done by copying.
//
// The job holds the primary's sync lock, so no other device syncs while
// the folder moves, and then syncs, which writes the new place into
// repo.json. Everything this device keeps by folder (the facts read of
// files, and the primary's audio hashes) follows, so nothing is read
// again.

// movable reports whether a source of type t can be moved, and why not.
func movable(t string) error {
	switch t {
	case "drive", protonType, smbType, "local":
		return nil
	}
	return fmt.Errorf("a %s folder can't be moved here", t)
}

// moveTarget is where folder goes when moved into into under the name
// name ("" keeps its name), on a source of type t: into/name. It
// refuses what would not be one quick move on the provider.
func moveTarget(t, folder, into, name string) (string, error) {
	if err := movable(t); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = path.Base(filepath.ToSlash(folder))
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") ||
		(t == smbType && strings.ContainsAny(name, `\:*?"<>|`)) {
		return "", fmt.Errorf("%q can't be a folder's name", name)
	}
	var to string
	if t == "local" {
		if !filepath.IsAbs(into) {
			return "", fmt.Errorf("%q is not a folder path", into)
		}
		into = filepath.Clean(into)
		to = filepath.Join(into, name)
		if to == folder {
			return "", errors.New("the folder is there already")
		}
		if into == folder || strings.HasPrefix(into, folder+string(filepath.Separator)) {
			return "", errors.New("a folder can't be moved into itself")
		}
		return to, nil
	}
	into = strings.Trim(into, "/")
	for _, part := range strings.Split(into, "/") {
		if into != "" && (part == "" || part == "." || part == "..") {
			return "", fmt.Errorf("%q is not a folder path", into)
		}
	}
	to = path.Join(into, name)
	if to == folder {
		return "", errors.New("the folder is there already")
	}
	if into == folder || strings.HasPrefix(into, folder+"/") {
		return "", errors.New("a folder can't be moved into itself")
	}
	if t == smbType {
		share, _, _ := strings.Cut(strings.Trim(folder, "/"), "/")
		if into == "" {
			return "", errors.New("pick a folder inside a share, not the server itself")
		}
		if other, _, _ := strings.Cut(into, "/"); other != share {
			return "", fmt.Errorf("pick a folder in the share %s: a move to another share would copy every file", share)
		}
	}
	return to, nil
}

// MoveSource moves the folder of source id (the primary or a secondary)
// into the folder into on the same account, as name ("" keeps its
// name), and then syncs. into is a folder on the source's remote (""
// for the top of the drive), or an absolute path for a local folder.
func (c *Core) MoveSource(id, into, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobDone != nil {
		return errors.New("the library is syncing; wait for it to finish")
	}
	if c.closed {
		return errors.New("the core is closed")
	}
	s, primary, ok := c.sourceLocked(id)
	if !ok {
		return fmt.Errorf("no source %s", id)
	}
	to, err := moveTarget(s.sourceType(), s.Folder, into, name)
	if err != nil {
		return err
	}
	if s.Remote == "" {
		if diskOffline(s.Folder) {
			return errOffline
		}
		if !primary {
			if err := checkLocalFolder(to); err != nil {
				return err
			}
		}
	}
	// It must not land in or around another of the library's folders.
	others := []source{}
	if !primary {
		p, _, _ := c.sourceLocked(c.primaryID())
		others = append(others, p)
	}
	for _, o := range c.settings.Secondaries {
		if o.ID != id {
			others = append(others, o)
		}
	}
	if s.Remote == "" && c.settings.PersonalFolder != "" && overlaps(to, c.settings.PersonalFolder) {
		return errors.New("it would be inside the playlists folder, or hold it")
	}
	for _, o := range others {
		if o.Remote == s.Remote && overlaps(to, o.Folder) {
			return fmt.Errorf("it would be inside another of the library's folders, or hold one (%s)", o.Folder)
		}
	}
	err = c.startJobLocked(func(ctx context.Context) error {
		f, err := c.libraryFs(ctx)
		if err != nil {
			return err
		}
		if err := c.checkPrimary(ctx, f); err != nil {
			return err
		}
		err = c.withLease(ctx, f, func(ctx context.Context) error { return c.moveHeld(ctx, f, id, to) })
		if busy := (*leaseBusyError)(nil); errors.As(err, &busy) {
			// Not left to wait like a sync, whose retry wouldn't move it.
			return fmt.Errorf("it wasn't moved: %s. Try again once that's done", strings.TrimSuffix(busy.Error(), "; this device will sync after it"))
		}
		return err
	})
	c.relocating = err == nil
	return err
}

// sourceLocked is the source id, and whether it is the primary. A local
// primary's Remote is "". The caller holds c.mu.
func (c *Core) sourceLocked(id string) (source, bool, bool) {
	if id == c.primaryID() {
		r := c.primaryRemote()
		if r == localPrimary {
			r = ""
		}
		return source{ID: id, Remote: r, Folder: c.settings.Folder}, true, true
	}
	for _, s := range c.settings.Secondaries {
		if s.ID == id {
			return s, false, true
		}
	}
	return source{}, false, false
}

// moveTimeout bounds one move on a provider's servers.
var moveTimeout = 2 * time.Minute

// moveFolder moves the folder from to to on s's account, on the
// provider's servers. The request isn't cut short by the job's end, as
// a move cut short could still happen on the server; when it fails, the
// folder is looked for at both places, and a folder found moved counts
// as moved.
func (c *Core) moveFolder(ctx context.Context, s source, from, to string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveTimeout)
	defer cancel()
	if s.Remote == "" {
		if _, err := os.Lstat(to); err == nil {
			return fmt.Errorf("%s already exists", to)
		}
		if err := os.Rename(from, to); err != nil {
			if errors.Is(err, syscall.EXDEV) {
				return errors.New("that folder is on another disk, and a move there would copy every file")
			}
			return err
		}
		return nil
	}
	root, err := c.openJobSource(ctx, source{Remote: s.Remote})
	if err != nil {
		return err
	}
	move := root.Features().DirMove
	if move == nil {
		return errors.New("this cloud can't move folders on its servers")
	}
	err = move(ctx, root, from, to)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrorDirExists):
		return fmt.Errorf("%s already exists", to)
	case errors.Is(err, fs.ErrorCantDirMove):
		return errors.New("this cloud can't move the folder there on its servers")
	}
	if f, ok := root.(fs.DirCacheFlusher); ok {
		f.DirCacheFlush()
	}
	// A fresh time limit: the move's may be what ran out.
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer ccancel()
	_, gone := root.List(cctx, from)
	_, there := root.List(cctx, to)
	if errors.Is(gone, fs.ErrorDirNotFound) && there == nil {
		fs.Logf(root, "the move of %s reported %v, but it happened", from, err)
		return nil
	}
	return err
}

// moveHeld is MoveSource's job, holding the primary's sync lease on f.
func (c *Core) moveHeld(ctx context.Context, f fs.Fs, id, to string) error {
	c.setJob(func(j *jobStatus) { j.Phase, j.Done, j.Total, j.Current = PhaseMoving, 0, 0, path.Base(to) })
	c.mu.Lock()
	s, primary, ok := c.sourceLocked(id)
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("no source %s", id)
	}
	if err := checkLease(ctx); err != nil {
		return err
	}
	from := s.Folder
	var oldConfig string
	if primary {
		oldConfig = fs.ConfigString(f)
	}
	mv := &folderMove{ID: id, From: from, To: to, OldConfig: oldConfig}
	// move moves the folder and records it. done reports a folder that
	// moved and stays moved. The move is kept in the settings while it
	// is done, so a quit at any point is finished at the next start
	// (finishFolderMove).
	move := func() (done bool, err error) {
		c.mu.Lock()
		c.settings.Moving = mv
		err = c.saveSettings()
		if err != nil {
			c.settings.Moving = nil
		}
		c.mu.Unlock()
		if err != nil {
			return false, fmt.Errorf("save the settings: %w", err)
		}
		defer func() {
			c.mu.Lock()
			c.settings.Moving = nil
			if err := c.saveSettings(); err != nil {
				fs.Errorf(nil, "settings: %v", err)
			}
			c.mu.Unlock()
		}()
		if err := c.moveFolder(ctx, s, from, to); err != nil {
			return false, err
		}
		if err := c.recordFolder(id, primary, to); err != nil {
			// Back where the settings say it is; if it can't go back,
			// this session at least goes on knowing where it is.
			if berr := c.moveFolder(ctx, s, to, from); berr != nil {
				fs.Errorf(nil, "move %s back to %s: %v", to, from, berr)
				return true, fmt.Errorf("the folder moved, but the settings couldn't be saved (%v); it stays at %s until MediaLayer quits", err, to)
			}
			_ = c.recordFolder(id, primary, from)
			return false, fmt.Errorf("save the settings: %w", err)
		}
		fs.Logf(nil, "moved %s to %s", from, to)
		c.logActivity(ActivityUser, fmt.Sprintf("You moved %s to %s", from, to))
		c.followFolder(s, primary, mv)
		return true, nil
	}
	var err error
	if primary {
		// The lease's claim moved with the folder: it is renewed and
		// released in its new place.
		err = leaseOf(ctx, f).follow(func() (fs.Fs, bool, error) {
			done, moveErr := move()
			if !done {
				return nil, false, moveErr
			}
			var nf fs.Fs
			var openErr error
			for try := range 3 {
				if try > 0 {
					time.Sleep(5 * time.Second)
				}
				c.mu.Lock()
				next := source{Remote: c.primaryRemote(), Folder: to}
				c.mu.Unlock()
				if nf, openErr = c.openJobSource(context.WithoutCancel(ctx), next); openErr == nil {
					break
				}
			}
			return nf, true, cmp.Or(moveErr, openErr)
		})
	} else {
		_, err = move()
	}
	c.stream.forgetAll()
	if err != nil {
		return err
	}
	// The sync names the new place in every member's repo.json
	// (updateMembers).
	return c.syncHeld(ctx)
}

// folderMove is a move of a source's folder, kept in the settings while
// it is done.
type folderMove struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
	// OldConfig is the primary's rclone config string before the move,
	// which its audio hashes are kept by; "" for a secondary.
	OldConfig string `json:"old_config,omitempty"`
}

// recordFolder records the source's new place in the settings.
func (c *Core) recordFolder(id string, primary bool, folder string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if primary {
		c.settings.Folder = folder
		c.fsys = nil
	} else {
		for i := range c.settings.Secondaries {
			if c.settings.Secondaries[i].ID == id {
				c.settings.Secondaries[i].Folder = folder
			}
		}
	}
	return c.saveSettings()
}

// followFolder keeps what this device keeps by folder for the folder's
// new place, so nothing is read again: the facts read of its files and
// the primary's audio hashes. s is the source as it was.
func (c *Core) followFolder(s source, primary bool, mv *folderMove) {
	moved := s
	moved.Folder = mv.To
	if err := rekeyFacts(c.dataDir, fsKey(s), fsKey(moved)); err != nil {
		fs.Errorf(nil, "%s: %v", factsFile, err)
	}
	if !primary {
		return
	}
	if newConfig, ok := strings.CutSuffix(mv.OldConfig, mv.From); ok && mv.OldConfig != "" {
		c.rekeyAudioHashes(mv.OldConfig, newConfig+mv.To)
	} else {
		fs.Logf(nil, "%s: %q doesn't end in %q; its audio hashes are made again", audioHashFile, mv.OldConfig, mv.From)
	}
	c.mu.Lock()
	c.healPrimary = true // repo.json names the new place at the next write
	c.mu.Unlock()
}

// finishFolderMove finishes a move of a source's folder that a quit cut
// short: where the folder moved, the settings follow it; where it
// didn't, nothing changes. Either way the move is no longer kept. While
// it can't be told (the source is offline, or the folder is at both
// places or neither), the move stays kept and the sync goes on.
func (c *Core) finishFolderMove(ctx context.Context) error {
	c.mu.Lock()
	mv := c.settings.Moving
	var s source
	var primary, ok bool
	if mv != nil {
		s, primary, ok = c.sourceLocked(mv.ID)
	}
	c.mu.Unlock()
	if mv == nil {
		return nil
	}
	done := func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.settings.Moving = nil
		return c.saveSettings()
	}
	if !ok {
		return done() // the source was removed since
	}
	if s.Folder == mv.To {
		// The settings followed; what is kept by folder may not have.
		was := s
		was.Folder = mv.From
		c.followFolder(was, primary, mv)
		return done()
	}
	if s.Folder != mv.From {
		return done() // picked again since
	}
	fromThere, err := c.folderThere(ctx, s, mv.From)
	if err != nil {
		fs.Errorf(nil, "a move of %s to %s was cut short; it can't be told now where the folder is: %v", mv.From, mv.To, err)
		return nil
	}
	toThere, err := c.folderThere(ctx, s, mv.To)
	if err != nil {
		fs.Errorf(nil, "a move of %s to %s was cut short; it can't be told now where the folder is: %v", mv.From, mv.To, err)
		return nil
	}
	switch {
	case toThere && !fromThere:
		if err := c.recordFolder(mv.ID, primary, mv.To); err != nil {
			return err
		}
		fs.Logf(nil, "moved %s to %s, as a move cut short by a quit had done", mv.From, mv.To)
		c.logActivity(ActivityRecover, fmt.Sprintf("Finished moving %s to %s, which MediaLayer quitting had cut short", mv.From, mv.To))
		c.followFolder(s, primary, mv)
	case fromThere && !toThere:
		// It never moved.
	default:
		fs.Logf(nil, "a move of %s to %s was cut short, and the folder is at both places or neither; looking again at the next sync", mv.From, mv.To)
		return nil
	}
	return done()
}

// folderThere reports whether the folder p is on s's account.
func (c *Core) folderThere(ctx context.Context, s source, p string) (bool, error) {
	if s.Remote == "" {
		_, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	root, err := c.openJobSource(ctx, source{Remote: s.Remote})
	if err != nil {
		return false, err
	}
	_, err = root.List(ctx, p)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return false, nil
	}
	return err == nil, err
}

// rekeyFacts keeps the facts read of a folder's files for its new place.
func rekeyFacts(dataDir, from, to string) error {
	st := openFacts(filepath.Join(dataDir, factsFile))
	prefix := from + "\x00"
	for k, e := range st.m {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			st.m[to+"\x00"+rest] = e
			delete(st.m, k)
			st.dirty = true
		}
	}
	return st.save(false)
}

// rekeyAudioHashes keeps the audio hashes kept by path (audioKey) for
// the primary's new place, whose rclone config string is to.
func (c *Core) rekeyAudioHashes(from, to string) {
	if from == to {
		return
	}
	c.mu.Lock()
	c.loadAudioHashes()
	for k, v := range c.audioHashes {
		i := strings.Index(k, ":at:")
		if i < 0 {
			continue
		}
		if rest, ok := strings.CutPrefix(k[i+4:], from+"\x00"); ok {
			c.audioHashes[k[:i+4]+to+"\x00"+rest] = v
			delete(c.audioHashes, k)
			c.audioHashesDirty = true
		}
	}
	c.mu.Unlock()
	if err := c.saveAudioHashes(nil); err != nil {
		fs.Errorf(nil, "%s: %v", audioHashFile, err)
	}
}
