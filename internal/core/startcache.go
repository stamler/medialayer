package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// The start cache (milestone 11) keeps the first seconds of every track
// on this device, so a track starts playing before any source answers.
// It is a folder in the data folder, cache/v<audio hash version>, with
// 256 subfolders 00 to ff; an entry is one file, named by the track's
// audio hash (the index's audio_sha256) and format, holding a start
// header and pieces of the file's own compressed bytes (startentry.go).
// The header leaves out tags (pictures, for MP4), and the audio hash
// doesn't cover them: a moved file keeps its entry, and so does a
// retagged FLAC or MP3 file (other files are filled again). The file
// itself is all there is: its size gives the bytes it holds, and the
// folder the hash version it is named by.
//
// A file played as it is (MP3, FLAC at 16 or 24 bits, MP4, CAF) is served
// from the
// entry as the start of the file, its header laid out to the index's
// audio_start (media.StartHead), while the rest is opened on the fastest
// source a few KB early, and those bytes are compared with the entry's
// end before going on (serveStart). A file played decoded, as WAVE (Ogg,
// other FLAC, the tracks a cue sheet splits a file into), is decoded from
// the entry and then from the source where the entry ends
// (servePCMStart): its entry holds what the decoder read to start each
// track. The hash pass fills entries after it hashes (fillStarts).

// startLength is how much of each track an entry holds.
var startLength = 6 * time.Second

// maxStart bounds an entry's audio bytes, against a wrong duration: 6 s
// of 24-bit 192 kHz FLAC is about 4 MB.
const maxStart = 8 << 20

// startOverlap is how many bytes before an entry's end the read of the
// rest begins, to check that the entry still matches the file.
const startOverlap = 4096

func (c *Core) startDir() string {
	return filepath.Join(c.dataDir, "cache", "v"+index.AudioHashVersion)
}

func (c *Core) startPath(sha []byte, format string) string {
	return filepath.Join(c.startDir(), startName(sha, format)[:2], startName(sha, format))
}

// startName names an entry: by hash and format, as a FLAC and an ALAC or
// Ogg file of the same audio share their hash, not their bytes.
func startName(sha []byte, format string) string {
	return hex.EncodeToString(sha) + "." + format
}

// playsDecoded reports whether the app asks for t decoded, as WAVE (as
// Player.streamExtension decides): Ogg, FLAC at depths Apple's decoders
// don't play, and the tracks a cue sheet splits a file into.
func playsDecoded(t index.FileToStart) bool {
	switch t.Format {
	case "oga", "vorbis", "opus":
		return true
	case "flac":
		return t.Parts > 0 || t.BitDepth != 16 && t.BitDepth != 24
	}
	return false
}

// removeStaleStarts removes cache folders of other audio hash versions,
// whose entries no index names any more. It runs at start-up.
func removeStaleStarts(dataDir string) {
	keep := "v" + index.AudioHashVersion
	old, _ := filepath.Glob(filepath.Join(dataDir, "cache", "*"))
	for _, p := range old {
		if filepath.Base(p) != keep {
			_ = os.RemoveAll(p)
		}
	}
}

// fillStart writes the entry of the file t, reading it from the fastest
// source that holds a current copy, and records and returns where its
// audio starts. The entry serves all of same, the files that share it
// (t among them): when any of them plays decoded, it holds the start of
// each track of each of them.
func (c *Core) fillStart(ctx context.Context, db *index.DB, t index.FileToStart, same []index.FileToStart) (int64, error) {
	decoded := false
	for _, f := range same {
		decoded = decoded || playsDecoded(f)
	}
	if t.DurationMS <= 0 && !decoded {
		return -1, errors.New("length not known")
	}
	e, err := c.stream.lookup(ctx, c.readSources(), t.Path, t.Size)
	if err != nil {
		return -1, err
	}
	// As the hash pass checks: the primary's file must be the row's.
	if e.src == nil && (e.o.Size() != t.Size || !sameTime(e.o.Fs(), t.MTime, e.o.ModTime(ctx).UnixMilli())) {
		return -1, errors.New("changed since it was indexed")
	}
	fetch := objectFetch(ctx, e.o)
	var head []byte
	var audioStart, audioEnd int64
	switch t.Format {
	case "flac":
		header, complete, err := media.FLACHeader(fetch, t.Size, media.MaxHeader)
		if err != nil {
			return -1, err
		}
		if !complete {
			return -1, fmt.Errorf("FLAC metadata over %d bytes", media.MaxHeader)
		}
		if head, err = media.FLACStartHeader(header); err != nil {
			return -1, err
		}
		audioStart, audioEnd = int64(len(header)), t.Size
	case "mp3":
		span, err := media.AudioSpan(fetch, t.Size, "mp3")
		if err != nil {
			return -1, err
		}
		audioStart, audioEnd = span.Start, span.End
	case "m4a":
		if head, audioStart, audioEnd, err = media.MP4StartHeader(fetch, t.Size); err != nil {
			return -1, err
		}
	case "caf":
		if head, audioStart, audioEnd, err = media.CAFStartHeader(fetch, t.Size); err != nil {
			return -1, err
		}
	default: // Ogg: the entry holds the file's own bytes from its start
	}
	// What the entry is read with must take what it is made with.
	if _, err := media.StartHead(t.Format, head, audioStart); err != nil {
		return -1, err
	}
	var pieces []media.Piece
	if decoded {
		// What the decoder reads to start each track, past the header
		// the entry keeps.
		var rec recorder
		var parts []media.CuePart
		whole := false
		for _, f := range same {
			if f.Parts == 0 {
				whole = true
				continue
			}
			p, err := db.Parts(f.ID)
			if err != nil {
				return -1, err
			}
			parts = append(parts, p...)
		}
		if whole && len(parts) > 0 {
			parts = append(parts, media.CuePart{Start: 0, End: -1})
		}
		// Files with the same sheet: each track once.
		seen := map[[2]int64]bool{}
		parts = slices.DeleteFunc(parts, func(p media.CuePart) bool {
			k := [2]int64{p.Start, p.End}
			if seen[k] {
				return true
			}
			seen[k] = true
			return false
		})
		if err := recordStarts(rec.fetch(fetch), rec.open(objectOpen(ctx, e.o)), t.Format, t.Size, parts); err != nil {
			return -1, err
		}
		if rec.bytes > maxStart*int64(1+len(parts)) {
			return -1, fmt.Errorf("starting it reads %d bytes", rec.bytes)
		}
		pieces = rec.from(audioStart)
	} else {
		n := min(audioEnd-audioStart, (audioEnd-audioStart)*startLength.Milliseconds()/t.DurationMS+1, maxStart)
		if n <= 0 {
			return -1, media.ErrNoAudio
		}
		audio, err := fetch(audioStart, n)
		if err != nil {
			return -1, err
		}
		if int64(len(audio)) != n {
			return -1, fmt.Errorf("read %d of %d audio bytes: %w", len(audio), n, io.ErrUnexpectedEOF)
		}
		pieces = []media.Piece{{Off: audioStart, B: audio}}
	}
	p := c.startPath(t.AudioSHA, t.Format)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return -1, err
	}
	if err := writeFileAtomic(p, encodeStart(head, pieces, audioStart)); err != nil {
		return -1, err
	}
	_, err = c.hashWriteOK(ctx, func() error {
		_, err := db.SetAudioStart(t.Path, t.Size, t.MTime, audioStart)
		return err
	})
	return audioStart, err
}

// fillStarts gives every track that has an audio hash its entry, one at a
// time and never while a stream is being served, then removes entries no
// track has any more. The hash pass runs it after hashing.
func (c *Core) fillStarts(ctx context.Context, db *index.DB) error {
	files, err := db.FilesToStart()
	if err != nil {
		return err
	}
	// A hash of decoded samples (FLAC, Ogg, ALAC) whose files of one
	// format hold audio of different lengths, or MP4 and CAF files laid
	// out differently (the entry keeps their layout), is the same audio
	// encoded or packed differently: one entry can't serve them all, so it
	// has none. An MP3 hash is of the audio bytes themselves, so its files
	// share their entry.
	keep := map[string]bool{}
	layout := map[string][2]int64{}
	note := func(t index.FileToStart, audioStart int64) {
		h := startName(t.AudioSHA, t.Format)
		if _, seen := keep[h]; !seen {
			keep[h] = true
		}
		if audioStart < 0 || t.Format == "mp3" {
			return
		}
		l := [2]int64{t.Size - audioStart}
		if t.Format == "m4a" || t.Format == "caf" {
			l = [2]int64{t.Size, audioStart}
		}
		if n, ok := layout[h]; ok && n != l && keep[h] {
			keep[h] = false
			_ = os.Remove(c.startPath(t.AudioSHA, t.Format)) // made for one of them
		}
		layout[h] = l
	}
	for _, t := range files {
		note(t, t.AudioStart)
	}
	same := map[string][]index.FileToStart{}
	for _, t := range files {
		h := startName(t.AudioSHA, t.Format)
		same[h] = append(same[h], t)
	}
	filled := 0
	for _, t := range files {
		if !keep[startName(t.AudioSHA, t.Format)] {
			continue
		}
		if _, err := os.Stat(c.startPath(t.AudioSHA, t.Format)); err == nil && t.AudioStart >= 0 {
			continue
		}
		for c.stream.serving() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		audioStart, err := c.fillStart(ctx, db, t, same[startName(t.AudioSHA, t.Format)])
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, ferr := c.libraryFs(ctx); ferr != nil {
				return ferr // the primary can't be reached: the next pass goes on
			}
			fs.Debugf(nil, "start cache: %s: %v", t.Path, err) // tried again by the next pass
			continue
		}
		note(t, audioStart)
		filled++
	}
	if filled > 0 {
		fs.Infof(nil, "start cache: filled %d tracks", filled)
	}
	// Entries are pruned only against an index that is whole: one a job
	// left half made (a first index or restore cut short) would lose them.
	if publishedVersion(db) == 0 {
		return nil
	}
	dirs, _ := filepath.Glob(filepath.Join(c.startDir(), "*", "*"))
	for _, p := range dirs {
		if !keep[filepath.Base(p)] {
			_ = os.Remove(p)
		}
	}
	return nil
}

// serveStart serves a request for the file id from its start cache entry
// and reports whether it did: when the file has one and the request starts
// inside it. The rest of the file, past the entry, is read from the
// fastest source, which is opened while the entry is sent.
func (s *streamServer) serveStart(w http.ResponseWriter, r *http.Request, id, ext string) bool {
	db := s.c.currentDB()
	if db == nil {
		return false
	}
	loc, err := db.Locate(id, replica)
	if err != nil || loc.AudioSHA == nil || loc.AudioStart < 0 || loc.Format != ext {
		return false
	}
	size := loc.Size
	start, end, partial, err := parseRange(r.Header.Get("Range"), size)
	st, serr := os.Stat(s.c.startPath(loc.AudioSHA, loc.Format))
	// The entry holds less than its size of audio: a request starting
	// past audio start plus that size is surely past it, but for an MP4
	// or CAF file's boxes after its audio (moov, pakt) the entry may keep.
	tail := loc.Format == "m4a" || loc.Format == "caf"
	if err != nil || serr != nil || !tail && start >= loc.AudioStart+st.Size() {
		return false
	}
	e, err := s.c.loadStart(loc)
	if err != nil {
		return false
	}
	head, path := e.prefix(), e.path
	if int64(len(head)) <= loc.AudioStart {
		return false
	}
	held := int64(len(head))
	if start >= held {
		// Bytes after the audio the entry holds, served when it holds
		// all the request asks for.
		p := e.at(start)
		if p == nil || end >= p.End() {
			return false
		}
		status := streamHeaders(w, loc.Format, start, end, size, partial, time.UnixMilli(loc.MTime))
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(p.B[start-p.Off : end+1-p.Off])
		}
		return true
	}
	status := streamHeaders(w, loc.Format, start, end, size, partial, time.UnixMilli(loc.MTime))
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return true
	}
	if end < held {
		w.WriteHeader(status)
		_, _ = w.Write(head[start : end+1])
		return true
	}

	// The rest, from startOverlap bytes before the entry's end (never
	// before the audio), opened while the entry is sent.
	from := max(held-startOverlap, loc.AudioStart)
	type opened struct {
		rc  io.ReadCloser
		o   fs.Object
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		o, _, err := s.object(r.Context(), id)
		if err != nil {
			ch <- opened{err: err}
			return
		}
		rc, o, err := openNext(s, r.Context(), id, o, func(o fs.Object) (io.ReadCloser, error) {
			return o.Open(r.Context(), &fs.RangeOption{Start: from, End: end})
		})
		ch <- opened{rc, o, err}
	}()
	w.WriteHeader(status)
	if _, err := w.Write(head[start:]); err != nil {
		go func() {
			if op := <-ch; op.rc != nil {
				_ = op.rc.Close()
			}
		}()
		return true
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	op := <-ch
	if op.err != nil {
		if r.Context().Err() == nil {
			fs.Errorf(nil, "stream %s: %v", id, op.err)
		}
		panic(http.ErrAbortHandler) // the player sees the response cut short
	}
	defer func() { _ = op.rc.Close() }()
	s.noteServed(id, op.o)
	overlap := make([]byte, held-from)
	if _, err := io.ReadFull(op.rc, overlap); err != nil {
		if r.Context().Err() == nil {
			fs.Debugf(op.o, "stream ended early: %v", err)
		}
		return true
	}
	if op.o.Size() != size || !bytes.Equal(overlap, head[from:]) {
		// The file isn't what the entry was made from (replaced with its
		// size and time kept, or the same audio encoded another way). The
		// entry's bytes are already sent, so the response is cut short:
		// the player may glitch or fail the track once, the next request
		// streams the file as it is now, and the filler makes the entry
		// again.
		fs.Infof(op.o, "start cache: the entry doesn't match the file; removed")
		_ = os.Remove(path)
		panic(http.ErrAbortHandler)
	}
	if _, err := io.CopyN(w, op.rc, end-held+1); err != nil && r.Context().Err() == nil {
		fs.Debugf(op.o, "stream ended early: %v", err)
	}
	return true
}

// servePCMStart serves a request for the file id, or track part of it,
// decoded, from its start cache entry and then the fastest source, and
// reports whether it did: when the file has an entry.
func (s *streamServer) servePCMStart(w http.ResponseWriter, r *http.Request, id string, part int) bool {
	db := s.c.currentDB()
	if db == nil {
		return false
	}
	loc, err := db.Locate(id, replica)
	if err != nil || loc.AudioSHA == nil || loc.AudioStart < 0 || decodedFormat(loc.Format) == "" {
		return false
	}
	var startFrame, endFrame int64 = 0, -1
	if part != 0 {
		if startFrame, endFrame, err = db.Part(id, part); err != nil {
			return false
		}
	}
	e, err := s.c.loadStart(loc)
	if err != nil {
		return false
	}
	ctx := r.Context()
	src := &lazySource{s: s, id: id, size: loc.Size}
	pcm, err := openPCMSource(loc.Format, e.fetch(ctx, src), loc.Size)
	if err != nil {
		return false
	}
	rate, _, total := pcm.PCMFormat()
	first, last := partSamples(rate, startFrame, endFrame, total)
	l, err := newWAVLayout(pcm, first, last)
	if err != nil {
		return false
	}
	if err := s.writePCM(w, r, pcm, l, e.open(ctx, src), time.UnixMilli(loc.MTime), loc.Path); err != nil {
		return false // nothing written: the plain stream answers
	}
	if src.o != nil {
		s.noteServed(id, src.o)
	}
	return true
}
