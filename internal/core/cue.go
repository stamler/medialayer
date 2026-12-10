package core

import (
	"context"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// cueWorkers is how many cue sheets are read at once.
const cueWorkers = 4

// maxCueRead bounds a cue sheet read; media.ParseCue refuses more.
const maxCueRead = 1 << 20

func isCue(p string) bool { return strings.EqualFold(path.Ext(p), ".cue") }

// indexCues reads the cue sheets of the music folder that are new or
// changed since the last sync, then gives each FLAC file that a sheet
// describes the tracks the sheet lists (index.SetParts). A sheet
// describes the file in its folder whose name, without extension, is the
// name its one FILE line gives: rippers often name the image "CD.wav" in
// the sheet and encode it to "CD.flac" afterwards; failing that (EAC's
// "Range.wav"), the file named as the sheet is. Sheets for several files,
// sheets that describe no file in the folder, and sheets with one track
// change nothing.
func (c *Core) indexCues(ctx context.Context, f fs.Fs, db *index.DB, listed map[string]fs.Object) error {
	stored, err := db.Cues()
	if err != nil {
		return err
	}
	changed := false
	mark := func() error {
		if changed {
			return nil
		}
		changed = true
		return db.MarkFilesChanged()
	}
	for p := range stored {
		if listed[p] == nil {
			if err := mark(); err != nil {
				return err
			}
			if err := db.DeleteCue(p); err != nil {
				return err
			}
		}
	}
	var todo []fs.Object
	for p, o := range listed {
		if s, ok := stored[p]; ok && s.Size == o.Size() && sameTime(f, s.MTime, o.ModTime(ctx).UnixMilli()) {
			continue
		}
		todo = append(todo, o)
	}
	sort.Slice(todo, func(i, j int) bool { return todo[i].Remote() < todo[j].Remote() })
	if len(todo) > 0 {
		if err := mark(); err != nil {
			return err
		}
		c.setJob(func(j *jobStatus) { j.Phase, j.Done, j.Total, j.Current = PhaseIndexing, 0, int64(len(todo)), "" })
		if err := c.readCues(ctx, db, todo); err != nil {
			return err
		}
	}
	placed, err := placeParts(db, mark)
	if err != nil {
		return err
	}
	if placed {
		c.countTracks(db)
	}
	return ctx.Err()
}

// readCues reads and records the given cue sheets, several at a time. A
// sheet that can't be read is left for the next sync; one that doesn't
// parse is recorded as describing no file, so it isn't read again until
// it changes.
func (c *Core) readCues(ctx context.Context, db *index.DB, todo []fs.Object) error {
	work := make(chan fs.Object)
	var wg sync.WaitGroup
	for range cueWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range work {
				c.setJob(func(j *jobStatus) { j.Current = o.Remote() })
				err := readCue(ctx, db, o)
				c.setJob(func(j *jobStatus) {
					j.Done++
					if err != nil && ctx.Err() == nil {
						j.Failed++
						if len(j.Failures) < maxFailures {
							j.Failures = append(j.Failures, fmt.Sprintf("%s: %v", o.Remote(), err))
						}
						fs.Errorf(o, "cue sheet: %v", err)
					}
				})
			}
		}()
	}
	for _, o := range todo {
		select {
		case work <- o:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
	return ctx.Err()
}

func readCue(ctx context.Context, db *index.DB, o fs.Object) error {
	rc, err := o.Open(ctx)
	if err != nil {
		return err
	}
	data, err := readSpan(io.LimitReader(rc, maxCueRead+1), spanLen(o, 0, maxCueRead+1))
	_ = rc.Close()
	if err != nil {
		return err
	}
	cue := index.Cue{Path: o.Remote(), Size: o.Size(), MTime: o.ModTime(ctx).UnixMilli()}
	if sheet, err := media.ParseCue(data); err != nil {
		fs.Debugf(o, "cue sheet: %v", err) // recorded as describing no file
	} else if stem := sheet.CueFileStem(); stem != "" {
		cue.Stem, cue.Sheet = stem, sheet
	}
	return db.PutCue(cue)
}

// placeParts gives each FLAC file the tracks of the sheet that describes
// it, or takes them away when no sheet does any more, and reports
// whether it changed any. mark is called before the first change.
func placeParts(db *index.DB, mark func() error) (bool, error) {
	cues, err := db.Cues()
	if err != nil {
		return false, err
	}
	files, err := db.PartFiles()
	if err != nil {
		return false, err
	}
	present := map[string]bool{}
	for _, f := range files {
		present[path.Dir(f.Path)+"\x00"+media.FileStem(f.Path)] = true
	}
	// The sheet for each folder and file name. Where two sheets name one
	// file (a ripper's sheet and a copy with ISRCs, say), the one named
	// as the file is wins, then the first by path. A sheet whose FILE
	// names no file in its folder (EAC's "Range.wav") describes the file
	// named as the sheet is, if no other sheet names that file.
	byKey := map[string]index.Cue{}
	var unmatched []index.Cue
	for _, cue := range cues {
		if cue.Stem == "" || cue.Sheet == nil {
			continue
		}
		key := path.Dir(cue.Path) + "\x00" + cue.Stem
		if !present[key] {
			unmatched = append(unmatched, cue)
			continue
		}
		if old, ok := byKey[key]; ok && !cueBefore(cue, old) {
			continue
		}
		byKey[key] = cue
	}
	sort.Slice(unmatched, func(i, j int) bool { return unmatched[i].Path < unmatched[j].Path })
	for _, cue := range unmatched {
		key := path.Dir(cue.Path) + "\x00" + media.FileStem(cue.Path)
		if _, taken := byKey[key]; !taken && present[key] {
			byKey[key] = cue
		}
	}
	changed := false
	for _, f := range files {
		cue, ok := byKey[path.Dir(f.Path)+"\x00"+media.FileStem(f.Path)]
		var parts []media.CuePart
		version := ""
		if ok {
			version = cue.Version()
			if version == f.Cue {
				continue
			}
			parts, err = cue.Sheet.Parts(f.DurationMS * media.CueFramesPerSecond / 1000)
			if err != nil {
				parts, version = nil, ""
			}
		}
		if version == f.Cue {
			continue // still no tracks
		}
		if err := mark(); err != nil {
			return changed, err
		}
		if err := db.SetParts(f.ID, version, parts); err != nil {
			return changed, fmt.Errorf("tracks of %s: %w", f.Path, err)
		}
		changed = true
	}
	return changed, nil
}

// cueBefore reports whether sheet a wins over sheet b for the file both
// describe: a sheet named as the file wins, then the first by path.
func cueBefore(a, b index.Cue) bool {
	if an, bn := media.FileStem(a.Path) == a.Stem, media.FileStem(b.Path) == b.Stem; an != bn {
		return an
	}
	return a.Path < b.Path
}
