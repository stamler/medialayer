package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/walk"
	"golang.org/x/text/cases"

	"github.com/stamler/medialayer/internal/library"
	"github.com/stamler/medialayer/internal/media"
)

// Compare takes stock of another folder of music against the library's
// primary, reading only (docs/consolidate.md, "Compare, read-only"). It
// is the first step of bringing a source in: what the other folder has
// that the primary lacks, what both have, and what differs.

// CompareSide is one folder to compare.
type CompareSide struct {
	Fs fs.Fs
	// Read says the folder is cheap to read (a disk on this computer):
	// audio hashes and tags are read from its files. Otherwise they come
	// only from a host helper's inventory in it, if one runs there.
	Read bool
}

// Groups of a file in the other folder.
const (
	CompareSame      = "same"          // same path, size and audio
	CompareSameSize  = "same size"     // same path and size; audio not known
	CompareRetagged  = "same audio"    // same path and audio; the tags or size differ
	CompareElsewhere = "elsewhere"     // same audio at another path on the primary
	CompareLikely    = "likely same"   // no audio hashes; tags and length match a primary track
	CompareConflict  = "different"     // same path, different audio
	CompareChanged   = "differs"       // same path, other size, audio not known
	CompareOnly      = "only there"    // nothing on the primary matches
	CompareOther     = "not music"     // not a file MediaLayer plays
	CompareUnread    = "couldn't read" // a file that failed to hash or parse
	CompareOutside   = "outside music" // a media file beside audio/music, not compared
)

// CompareEntry is one file of the other folder.
type CompareEntry struct {
	Group   string `json:"group"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Primary string `json:"primary,omitempty"` // the primary's matching file, if any
	Detail  string `json:"detail,omitempty"`
}

// Comparison is what Compare found.
type Comparison struct {
	PrimaryFiles int              `json:"primary_files"` // media files
	OtherFiles   int              `json:"other_files"`   // every file
	Counts       map[string]int   `json:"counts"`
	Bytes        map[string]int64 `json:"bytes"`
	// OnlyPrimary counts primary tracks the other folder has nowhere: no
	// file there with their audio, path and size, or (unhashed) tags.
	OnlyPrimary int            `json:"only_primary"`
	Entries     []CompareEntry `json:"entries"`
	// Notes say what the comparison couldn't know.
	Notes []string `json:"notes,omitempty"`
}

// cmpFile is one media file of either side.
type cmpFile struct {
	o     fs.Object
	audio []byte      // audio hash, if known
	info  *media.Info // tags, if known
	err   string
}

// Compare compares other with primary. progress, if set, is told what
// it is doing.
func Compare(ctx context.Context, primary, other CompareSide, progress func(string)) (*Comparison, error) {
	say := func(format string, args ...any) {
		if progress != nil {
			progress(fmt.Sprintf(format, args...))
		}
	}
	fold := cases.Fold() // not safe to share between goroutines
	// Each side's music is compared from its music folder (audio/music),
	// or from its top if it has none, as a folder of music from outside
	// MediaLayer has; a path is matched as it is below that folder.
	pdir, err := musicDir(ctx, primary.Fs)
	if err != nil {
		return nil, fmt.Errorf("list the primary: %w", err)
	}
	odir, err := musicDir(ctx, other.Fs)
	if err != nil {
		return nil, fmt.Errorf("list the other folder: %w", err)
	}
	key := func(dir, p string) string {
		if dir != "" {
			p = strings.TrimPrefix(p, dir+"/")
		}
		return fold.String(library.PrimaryKey(p))
	}
	say("listing the primary")
	pfiles, _, pout, err := compareList(ctx, primary.Fs, pdir)
	if err != nil {
		return nil, fmt.Errorf("list the primary: %w", err)
	}
	say("listing the other folder")
	ofiles, rest, oout, err := compareList(ctx, other.Fs, odir)
	if err != nil {
		return nil, fmt.Errorf("list the other folder: %w", err)
	}
	res := &Comparison{PrimaryFiles: len(pfiles), OtherFiles: len(ofiles) + len(rest) + len(oout),
		Counts: map[string]int{}, Bytes: map[string]int64{}}
	if len(pout) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("The primary has %d media files outside %s/, which weren't compared.", len(pout), pdir))
	}
	if pdir != odir {
		from := func(d string) string {
			if d == "" {
				return "its top"
			}
			return d + "/"
		}
		res.Notes = append(res.Notes, fmt.Sprintf("The primary's music is compared from %s and the other folder's from %s, so a path matches when it is the same below those folders.",
			from(pdir), from(odir)))
	}
	add := func(e CompareEntry) {
		res.Entries = append(res.Entries, e)
		res.Counts[e.Group]++
		res.Bytes[e.Group] += e.Size
	}
	for _, o := range rest {
		add(CompareEntry{Group: CompareOther, Path: o.Remote(), Size: o.Size()})
	}
	for _, f := range oout {
		add(CompareEntry{Group: CompareOutside, Path: f.o.Remote(), Size: f.o.Size(),
			Detail: "the folder's music is compared from " + odir + "/"})
	}

	// What each side knows of its files.
	// The other folder's audio is hashed only if the primary's is known:
	// otherwise the hashes couldn't be used.
	primaryKnown := primary.Read
	for i, side := range []struct {
		name  string
		s     CompareSide
		files []*cmpFile
	}{{"primary", primary, pfiles}, {"other folder", other, ofiles}} {
		inv := loadHostIndex(ctx, side.s.Fs)
		if i == 0 && inv != nil {
			primaryKnown = true
		}
		switch {
		case side.s.Read:
			hash := i == 0 || primaryKnown
			what := "tags and audio hashes"
			if !hash {
				what = "tags"
			}
			say("reading the %s's %d tracks for %s", side.name, len(side.files), what)
			compareRead(ctx, side.files, inv, hash, func(done int) {
				if done%100 == 0 {
					say("%d of %d", done, len(side.files))
				}
			})
		case inv != nil:
			say("taking the %s's tags and audio hashes from its host helper", side.name)
			missing := 0
			for _, f := range side.files {
				fromHost(ctx, inv, f)
				if f.audio == nil {
					missing++
				}
			}
			if missing > 0 {
				res.Notes = append(res.Notes, fmt.Sprintf("The %s's host helper has no audio hash for %d of its %d tracks (new or changed since it last ran, or made by another version), so those are matched by path and size only.",
					side.name, missing, len(side.files)))
			}
		default:
			res.Notes = append(res.Notes, fmt.Sprintf("The %s has no host helper and is slow to read, so its files are matched by path and size only: a retagged or moved copy may show as \"%s\" or \"%s\".",
				side.name, CompareChanged, CompareOnly))
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err // stopped: a partial comparison would mislead
	}
	// Indexes of the primary.
	byPath := map[string]*cmpFile{}
	byAudio := map[string]*cmpFile{}
	byTags := map[string]*cmpFile{}
	// The primary's tracks the other folder has; a duplicate on the
	// primary counts as had when its audio or tags were.
	usedPrimary := map[*cmpFile]bool{}
	usedAudio := map[string]bool{}
	usedTags := map[string]bool{}
	for _, f := range pfiles {
		byPath[key(pdir, f.o.Remote())] = f
		if f.audio != nil {
			byAudio[string(f.audio)] = f
		}
		if k := tagKey(fold, f.info); k != "" {
			byTags[k] = f
		}
	}
	for _, f := range ofiles {
		e := CompareEntry{Path: f.o.Remote(), Size: f.o.Size()}
		p := byPath[key(odir, f.o.Remote())]
		var matched *cmpFile // the primary file whose track this is
		switch {
		case f.err != "":
			e.Group, e.Detail = CompareUnread, f.err
		case p != nil && f.audio != nil && p.audio != nil:
			e.Primary = p.o.Remote()
			switch {
			case !bytes.Equal(f.audio, p.audio):
				e.Group = CompareConflict
				if q := byAudio[string(f.audio)]; q != nil {
					e.Detail = "its audio is at " + q.o.Remote() + " on the primary"
					matched = q
				}
			case f.o.Size() == p.o.Size():
				e.Group, matched = CompareSame, p
			default:
				e.Group, matched = CompareRetagged, p
			}
		case p != nil && f.o.Size() == p.o.Size():
			e.Group, e.Primary, matched = CompareSameSize, p.o.Remote(), p
		case p != nil:
			e.Group, e.Primary = CompareChanged, p.o.Remote()
			e.Detail = fmt.Sprintf("%d bytes here, %d on the primary", f.o.Size(), p.o.Size())
		case f.audio != nil && byAudio[string(f.audio)] != nil:
			matched = byAudio[string(f.audio)]
			e.Group, e.Primary = CompareElsewhere, matched.o.Remote()
		case tagKey(fold, f.info) != "" && byTags[tagKey(fold, f.info)] != nil && (f.audio == nil || byTags[tagKey(fold, f.info)].audio == nil):
			matched = byTags[tagKey(fold, f.info)]
			e.Group, e.Primary = CompareLikely, matched.o.Remote()
		default:
			e.Group = CompareOnly
		}
		if matched != nil {
			usedPrimary[matched] = true
			if matched.audio != nil {
				usedAudio[string(matched.audio)] = true
			}
			if e.Group == CompareLikely {
				usedTags[tagKey(fold, matched.info)] = true
			}
		}
		add(e)
	}
	for _, f := range pfiles {
		had := usedPrimary[f] || f.audio != nil && usedAudio[string(f.audio)]
		if k := tagKey(fold, f.info); !had && k != "" && f.audio == nil {
			had = usedTags[k]
		}
		if !had {
			res.OnlyPrimary++
		}
	}
	sort.Slice(res.Entries, func(i, j int) bool {
		if res.Entries[i].Group != res.Entries[j].Group {
			return res.Entries[i].Group < res.Entries[j].Group
		}
		return res.Entries[i].Path < res.Entries[j].Path
	})
	return res, nil
}

// musicDir is the folder of f to compare: its music folder
// (library.MusicDir) if it has one, else its top.
func musicDir(ctx context.Context, f fs.Fs) (string, error) {
	_, err := f.List(ctx, library.MusicDir)
	switch {
	case err == nil:
		return library.MusicDir, nil
	case errors.Is(err, fs.ErrorDirNotFound):
		return "", nil
	}
	return "", err
}

// compareList lists a folder's media files under dir, its other files,
// and its media files outside dir apart, leaving out its .medialayer and
// system files.
func compareList(ctx context.Context, f fs.Fs, dir string) (media []*cmpFile, rest []fs.Object, outside []*cmpFile, err error) {
	err = walk.ListR(ctx, f, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			o, ok := e.(fs.Object)
			if !ok || strings.HasPrefix(o.Remote(), repoDir+"/") || systemFile(o.Remote()) {
				continue
			}
			switch {
			case mediaFormat(o.Remote()) != "" && dir != "" && !strings.HasPrefix(o.Remote(), dir+"/"):
				outside = append(outside, &cmpFile{o: o})
			case mediaFormat(o.Remote()) != "":
				media = append(media, &cmpFile{o: o})
			default:
				rest = append(rest, o)
			}
		}
		return nil
	})
	return media, rest, outside, err
}

// systemFile reports files an operating system leaves in folders.
func systemFile(p string) bool {
	base := path.Base(p)
	return base == ".DS_Store" || base == "Thumbs.db" || base == "desktop.ini" || strings.HasPrefix(base, "._")
}

// compareRead reads tags and audio hashes from a fast folder's files,
// several at once, taking them from its host helper where it has them.
func compareRead(ctx context.Context, files []*cmpFile, inv *hostIndex, hash bool, done func(int)) {
	work := make(chan *cmpFile)
	var wg sync.WaitGroup
	var mu sync.Mutex
	n := 0
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				fromHost(ctx, inv, f)
				if f.info == nil {
					if info, err := readInfo(ctx, f.o); err == nil {
						info.Pictures = nil
						f.info = info
					}
				}
				if f.audio == nil && hash {
					sha, err := hashAudio(ctx, f.o)
					if err != nil && ctx.Err() == nil {
						f.err = "audio hash: " + err.Error()
					}
					f.audio = sha
				}
				mu.Lock()
				n++
				done(n)
				mu.Unlock()
			}
		}()
	}
	for _, f := range files {
		select {
		case work <- f:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
}

// fromHost takes f's tags and audio hash from a host helper's
// inventory, for exactly this file.
func fromHost(ctx context.Context, inv *hostIndex, f *cmpFile) {
	if inv == nil {
		return
	}
	mtime := f.o.ModTime(ctx).UnixMilli()
	if sha := inv.audioSHA(f.o.Remote(), f.o.Size(), mtime); sha != nil {
		f.audio = sha
	}
	if r := inv.row(f.o.Remote(), f.o.Size(), mtime); r != nil && r.Info != nil && inv.tags {
		f.info = r.Info.mediaInfo()
	}
}

// tagKey is a track's artist, album, title and length to the second,
// for matching without audio hashes; "" when the tags don't say enough.
func tagKey(fold cases.Caser, info *media.Info) string {
	if info == nil {
		return ""
	}
	get := func(k string) string {
		for _, t := range info.Tags {
			if t.Key == k {
				return fold.String(strings.TrimSpace(t.Value))
			}
		}
		return ""
	}
	title, artist := get("TITLE"), get("ARTIST")
	if title == "" || artist == "" || info.DurationMS <= 0 {
		return ""
	}
	return strings.Join([]string{artist, get("ALBUM"), title, strconv.FormatInt((info.DurationMS+500)/1000, 10)}, "\x00")
}
