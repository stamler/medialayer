package core

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/stamler/medialayer/internal/library"
)

// Files moved on the Primary outside MediaLayer.
//
// A file at a new path has no facts, so a Sync reads it (on a cloud, a
// whole download) to learn its hash, and only then sees it is a Library
// file moved. When a new file has the same name, size and modification
// time as exactly one Library file gone from its path, and that file
// has no other such match, it is most likely that file moved. A Sync
// that finds such pairs leaves those files unread, does everything else,
// and asks the user once: "Did you move N files?" (the gone tracks wait
// meanwhile, as they wait on any unread file that may be them). Yes
// keeps what was read at each old path for the new one, so the move is
// found without reading; No reads them. Pairs that aren't one to one are
// read as before.

// movePair is a new file on the Primary and the Library file it may be.
type movePair struct {
	newKey, oldKey string // factKeys
	file           library.File
}

func (p movePair) id() string { return p.newKey + "\x01" + p.oldKey }

// MovesQuestion asks whether the user moved Count files on the Primary.
type MovesQuestion struct {
	Count int `json:"count"`
}

// matchKey is what a moved file keeps: its name, size and time (in the
// caller's unit).
func matchKey(p string, size int64, mtime int64) string {
	return path.Base(library.PrimaryKey(p)) + "\x00" + strconv.FormatInt(size, 10) + "\x00" + strconv.FormatInt(mtime, 10)
}

// movePairs finds the new files on the Primary that need facts and are
// most likely a gone Library file, moved.
func movePairs(facts *factStore, folder string, in *library.Input, need []library.Action) []movePair {
	pr, cat := in.Primary, in.Catalog
	primaryNeed := false
	for _, a := range need {
		if a.Source == pr.ID {
			primaryNeed = true
			break
		}
	}
	if !primaryNeed || cat == nil {
		return nil
	}
	listed := map[string]bool{}
	byPath := map[string]*library.File{}
	for i := range pr.Files {
		listed[library.PrimaryKey(pr.Files[i].Path)] = true
		byPath[pr.Files[i].Path] = &pr.Files[i]
	}
	gone := map[string]*library.Track{} // by PrimaryKey
	for _, t := range cat.Tracks {
		if k := library.PrimaryKey(t.Path); !listed[k] {
			gone[k] = t
		}
	}
	if len(gone) == 0 {
		return nil
	}
	// What was read at the gone paths, by name, size and time.
	type old struct {
		key string
		e   factEntry
	}
	olds := map[string][]old{}
	facts.mu.Lock()
	for k, e := range facts.m {
		// folder (itself remote and folder), path, size, time
		parts := strings.Split(k, "\x00")
		n := len(parts)
		if n < 4 || strings.Join(parts[:n-3], "\x00") != folder {
			continue
		}
		p := parts[n-3]
		t := gone[library.PrimaryKey(p)]
		size, err1 := strconv.ParseInt(parts[n-2], 10, 64)
		mt, err2 := strconv.ParseInt(parts[n-1], 10, 64)
		if t == nil || err1 != nil || err2 != nil || size != t.Size {
			continue
		}
		if t.Hashes.SHA256 != "" && e.SHA256 != t.Hashes.SHA256 {
			continue // an older version of the file
		}
		m := matchKey(p, size, mt)
		olds[m] = append(olds[m], old{k, e})
	}
	facts.mu.Unlock()
	if len(olds) == 0 {
		return nil
	}
	news := map[string][]*library.File{}
	seen := map[string]bool{}
	for _, a := range need {
		f := byPath[a.Path]
		if a.Source != pr.ID || f == nil || seen[f.Path] || f.Hashes.Known() {
			continue
		}
		seen[f.Path] = true
		m := matchKey(f.Path, f.Size, f.ModTime.UnixNano())
		news[m] = append(news[m], f)
	}
	var pairs []movePair
	for m, fs := range news {
		ol := olds[m]
		if len(fs) != 1 || len(ol) != 1 {
			continue // none, or not one to one: read
		}
		f, o := fs[0], ol[0]
		pairs = append(pairs, movePair{
			newKey: factKey(folder, f.Path, f.Size, f.ModTime),
			oldKey: o.key,
			file: library.File{Path: f.Path, Size: f.Size, ModTime: f.ModTime,
				Hashes:    library.Hashes{SHA256: o.e.SHA256, SHA1: o.e.SHA1, MD5: o.e.MD5},
				AudioHash: o.e.Audio, Decodes: o.e.Decodes, Format: o.e.Format, Tags: o.e.Tags},
		})
	}
	return pairs
}

// beforeReads is a Sync's library.Syncer.BeforeReads: pairs the user
// said yes to are filled in, ones they said no to are read, and the
// others are left unread while the Status asks about them; the rest of
// the Sync goes on. ran is set when it was asked.
func (c *Core) beforeReads(facts *factStore, folder string, ran *bool) func(*library.Input, []library.Action) ([]library.Known, []library.Loc) {
	return func(in *library.Input, need []library.Action) ([]library.Known, []library.Loc) {
		*ran = true
		pairs := movePairs(facts, folder, in, need)
		known, hold := c.sortPairs(in.Primary.ID, pairs)
		for _, k := range known {
			facts.record(folder, k.File) // kept for the new path, at once
		}
		if len(known) > 0 {
			c.factsPendingSet()
		}
		return known, hold
	}
}

// sortPairs gives the facts of the pairs the user said yes to, and the
// new files of the ones they haven't answered, which it asks about.
func (c *Core) sortPairs(primary string, pairs []movePair) ([]library.Known, []library.Loc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var known []library.Known
	var hold []library.Loc
	var open []movePair
	for _, p := range pairs {
		switch {
		case c.movesYes[p.id()]:
			known = append(known, library.Known{Source: primary, File: p.file})
		case c.movesNo[p.id()]:
		default:
			open = append(open, p)
			hold = append(hold, library.Loc{Source: primary, Path: p.file.Path})
		}
	}
	c.movesAsked = open
	return known, hold
}

// clearMovesQuestion drops the question when a Sync had nothing to read,
// so nothing to ask about.
func (c *Core) clearMovesQuestion() {
	c.mu.Lock()
	c.movesAsked = nil
	c.mu.Unlock()
}

// movesQuestionLocked is the question for Status, or nil. The caller holds c.mu.
func (c *Core) movesQuestionLocked() *MovesQuestion {
	if len(c.movesAsked) == 0 {
		return nil
	}
	return &MovesQuestion{Count: len(c.movesAsked)}
}

// AnswerMoves answers the MovesQuestion: yes, the user moved those
// files, so they aren't read again; no, they are read. A sync starts.
func (c *Core) AnswerMoves(yes bool) error {
	c.mu.Lock()
	if len(c.movesAsked) == 0 {
		c.mu.Unlock()
		return errors.New("there's no question about moved files")
	}
	if c.movesYes == nil {
		c.movesYes, c.movesNo = map[string]bool{}, map[string]bool{}
	}
	for _, p := range c.movesAsked {
		if yes {
			c.movesYes[p.id()] = true
		} else {
			c.movesNo[p.id()] = true
		}
	}
	n := len(c.movesAsked)
	c.movesAsked = nil
	c.keepRequestsLocked()
	if yes {
		c.logActivity(ActivityUser, fmt.Sprintf("You said you moved %d %s on the library folder", n, plural(n, "file", "files")))
	} else {
		c.logActivity(ActivityUser, fmt.Sprintf("You said %d %s weren't moved, so they are read again", n, plural(n, "file", "files")))
	}
	if c.jobDone != nil {
		c.movesAnswered = true // the running job starts one when it ends
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	return c.StartSync()
}
