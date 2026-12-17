package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
)

// HoldDir is where the executor parks a file between the two moves of a
// swap, or of a rename that only changes case: a Library file that is
// at neither its old path nor its new one for a moment. Unlike tmpDir,
// what is in it is never removed: the next Sync puts it back.
const HoldDir = ".medialayer/hold"

// holdJournalExt ends the name of a group's journal in HoldDir.
const holdJournalExt = ".json"

// HeldMove is one move through the hold folder: the file at From goes
// to Hold, then to To.
type HeldMove struct {
	Hold string `json:"hold"`
	From string `json:"from"`
	To   string `json:"to"`
}

// holdJournal lists a group's moves through the hold folder. It is
// written before the first of them.
type holdJournal struct {
	Moves []HeldMove `json:"moves"`
}

// Held reports a path in the hold folder.
func Held(p string) bool { return strings.HasPrefix(p, HoldDir+"/") }

// RecoverHeld puts back what a group of moves cut short left in the
// hold folder of f (held, its paths as listed): each held file goes to
// where it was going, or back where it was if something is there now,
// or else to the Trash under its old path. Nothing held is removed. A
// held file that no journal names stays where it is. The caller holds
// the sync lock.
func RecoverHeld(ctx context.Context, f fs.Fs, held []string, now time.Time) (moved int, err error) {
	files := map[string]bool{}
	var journals []string
	for _, p := range held {
		if strings.HasSuffix(p, holdJournalExt) {
			journals = append(journals, p)
		} else {
			files[p] = true
		}
	}
	for _, jp := range journals {
		o, err := f.NewObject(ctx, jp)
		if err != nil {
			return moved, err
		}
		rc, err := o.Open(ctx)
		if err != nil {
			return moved, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, 64<<20))
		_ = rc.Close()
		if err != nil {
			return moved, err
		}
		var j holdJournal
		if err := json.Unmarshal(b, &j); err != nil {
			// Cut short as it was written: no file was held yet.
			fs.Errorf(f, "%s can't be read (%v); removing it", jp, err)
			if err := o.Remove(ctx); err != nil {
				return moved, err
			}
			continue
		}
		for _, m := range j.Moves {
			if !files[m.Hold] {
				continue // never held, or put in place
			}
			if err := putBack(ctx, f, m, now); err != nil {
				return moved, err
			}
			delete(files, m.Hold)
			moved++
		}
		if err := o.Remove(ctx); err != nil {
			return moved, err
		}
	}
	for p := range files {
		fs.Errorf(f, "%s is in the hold folder, but no journal says where it goes; it stays there", p)
	}
	return moved, nil
}

// putBack moves a held file to m.To, or else m.From, or else the Trash.
func putBack(ctx context.Context, f fs.Fs, m HeldMove, now time.Time) error {
	o, err := f.NewObject(ctx, m.Hold)
	if err != nil {
		return err
	}
	for _, dst := range []string{m.To, m.From} {
		if _, err := f.NewObject(ctx, dst); errors.Is(err, fs.ErrorObjectNotFound) {
			_, err := operations.Move(ctx, f, nil, dst, o)
			if err == nil {
				fs.Logf(f, "put %s back at %s, where a move cut short left it", path.Base(m.Hold), dst)
			}
			return err
		} else if err != nil {
			return err
		}
	}
	// Both are taken: the Trash keeps it, under its old path.
	dst := TrashPath(now, strings.ToLower(NewID()[16:]), m.From)
	if _, err := operations.Move(ctx, f, nil, dst, o); err != nil {
		return fmt.Errorf("move %s to the Trash: %w", m.Hold, err)
	}
	fs.Logf(f, "moved %s, which a move cut short left, to the Trash as %s", path.Base(m.Hold), m.From)
	return nil
}
