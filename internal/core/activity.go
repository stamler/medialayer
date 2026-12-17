package core

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/library"
)

// The activity log keeps what MediaLayer did and when, for the app's
// Activity window: each sync's changes (one entry, with each file as a
// detail), indexing and saving the library, problems, and what the user
// asked for. Progress counts are not kept. It is activity.jsonl in the
// data folder, one JSON entry a line, appended to; when it grows past
// activityMax it starts again, keeping the last as activity.jsonl.1.

const (
	activityFile = "activity.jsonl"
	activityMax  = 2 << 20
	// activityDetails bounds the details kept in one entry: a first
	// sync of thousands of files keeps the first ones and a count.
	activityDetails = 2000
)

// Kinds of activity entry.
const (
	ActivitySync    = "sync"    // a sync's changes to files
	ActivityIndex   = "index"   // files read into the library's index
	ActivitySave    = "save"    // the library saved to the primary
	ActivityError   = "error"   // something failed
	ActivityNotice  = "notice"  // something the user should know
	ActivityUser    = "user"    // something the user asked for
	ActivityRecover = "recover" // work a quit cut short, finished
	ActivityLock    = "lock"    // another device's sync lock
)

// ActivityEntry is one entry of the activity log.
type ActivityEntry struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Text    string    `json:"text"`
	Details []string  `json:"details,omitempty"`
}

var activityMu sync.Mutex // the file: appends and rotation

// logActivity appends an entry. It takes no lock of c's, so it may be
// called with c.mu held.
func (c *Core) logActivity(kind, text string, details ...string) {
	if c.dataDir == "" || text == "" {
		return
	}
	if len(details) > activityDetails {
		more := len(details) - activityDetails
		details = append(details[:activityDetails:activityDetails], fmt.Sprintf("…and %d more", more))
	}
	b, err := json.Marshal(ActivityEntry{At: time.Now().UTC().Truncate(time.Millisecond), Kind: kind, Text: text, Details: details})
	if err != nil {
		return
	}
	activityMu.Lock()
	defer activityMu.Unlock()
	p := filepath.Join(c.dataDir, activityFile)
	if st, err := os.Stat(p); err == nil && st.Size() > activityMax {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fs.Errorf(nil, "%s: %v", activityFile, err)
		return
	}
	defer func() { _ = f.Close() }()
	line := append(b, '\n')
	// A line a quit cut short ends here, not with this entry on it.
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if r, err := os.Open(p); err == nil {
			if _, err := r.ReadAt(last, st.Size()-1); err == nil && last[0] != '\n' {
				line = append([]byte{'\n'}, line...)
			}
			_ = r.Close()
		}
	}
	if _, err := f.Write(line); err != nil {
		fs.Errorf(nil, "%s: %v", activityFile, err)
	}
}

// Activity returns up to limit entries of the activity log, newest
// first. A line cut short by a quit is skipped.
func (c *Core) Activity(limit int) []ActivityEntry {
	if limit <= 0 {
		limit = 500
	}
	activityMu.Lock()
	defer activityMu.Unlock()
	p := filepath.Join(c.dataDir, activityFile)
	var out []ActivityEntry
	for _, name := range []string{p, p + ".1"} {
		b, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		var got []ActivityEntry
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var e ActivityEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil && !e.At.IsZero() {
				got = append(got, e)
			}
		}
		slices.Reverse(got)
		out = append(out, got...)
		if len(out) >= limit {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []ActivityEntry{}
	}
	return out
}

// sourceLabelLocked names a source for the log: its cloud and folder.
// The caller holds c.mu.
func (c *Core) sourceLabelLocked(id string) string {
	s, _, ok := c.sourceLocked(id)
	if !ok {
		return id
	}
	var cloud string
	switch s.sourceType() {
	case "drive":
		cloud = "Google Drive"
	case protonType:
		cloud = "Proton Drive"
	case smbType:
		cloud = "a server"
	case "local":
		cloud = "this Mac"
	default:
		cloud = s.sourceType()
	}
	name := path.Base(filepath.ToSlash(s.Folder))
	if name == "" || name == "." || name == "/" {
		return cloud
	}
	return fmt.Sprintf("“%s” on %s", name, cloud)
}

// logApplied logs what a sync did to files, as one entry: counts in its
// text, each file in its details.
func (c *Core) logApplied(done []library.Action) {
	type key struct {
		src string
		op  library.Op
	}
	counts := map[key]int{}
	var details []string
	c.mu.Lock()
	label := func(id string) string { return c.sourceLabelLocked(id) }
	for _, a := range done {
		var d string
		switch a.Op {
		case library.OpCopy:
			d = fmt.Sprintf("Copied %s to %s", a.To, label(a.Source))
		case library.OpImport:
			d = fmt.Sprintf("Added %s to the library, from %s", a.To, label(a.From.Source))
		case library.OpRestore:
			d = fmt.Sprintf("Restored %s", a.To)
		case library.OpMove:
			d = fmt.Sprintf("Renamed %s to %s on %s", a.Path, a.To, label(a.Source))
		case library.OpTrash:
			d = fmt.Sprintf("Moved %s to the Trash on %s", a.Path, label(a.Source))
		case library.OpPurge:
			d = fmt.Sprintf("Deleted %s from the Trash on %s for good", trashRel(a.Path), label(a.Source))
		default:
			continue
		}
		counts[key{a.Source, a.Op}]++
		details = append(details, d)
	}
	var parts []string
	for _, k := range []struct {
		op         library.Op
		one, other string
	}{
		{library.OpImport, "file added to the library", "files added to the library"},
		{library.OpCopy, "copy made", "copies made"},
		{library.OpMove, "renamed", "renamed"},
		{library.OpRestore, "restored", "restored"},
		{library.OpTrash, "moved to the Trash", "moved to the Trash"},
		{library.OpPurge, "deleted from the Trash", "deleted from the Trash"},
	} {
		n := 0
		for kk, v := range counts {
			if kk.op == k.op {
				n += v
			}
		}
		if n > 0 {
			word := k.other
			if n == 1 {
				word = k.one
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, word))
		}
	}
	c.mu.Unlock()
	if len(parts) == 0 {
		return
	}
	c.logActivity(ActivitySync, "Synced: "+strings.Join(parts, ", "), details...)
}

// logJobEndLocked logs what a job's end has to say: why it failed, who
// it waits for, or a notice. The same thing twice in a row (a retry) is
// logged once. The caller holds c.mu.
func (c *Core) logJobEndLocked(err error) {
	var busy *leaseBusyError
	kind, text := "", ""
	switch {
	case c.closed && err != nil:
		return // MediaLayer quit: nothing failed
	case errors.Is(err, errSwitchFinished):
		kind, text = ActivityRecover, "Finished a switch of the primary that MediaLayer quitting had cut short"
	case errors.As(err, &busy):
		kind, text = ActivityLock, fmt.Sprintf("Waited: %s was syncing, so this Mac syncs after it", busy.name)
	case err != nil:
		kind, text = ActivityError, "Sync failed: "+err.Error()
	case c.notice != "":
		kind, text = ActivityNotice, c.notice
	}
	if text == "" {
		c.activityLast = ""
		return
	}
	if kind+text == c.activityLast {
		return
	}
	c.activityLast = kind + text
	c.logActivity(kind, text)
}

// plural is one or other, by n.
func plural(n int, one, other string) string {
	if n == 1 {
		return one
	}
	return other
}

// trashRel is a Trash path's Relative Path, or the path.
func trashRel(p string) string {
	if _, rel, ok := library.ParseTrashPath(p); ok {
		return rel
	}
	return p
}
