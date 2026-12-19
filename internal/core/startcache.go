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
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// The start cache (milestone 11) keeps the first seconds of every track
// on this device, so a track starts playing before any source answers.
// It is a folder in the data folder, cache/v<audio hash version>, with
// 256 subfolders 00 to ff; an entry is one file, named by the track's
// audio hash (the index's audio_sha256), holding the file's start header
// (media.FLACStartHeader, nothing for MP3) and the first bytes of its
// audio. As the audio hash doesn't cover tags, a retagged or moved file
// keeps its entry. The file itself is all there is: its size gives the
// bytes it holds, and the folder the hash version it is named by.
//
// Playing, the stream serves the entry as the start of the file, its
// header padded to the index's audio_start (media.ExpandStart), and opens
// the rest on the fastest source a few KB early, comparing those bytes
// with the entry's end before going on. The hash pass fills entries after
// it hashes (fillStarts), so a track gets its entry once it has a hash.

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

func (c *Core) startPath(sha []byte) string {
	h := hex.EncodeToString(sha)
	return filepath.Join(c.startDir(), h[:2], h)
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
// source that holds a current copy, and records where its audio starts.
func (c *Core) fillStart(ctx context.Context, db *index.DB, t index.FileToStart) (int64, error) {
	if t.DurationMS <= 0 {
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
	default:
		return -1, fmt.Errorf("no start for format %q", t.Format)
	}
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
	p := c.startPath(t.AudioSHA)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return -1, err
	}
	if err := writeFileAtomic(p, append(head, audio...)); err != nil {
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
	// A FLAC hash (of the decoded samples) whose files hold audio of
	// different lengths is the same audio encoded differently: one entry
	// can't serve them all, so it has none. An MP3 hash is of the audio
	// bytes themselves, so its files share their entry.
	keep := map[string]bool{}
	length := map[string]int64{}
	note := func(t index.FileToStart, audioStart int64) {
		h := hex.EncodeToString(t.AudioSHA)
		if _, seen := keep[h]; !seen {
			keep[h] = true
		}
		if audioStart < 0 || t.Format != "flac" {
			return
		}
		if n, ok := length[h]; ok && n != t.Size-audioStart {
			keep[h] = false
		}
		length[h] = t.Size - audioStart
	}
	for _, t := range files {
		note(t, t.AudioStart)
	}
	filled := 0
	for _, t := range files {
		if !keep[hex.EncodeToString(t.AudioSHA)] {
			continue
		}
		if _, err := os.Stat(c.startPath(t.AudioSHA)); err == nil && t.AudioStart >= 0 {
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
		audioStart, err := c.fillStart(ctx, db, t)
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
	path := s.c.startPath(loc.AudioSHA)
	st, serr := os.Stat(path)
	// The entry holds less than its size of audio: a request starting
	// past audio start plus that size is surely past it.
	if err != nil || serr != nil || start >= loc.AudioStart+st.Size() {
		return false
	}
	entry, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	head, err := media.ExpandStart(loc.Format, entry, loc.AudioStart)
	if err != nil || int64(len(head)) > size || int64(len(head)) <= loc.AudioStart {
		fs.Debugf(nil, "start cache: %s doesn't fit %s: %v", path, loc.Path, err)
		_ = os.Remove(path)
		return false
	}
	held := int64(len(head))
	if start >= held {
		return false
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
