package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// A start cache entry on disk is a start header, then pieces of the
// file's own bytes:
//
//	uvarint len(header), header, then for each piece:
//	uvarint offset from the audio start, uvarint length, the bytes
//
// The header (media.StartHead) stands in for the file's bytes before its
// audio, without tags; offsets count from the audio start, so a retag
// that moves the audio keeps the entry. For a file played as it is, the
// one piece is the start of its audio; for one played decoded, the pieces
// are what the decoder read to start each of its tracks.

func encodeStart(header []byte, pieces []media.Piece, audioStart int64) []byte {
	b := binary.AppendUvarint(nil, uint64(len(header)))
	b = append(b, header...)
	for _, p := range pieces {
		b = binary.AppendUvarint(b, uint64(p.Off-audioStart))
		b = binary.AppendUvarint(b, uint64(len(p.B)))
		b = append(b, p.B...)
	}
	return b
}

// startEntry is an entry read for a file: the bytes it holds of the file
// as served, sorted by offset and apart.
type startEntry struct {
	path   string
	pieces []media.Piece
}

// lastStart is the entry read last, kept for the player's next request,
// which is mostly for the same track.
type lastStart struct {
	mu  sync.Mutex
	key string
	e   *startEntry
}

// loadStart reads the entry of the file at loc.
func (c *Core) loadStart(loc index.FileLocation) (*startEntry, error) {
	path := c.startPath(loc.AudioSHA, loc.Format)
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprint(path, st.Size(), st.ModTime().UnixNano(), loc.AudioStart, loc.Size)
	c.lastStart.mu.Lock()
	defer c.lastStart.mu.Unlock()
	if c.lastStart.key == key {
		return c.lastStart.e, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	e, err := decodeStart(b, loc.Format, loc.AudioStart, loc.Size)
	if err != nil {
		fs.Debugf(nil, "start cache: %s doesn't fit %s: %v", path, loc.Path, err)
		_ = os.Remove(path)
		return nil, err
	}
	e.path = path
	c.lastStart.key, c.lastStart.e = key, e
	return e, nil
}

func decodeStart(b []byte, format string, audioStart, size int64) (*startEntry, error) {
	bad := errors.New("damaged entry")
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k) {
		return nil, bad
	}
	head, err := media.StartHead(format, b[k:k+int(n)], audioStart)
	if err != nil {
		return nil, err
	}
	b = b[k+int(n):]
	all := append([]media.Piece(nil), head...)
	for len(b) > 0 {
		rel, k := binary.Uvarint(b)
		if k <= 0 || rel > uint64(size) {
			return nil, bad
		}
		b = b[k:]
		n, k := binary.Uvarint(b)
		if k <= 0 || n == 0 || n > uint64(len(b)-k) {
			return nil, bad
		}
		all = append(all, media.Piece{Off: audioStart + int64(rel), B: b[k : k+int(n)]})
		b = b[k+int(n):]
	}
	for _, p := range all {
		if p.Off < 0 || p.End() > size {
			return nil, bad
		}
	}
	pieces := joinPieces(all)
	return &startEntry{pieces: pieces}, nil
}

// prefix returns the bytes the entry holds from the file's start on.
func (e *startEntry) prefix() []byte {
	if len(e.pieces) == 0 || e.pieces[0].Off != 0 {
		return nil
	}
	return e.pieces[0].B
}

// at returns the piece that holds the byte at off, or nil.
func (e *startEntry) at(off int64) *media.Piece {
	i := sort.Search(len(e.pieces), func(i int) bool { return e.pieces[i].End() > off })
	if i < len(e.pieces) && e.pieces[i].Off <= off {
		return &e.pieces[i]
	}
	return nil
}

// lazySource is the file an entry stands in for, looked up the first
// time a read needs more than the entry holds; a source that fails is
// passed over for the next, as in a plain stream (openNext).
type lazySource struct {
	s    *streamServer
	id   string
	size int64 // the index's
	once sync.Once
	o    fs.Object
	err  error
}

// errSourceLost marks a read the source failed, past the entry: the
// stream is cut short rather than go on silent.
var errSourceLost = errors.New("the source can't be read")

// read runs f on the source.
func (l *lazySource) read(ctx context.Context, f func(fs.Object) error) error {
	l.once.Do(func() {
		if l.o, _, l.err = l.s.object(ctx, l.id); l.err == nil && l.o.Size() != l.size {
			l.err = fmt.Errorf("%d bytes, not the indexed %d", l.o.Size(), l.size)
		}
	})
	if l.err != nil {
		return fmt.Errorf("%w: %w", errSourceLost, l.err)
	}
	_, o, err := openNext(l.s, ctx, l.id, l.o, func(o fs.Object) (struct{}, error) { return struct{}{}, f(o) })
	l.o = o
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceLost, err)
	}
	return nil
}

// fetch reads from the entry where it holds the whole read, and from the
// source otherwise.
func (e *startEntry) fetch(ctx context.Context, src *lazySource) media.FetchFunc {
	return func(off, n int64) (b []byte, err error) {
		if p := e.at(off); p != nil && off+n <= p.End() {
			return p.B[off-p.Off : off-p.Off+n : off-p.Off+n], nil
		}
		err = src.read(ctx, func(o fs.Object) (err error) {
			b, err = objectFetch(ctx, o)(off, n)
			return err
		})
		return b, err
	}
}

// open reads from the entry for as long as it holds the bytes, then
// opens the source where it stops.
func (e *startEntry) open(ctx context.Context, src *lazySource) media.OpenFunc {
	fromSource := func(off, n int64) (rc io.ReadCloser, err error) {
		err = src.read(ctx, func(o fs.Object) (err error) {
			rc, err = objectOpen(ctx, o)(off, n)
			return err
		})
		if err != nil {
			return nil, err
		}
		return lostReader{rc}, nil
	}
	return func(off, n int64) (io.ReadCloser, error) {
		p := e.at(off)
		if p == nil {
			return fromSource(off, n)
		}
		local := bytes.NewReader(p.B[off-p.Off : min(p.End(), off+n)-p.Off])
		if off+n <= p.End() {
			return io.NopCloser(local), nil
		}
		rest := &lazyReader{open: func() (io.ReadCloser, error) { return fromSource(p.End(), off+n-p.End()) }}
		return struct {
			io.Reader
			io.Closer
		}{io.MultiReader(local, rest), rest}, nil
	}
}

// lostReader marks the errors of a read from the source errSourceLost.
type lostReader struct{ io.ReadCloser }

func (r lostReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = fmt.Errorf("%w: %w", errSourceLost, err)
	}
	return n, err
}

// lazyReader opens on its first read.
type lazyReader struct {
	open func() (io.ReadCloser, error)
	rc   io.ReadCloser
}

func (r *lazyReader) Read(p []byte) (int, error) {
	if r.rc == nil {
		rc, err := r.open()
		if err != nil {
			return 0, err
		}
		r.rc = rc
	}
	return r.rc.Read(p)
}

func (r *lazyReader) Close() error {
	if r.rc != nil {
		return r.rc.Close()
	}
	return nil
}

// recorder keeps what reads through it got, to make an entry of.
type recorder struct {
	pieces []media.Piece
	bytes  int64
}

func (r *recorder) add(off int64, b []byte) {
	if len(b) == 0 {
		return
	}
	r.pieces = append(r.pieces, media.Piece{Off: off, B: append([]byte(nil), b...)})
	r.bytes += int64(len(b))
}

func (r *recorder) fetch(f media.FetchFunc) media.FetchFunc {
	return func(off, n int64) ([]byte, error) {
		b, err := f(off, n)
		if err == nil {
			r.add(off, b)
		}
		return b, err
	}
}

func (r *recorder) open(f media.OpenFunc) media.OpenFunc {
	return func(off, n int64) (io.ReadCloser, error) {
		rc, err := f(off, n)
		if err != nil {
			return nil, err
		}
		return &recordReader{rc: rc, at: off, r: r}, nil
	}
}

type recordReader struct {
	rc io.ReadCloser
	at int64
	r  *recorder
}

func (t *recordReader) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	t.r.add(t.at, p[:n])
	t.at += int64(n)
	return n, err
}

func (t *recordReader) Close() error { return t.rc.Close() }

// from returns what was read at or after off, sorted and joined where
// reads overlap or meet.
func (r *recorder) from(off int64) []media.Piece {
	var in []media.Piece
	for _, p := range r.pieces {
		if p.End() <= off {
			continue
		}
		if p.Off < off {
			p = media.Piece{Off: off, B: p.B[off-p.Off:]}
		}
		in = append(in, p)
	}
	return joinPieces(in)
}

// joinPieces sorts pieces by offset and joins those that overlap or
// meet, into new slices.
func joinPieces(in []media.Piece) []media.Piece {
	sort.SliceStable(in, func(i, j int) bool { return in[i].Off < in[j].Off })
	var out []media.Piece
	for _, p := range in {
		if n := len(out); n > 0 && p.Off <= out[n-1].End() {
			last := &out[n-1]
			if p.End() > last.End() {
				last.B = append(last.B, p.B[last.End()-p.Off:]...)
			}
			continue
		}
		out = append(out, media.Piece{Off: p.Off, B: append([]byte(nil), p.B...)})
	}
	return out
}

// recordStarts decodes the first startLength of each track of the file
// (each a cue sheet splits it into, or the whole file) through r, so r
// holds what a stream of it reads to start.
func recordStarts(fetch media.FetchFunc, open media.OpenFunc, format string, size int64, parts []media.CuePart) error {
	src, err := openPCMSource(format, fetch, size)
	if err != nil {
		return err
	}
	rate, _, total := src.PCMFormat()
	if len(parts) == 0 {
		parts = []media.CuePart{{Start: 0, End: -1}}
	}
	for _, p := range parts {
		first, last := partSamples(rate, p.Start, p.End, total)
		want := min(first+uint64(startLength.Milliseconds())*uint64(rate)/1000, last)
		frames, err := src.Seek(open, first)
		if err != nil {
			return fmt.Errorf("seek to sample %d: %w", first, err)
		}
		err = decodeUntil(frames, want)
		_ = frames.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// decodeUntil decodes frames until one reaches sample want, or the end.
func decodeUntil(frames media.PCMFrames, want uint64) error {
	for {
		at, n, err := frames.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if at+uint64(n) >= want {
			return nil
		}
	}
}
