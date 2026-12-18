package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	gohash "hash"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// Splitting a file a cue sheet splits makes it what the sheet says it
// is: a FLAC file for each track, in the file's folder, named by its
// number and title and tagged from the sheet. The audio is decoded and
// encoded again (a track's start rarely falls on a FLAC frame), and each
// new file is decoded once more and checked against the original's
// samples before it is written. Once every track of a file is written,
// the file is deleted from the library as Delete from Library does, so
// every source keeps it in its Trash for 30 days. Its cue sheet and
// other companions stay.

// SplitTracks splits the files with these ids, each of which a cue
// sheet splits into tracks, in the next Sync.
func (c *Core) SplitTracks(fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	db := c.currentDB()
	if db == nil {
		return errNoLibrary
	}
	seen := map[string]bool{}
	var ids []string
	for _, t := range fileIDs {
		id, _, err := index.SplitPartID(t)
		if err != nil {
			return err
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		var missing bool
		if err := db.SQL().QueryRow(`SELECT missing FROM file WHERE id = ?`, id).Scan(&missing); err != nil || missing {
			return fmt.Errorf("file %s isn't in the library", id)
		}
		n, err := db.PartCount(id)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("file %s has no cue sheet's tracks to split it into", id)
		}
		ids = append(ids, id)
	}
	if err := c.queueTrashOp(&pendingOp{Kind: "split", IDs: ids}); err != nil {
		return err
	}
	c.logActivity(ActivityUser, fmt.Sprintf("You asked to split %d %s into tracks", len(ids), plural(len(ids), "file", "files")))
	return nil
}

// splitFiles writes the tracks of each file on the Primary f, and
// returns the ids of the files it finished, which the caller deletes.
// A file that fails is left as it was, and the error says why; the
// files done before it are still returned.
func (c *Core) splitFiles(ctx context.Context, f fs.Fs, ids []string) ([]string, error) {
	db := c.currentDB()
	if db == nil {
		return nil, errNoLibrary
	}
	var done []string
	for i, id := range ids {
		c.setJob(func(j *jobStatus) {
			j.Phase, j.Done, j.Total, j.Current = PhaseSplitting, int64(i), int64(len(ids)), ""
		})
		if err := c.splitFile(ctx, f, db, id); err != nil {
			return done, err
		}
		done = append(done, id)
	}
	return done, nil
}

// splitTrack is one track of a file being split.
type splitTrack struct {
	part        media.CuePart
	name        string // its path on the Primary
	first, last uint64 // its samples
	tags        []media.Tag
}

func (c *Core) splitFile(ctx context.Context, f fs.Fs, db *index.DB, id string) error {
	loc, err := db.Locate(id, replica)
	if err != nil {
		return fmt.Errorf("file %s isn't in the index: %w", id, err)
	}
	if loc.Format != "flac" && loc.Format != "oga" {
		return fmt.Errorf("%s: only FLAC files are split", loc.Path)
	}
	parts, err := db.Parts(id)
	if err != nil {
		return err
	}
	if len(parts) < 2 {
		return fmt.Errorf("%s: no cue sheet splits it into tracks", loc.Path)
	}
	fileTags, err := db.FileTags(id)
	if err != nil {
		return err
	}
	o, err := f.NewObject(ctx, loc.Path)
	if err != nil {
		return fmt.Errorf("%s: %w", loc.Path, err)
	}
	if o.Size() != loc.Size {
		return fmt.Errorf("%s changed since it was indexed; try again after the next sync", loc.Path)
	}
	info, err := readInfo(ctx, o) // its pictures, which the tracks keep
	if err != nil {
		return fmt.Errorf("%s: %w", loc.Path, err)
	}
	src, err := media.OpenFLACSource(objectFetch(ctx, o), o.Size(), media.MaxHeader, loc.Format == "oga")
	if err != nil {
		return fmt.Errorf("%s: %w", loc.Path, err)
	}
	bps := int(src.Info.BitsPerSample)
	tracks, err := planSplit(ctx, f, loc.Path, parts, fileTags, src)
	if err != nil {
		return err
	}

	open := func(off, n int64) (io.ReadCloser, error) {
		rc, err := o.Open(ctx, &fs.RangeOption{Start: off, End: off + n - 1})
		if err != nil {
			return nil, err
		}
		return struct {
			io.Reader
			io.Closer
		}{ctxReader{ctx, io.LimitReader(rc, n)}, rc}, nil
	}
	frames, err := src.Seek(open, tracks[0].first)
	if err != nil {
		return fmt.Errorf("%s: %w", loc.Path, err)
	}
	defer func() { _ = frames.Close() }()

	sample := tracks[0].first // the next sample wanted
	var first uint64          // of the frame in hand
	var n int                 // its samples; 0 when one is needed
	whole := md5.New()        // of the file's audio, as STREAMINFO has it
	var buf []byte
	for i, t := range tracks {
		c.setJob(func(j *jobStatus) { j.Current = path.Base(t.name) })
		w, err := media.NewFLACWriter(src.Info.SampleRate, int(src.Info.Channels), bps, t.tags, info.Pictures)
		if err != nil {
			return fmt.Errorf("%s: %w", loc.Path, err)
		}
		want := newPCMSum(int(src.Info.Channels))
		for sample < t.last {
			if n == 0 || sample >= first+uint64(n) {
				if first, n, err = frames.Next(); err != nil {
					return fmt.Errorf("%s: after sample %d: %w", loc.Path, sample, err)
				}
				if first > sample {
					return fmt.Errorf("%s: samples %d to %d are missing", loc.Path, sample, first)
				}
				continue
			}
			from := int(sample - first)
			to := int(min(first+uint64(n), t.last) - first)
			if err := w.Write(frames.Samples(), from, to); err != nil {
				return fmt.Errorf("%s: %w", loc.Path, err)
			}
			want.add(frames.Samples(), from, to)
			buf = media.AppendPCM(buf[:0], frames.Samples(), from, to, (bps+7)/8, 0)
			whole.Write(buf)
			sample = first + uint64(to)
		}
		b, err := w.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		if err := checkSplit(b, src.Info, want, t.last-t.first); err != nil {
			return fmt.Errorf("%s: the new file doesn't decode to the track's audio: %w", t.name, err)
		}
		if err := putSplit(ctx, f, t.name, b); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		fs.Infof(f, "split %s: wrote track %d of %d, %s", loc.Path, i+1, len(tracks), t.name)
	}
	// The tracks hold all of the file's audio; it must be what the file
	// was made from, or the file is damaged and is kept.
	if sum := whole.Sum(nil); src.Info.MD5 != [16]byte{} && !bytes.Equal(sum, src.Info.MD5[:]) {
		return fmt.Errorf("%s: its audio isn't what its STREAMINFO says it was made from (MD5); its tracks were written, but it is kept", loc.Path)
	}
	return nil
}

// planSplit names each track's file and gives it its samples and tags.
func planSplit(ctx context.Context, f fs.Fs, p string, parts []media.CuePart, fileTags []media.Tag,
	src *media.FLACSource) ([]splitTrack, error) {
	if !media.EncodableBits(int(src.Info.BitsPerSample)) {
		return nil, fmt.Errorf("%s: %d-bit FLAC isn't split", p, src.Info.BitsPerSample)
	}
	dir := path.Dir(p)
	names := map[string]bool{}
	var out []splitTrack
	for _, part := range parts {
		first, last := partSamples(src.Info.SampleRate, part.Start, part.End, src.Total)
		if first >= last {
			return nil, fmt.Errorf("%s: track %d has no audio", p, part.Number)
		}
		t := splitTrack{part: part, first: first, last: last, tags: splitTags(part, fileTags, len(parts))}
		title := ""
		for _, tg := range t.tags {
			if tg.Key == "TITLE" {
				title = tg.Value
				break
			}
		}
		t.name = path.Join(dir, trackFileName(part.Number, title))
		if len(out) == 0 {
			t.first = 0 // audio before the first track's INDEX 01 (a hidden track) is kept with it
		}
		if names[strings.ToLower(t.name)] {
			t.name = path.Join(dir, trackFileName(part.Number, title+" "+strconv.Itoa(part.Number)))
		}
		names[strings.ToLower(t.name)] = true
		out = append(out, t)
	}
	out[len(out)-1].last = src.Total // and all after the last track's start
	return out, nil
}

// splitTags are a track's tags: its own from the sheet, then the file's
// for every other key, and the number of tracks. The file's tags that
// describe the whole CD as one track (its title, cue sheet, rip log,
// track count, ReplayGain and AccurateRip results) are left out.
func splitTags(part media.CuePart, fileTags []media.Tag, tracks int) []media.Tag {
	own := map[string]bool{}
	var out []media.Tag
	for _, t := range part.Tags {
		own[t.Key] = true
		out = append(out, t)
	}
	drop := map[string]bool{"TITLE": true, "TRACKNUMBER": true, "ISRC": true, "CUESHEET": true, "LOG": true,
		"TRACKTOTAL": true, "TOTALTRACKS": true}
	for _, t := range fileTags {
		k := strings.ToUpper(t.Key)
		if own[t.Key] || drop[k] || strings.HasPrefix(k, "REPLAYGAIN_TRACK_") || strings.HasPrefix(k, "ACCURATERIP") ||
			strings.HasPrefix(k, "CUE_TRACK") {
			continue
		}
		out = append(out, t)
	}
	return append(out, media.Tag{Key: "TRACKTOTAL", Value: strconv.Itoa(tracks)})
}

// maxNameBytes bounds a track file's name; every cloud takes 255.
const maxNameBytes = 180

// trackFileName is "NN Title.flac", with characters no file system takes
// replaced.
func trackFileName(n int, title string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(title) {
		switch {
		case strings.ContainsRune(`/\:*?"<>|`, r) || unicode.IsControl(r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	t := strings.TrimRight(b.String(), ". ") // Windows drops trailing dots and spaces
	for len(t) > maxNameBytes {
		_, size := utf8.DecodeLastRuneInString(t)
		t = t[:len(t)-size]
	}
	t = strings.TrimRight(t, ". ")
	if t == "" {
		t = "Track"
	}
	return fmt.Sprintf("%02d %s.flac", n, t)
}

// pcmSum hashes samples, channel by channel interleaved, as 32-bit
// little-endian values.
type pcmSum struct {
	h     gohash.Hash
	count uint64
	buf   []byte
}

func newPCMSum(channels int) *pcmSum { return &pcmSum{h: sha256.New()} }

func (p *pcmSum) add(chans [][]int64, from, to int) {
	p.buf = p.buf[:0]
	for i := from; i < to; i++ {
		for _, c := range chans {
			p.buf = binary.LittleEndian.AppendUint32(p.buf, uint32(int32(c[i])))
		}
	}
	p.h.Write(p.buf)
	p.count += uint64(to - from)
}

// checkSplit decodes a new track's file and checks that its samples are
// the ones written: count of them, and their hash.
func checkSplit(b []byte, src media.StreamInfo, want *pcmSum, count uint64) error {
	d, err := media.NewFLACDecoder(bufio.NewReader(bytes.NewReader(b)))
	if err != nil {
		return err
	}
	if d.Info.SampleRate != src.SampleRate || d.Info.Channels != src.Channels || d.Info.BitsPerSample != src.BitsPerSample {
		return fmt.Errorf("%d Hz, %d channels, %d bits", d.Info.SampleRate, d.Info.Channels, d.Info.BitsPerSample)
	}
	got := newPCMSum(int(d.Info.Channels))
	for {
		n, err := d.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		got.add(d.Samples, 0, n)
	}
	if got.count != count || want.count != count {
		return fmt.Errorf("%d samples, want %d", got.count, count)
	}
	if !bytes.Equal(got.h.Sum(nil), want.h.Sum(nil)) {
		return errors.New("the samples differ")
	}
	return nil
}

// putSplit writes a track's file to the Primary and checks what arrived:
// its size, and its hash where the cloud lists one. A file already at
// the name with these very bytes (from a split cut short before) is
// kept; any other is an error.
func putSplit(ctx context.Context, f fs.Fs, remote string, b []byte) error {
	if o, err := f.NewObject(ctx, remote); err == nil {
		if same, err := sameBytes(ctx, f, o, b, false); err != nil || !same {
			return fmt.Errorf("another file is already there; move it away and split again")
		}
		return nil
	} else if !errors.Is(err, fs.ErrorObjectNotFound) {
		return err
	}
	if err := putWhole(ctx, f, remote, bytes.NewReader(b), int64(len(b)), time.Now()); err != nil {
		return err
	}
	o, err := f.NewObject(ctx, remote)
	if err != nil {
		return err
	}
	if same, err := sameBytes(ctx, f, o, b, true); err != nil {
		return err
	} else if !same {
		return errors.New("what arrived isn't what was written")
	}
	return nil
}

// sameBytes reports whether o holds b: the same size, and the same hash
// where the cloud lists one. Without a hash it can't tell: it trusts the
// size for a file just written, and says no for one that was there
// before.
func sameBytes(ctx context.Context, f fs.Fs, o fs.Object, b []byte, written bool) (bool, error) {
	if o.Size() != int64(len(b)) {
		return false, nil
	}
	for _, ht := range []hash.Type{hash.SHA256, hash.SHA1, hash.MD5} {
		if !f.Hashes().Contains(ht) {
			continue
		}
		listed, err := o.Hash(ctx, ht)
		if err != nil || listed == "" {
			continue
		}
		mine, err := hash.NewMultiHasherTypes(hash.NewHashSet(ht))
		if err != nil {
			return false, err
		}
		_, _ = mine.Write(b)
		sum, err := mine.SumString(ht, false)
		return err == nil && strings.EqualFold(sum, listed), err
	}
	return written, nil
}
