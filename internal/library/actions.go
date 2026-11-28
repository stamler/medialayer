package library

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// The actions of a Writer that change the Library outside a Sync: Delete,
// Restore from Trash, Empty Trash, Pick a keeper, and Relink or Delete a
// Missing Track (Part 3). Each changes the Catalog it is given, and
// returns the steps for the executor; a Writer holds the sync lock
// while it does them (rule 5).

// ErrReader: only a Writer changes the Library (R7).
var ErrReader = errors.New("only a Writer can change the Library")

// Delete deletes tracks in MediaLayer (Part 3, "Delete"): the file on
// the Primary goes to the Trash of the Primary, an entry goes into the
// Deletions Log, and the track leaves the Catalog. There is no
// confirmation: "Restore from Trash" undoes it.
func Delete(c *Catalog, primary string, ids []string, now time.Time, device string) ([]Action, error) {
	var acts []Action
	for _, id := range ids {
		t := c.Tracks[id]
		if t == nil {
			return nil, fmt.Errorf("no track %s", id)
		}
		d := &Deletion{FileID: t.FileID, Path: t.Path, AudioHash: t.AudioHash, Format: t.Format,
			Tags: cloneMap(t.Tags), Art: append([]string(nil), t.Art...), DeletedAt: now.UTC(), Device: device}
		d.History = append(d.History, t.History...)
		cur := t.Hashes
		if cur.Audio == "" {
			cur.Audio = t.AudioHash
		}
		d.History = append(d.History, cur)
		c.addDeletion(d)
		delete(c.Tracks, id)
		if t.State == Missing {
			continue // no file to move
		}
		acts = append(acts, Action{Rule: 6, Op: OpTrash, Source: primary, Path: t.Path, FileID: id,
			Reason: "deleted in MediaLayer"})
	}
	return acts, nil
}

// PickKeeper keeps one of a group of Duplicates and deletes the others,
// as Delete does (R14).
func PickKeeper(c *Catalog, primary, keeper string, group []string, now time.Time, device string) ([]Action, error) {
	var others []string
	for _, id := range group {
		if id != keeper {
			others = append(others, id)
		}
	}
	return Delete(c, primary, others, now, device)
}

// Relink makes the file id of a Missing Track name another Library file
// (Part 3, "Missing Tracks"). MediaLayer asks the user first.
func Relink(c *Catalog, missing, target string) error {
	m, t := c.Tracks[missing], c.Tracks[target]
	if m == nil || t == nil {
		return errors.New("no such track")
	}
	if m.State != Missing {
		return errors.New("only a Missing Track can be relinked")
	}
	if c.Resolve(target) == missing {
		return errors.New("that relink would make a loop")
	}
	c.Relinks[missing] = target
	delete(c.Tracks, missing)
	return nil
}

// TrashCopy is one copy of a deleted track in a Trash.
type TrashCopy struct {
	Loc
	TrashedAt time.Time
	Hashes    Hashes
	Online    bool
}

// TrashItem is one deleted track in the Trash view.
type TrashItem struct {
	Entry    *Deletion
	Copies   []TrashCopy
	DaysLeft int
	// Offline: each Source with a copy is offline; Restore is not
	// available.
	Offline bool
}

// Genre, Artist, Composer and Album are the tags the Trash view browses
// by, as in the Library views.
func (i TrashItem) Genre() string    { return i.Entry.Tags["genre"] }
func (i TrashItem) Artist() string   { return i.Entry.Tags["artist"] }
func (i TrashItem) Composer() string { return i.Entry.Tags["composer"] }
func (i TrashItem) Album() string    { return i.Entry.Tags["album"] }

// copiesOf are the copies of the entry in the Trashes of the Sources, as
// their last listings show them. A copy belongs to an entry by its File
// Hash (a deviation from Part 3, which also asks for its Relative Path:
// rule 16 trashes copies from any path). After "Empty Trash", only
// copies moved to a Trash later count.
func copiesOf(d *Deletion, sources []*Source, libraryID string) []TrashCopy {
	var out []TrashCopy
	for _, s := range sources {
		if s == nil || !s.HasRepo || s.LibraryID != libraryID {
			continue // not this Library's folder (rule 2)
		}
		for _, tf := range s.Trash {
			if !d.Has(tf.Hashes) {
				continue
			}
			if !d.EmptiedAt.IsZero() && tf.TrashedAt.Before(d.EmptiedAt) {
				continue
			}
			out = append(out, TrashCopy{Loc{s.ID, tf.Path}, tf.TrashedAt, tf.Hashes, s.Online})
		}
	}
	return out
}

// TrashView is the Trash view of a Writer (R24): each deleted track that
// a Trash still holds. A Reader has no Trash view.
func TrashView(writer bool, c *Catalog, sources []*Source, now time.Time) []TrashItem {
	if !writer {
		return nil
	}
	var out []TrashItem
	for _, d := range c.Deletions {
		cs := copiesOf(d, sources, c.LibraryID)
		if len(cs) == 0 {
			continue
		}
		item := TrashItem{Entry: d, Copies: cs, Offline: true}
		var newest time.Time
		for _, cp := range cs {
			if cp.TrashedAt.After(newest) {
				newest = cp.TrashedAt
			}
			if cp.Online {
				item.Offline = false
			}
		}
		left := TrashDays - int(now.Sub(newest).Hours()/24)
		item.DaysLeft = max(0, left)
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry.Path < out[j].Entry.Path })
	return out
}

// RestoreFromTrash puts deleted tracks back (Part 3, "Restore from
// Trash"). primary is the Primary with its listing and Trash; others are
// the other Sources. The copy is the newest version found: from the
// Trash of the Primary (moved back), else the fastest other Trash
// (copied). A path that is taken now gets a suffix.
//
// The Catalog changes only when each entry can be restored. Two entries
// with one Trash copy (the same file deleted twice): the first moves it,
// the second copies it from where the first put it.
func RestoreFromTrash(c *Catalog, primary *Source, others []*Source, ids []int64, now time.Time) ([]Action, error) {
	orig := c
	c = c.Clone()
	moved := map[Loc]string{} // a Trash copy -> the path on the Primary a restore put it at
	taken := map[string]bool{}
	for i := range primary.Files {
		taken[primary.Rules.Key(primary.Files[i].Path)] = true
	}
	for _, t := range c.Tracks {
		if t.State != Missing {
			taken[primary.Rules.Key(t.Path)] = true
		}
	}
	var acts []Action
	for _, id := range ids {
		var d *Deletion
		for _, e := range c.Deletions {
			if e.ID == id {
				d = e
			}
		}
		if d == nil {
			return nil, fmt.Errorf("no entry %d in the Deletions Log", id)
		}
		all := append([]*Source{primary}, others...)
		cs := copiesOf(d, all, c.LibraryID)
		best, bestAge, bestRank := -1, 0, 0
		for i, cp := range cs {
			if !cp.Online {
				continue
			}
			age := len(d.History) // older versions have larger ages
			for j := len(d.History) - 1; j >= 0; j-- {
				if d.History[j].Same(cp.Hashes) {
					age = len(d.History) - 1 - j
					break
				}
			}
			rank := 1 << 30
			for k, s := range all {
				if s.ID == cp.Source {
					rank = s.Rank
					if k == 0 {
						rank = -1 // the Primary's own Trash: a move
					}
				}
			}
			if best < 0 || age < bestAge || (age == bestAge && rank < bestRank) {
				best, bestAge, bestRank = i, age, rank
			}
		}
		if best < 0 {
			return nil, fmt.Errorf("%s: no Trash that MediaLayer can reach has a copy", d.Path)
		}
		cp := cs[best]
		to := FreePath(d.Path, func(k string) bool { return taken[k] }, primary.Rules.Key)
		taken[primary.Rules.Key(to)] = true
		t := &Track{FileID: d.FileID, Path: to, Format: d.Format, AudioHash: d.AudioHash, Tags: cloneMap(d.Tags),
			Art: append([]string(nil), d.Art...), FromTrash: true, AddedAt: now}
		var ver Hashes
		for _, h := range d.History {
			if h.Same(cp.Hashes) {
				ver = h.Merge(cp.Hashes)
			}
		}
		for _, h := range d.History {
			if !h.Same(ver) {
				t.History = append(t.History, h)
			}
		}
		t.Hashes = ver
		reason := "Restore from Trash"
		if to != d.Path {
			reason += fmt.Sprintf("; %s is taken, so the file is at %s", d.Path, to)
		}
		if bestAge > 0 {
			reason += "; the copy is an older version"
		}
		if at, ok := moved[cp.Loc]; ok {
			// Moved out of the Trash by an earlier entry: a copy of that file.
			acts = append(acts, Action{Rule: 0, Op: OpRestore, Source: primary.ID, Path: to, To: to,
				From: Loc{primary.ID, at}, FileID: t.FileID, Hashes: ver, Reason: reason},
				Action{Rule: 0, Op: OpCheck, Source: primary.ID, Path: to, FileID: t.FileID, Hashes: ver})
		} else if cp.Source == primary.ID {
			t.Verified = true // the same bytes, moved on the Primary
			moved[cp.Loc] = to
			acts = append(acts, Action{Rule: 0, Op: OpMove, Source: primary.ID, Path: cp.Path, To: to, FileID: t.FileID,
				Reason: reason})
		} else {
			moved[cp.Loc] = to
			acts = append(acts, Action{Rule: 0, Op: OpRestore, Source: primary.ID, Path: to, To: to, From: cp.Loc,
				FileID: t.FileID, Hashes: ver, Reason: reason},
				Action{Rule: 0, Op: OpCheck, Source: primary.ID, Path: to, FileID: t.FileID, Hashes: ver})
		}
		c.Tracks[t.FileID] = t
		c.removeDeletion(d.ID)
	}
	*orig = *c
	return acts, nil
}

// ErrNeedsConfirm: "Empty Trash" asks first.
var ErrNeedsConfirm = errors.New("confirm")

// EmptyTrash is "Empty Trash" for entries of the Deletions Log (Part 3).
// It plans a Sync first and refuses when rule 1 stops it, or when rules
// 9 or 10 must still restore a file from a Trash or Secondary: so it
// never deletes the only copy of a file that is gone from or damaged on
// the Primary. Without confirmed, it returns the question and
// ErrNeedsConfirm. Then it records the time in each entry, and returns
// the permanent deletes for the Trashes it can reach; a Sync of each
// other Source deletes the rest.
func EmptyTrash(in Input, ids []int64, confirmed bool) (question string, acts []Action, err error) {
	if !in.Writer {
		return "", nil, ErrReader
	}
	pl := MakePlan(in)
	if pl.Stopped {
		return "", nil, fmt.Errorf("the Sync stops (%s): MediaLayer does not empty the Trash", pl.Reason)
	}
	for _, a := range pl.Actions {
		restore := a.Op == OpRestore && (a.Rule == 9 || a.Rule == 10 || a.Rule == 14) && a.Source == in.Primary.ID
		if restore {
			return "", nil, fmt.Errorf("%s must be restored to the Primary first: run a Sync, then Empty Trash", a.Path)
		}
		if undecidedAct(a, in.Primary.ID) {
			return "", nil, fmt.Errorf("%s waits (%s): MediaLayer empties the Trash once the Sync can decide it", a.Path, a.Reason)
		}
	}
	want := map[int64]bool{}
	for _, id := range ids {
		want[id] = true
	}
	n := 0
	for _, d := range in.Catalog.Deletions {
		if want[d.ID] {
			n++
		}
	}
	if !confirmed {
		return fmt.Sprintf("Delete %d tracks permanently from each Source? You cannot undo this.", n), nil, ErrNeedsConfirm
	}
	now := in.Now
	for _, d := range in.Catalog.Deletions {
		if want[d.ID] {
			d.EmptiedAt = now.UTC()
		}
	}
	p := &planner{in: in, cat: in.Catalog, used: map[Loc]bool{}, paused: map[string]bool{}}
	for _, a := range pl.Actions {
		if a.Op == OpPause && a.FileID != "" {
			p.paused[a.FileID] = true
		}
	}
	for _, s := range append([]*Source{in.Primary}, thisLibrary(in.Secondaries, in.Catalog.LibraryID)...) {
		if s == nil || !s.Online || !s.Writable || s.notThis != "" {
			continue
		}
		for i := range s.Trash {
			tf := &s.Trash[i]
			if emptiedBefore(in.Catalog, tf) && !p.protected(s, tf) {
				acts = append(acts, Action{Rule: 4, Op: OpPurge, Source: s.ID, Path: tf.Path, Reason: "Empty Trash"})
			}
		}
	}
	return "", acts, nil
}
