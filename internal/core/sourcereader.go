package core

import (
	"cmp"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs"
)

// Reading a file for the player (milestone 10, part two). A
// sourceReader reads a range of a file from one source and, when that
// source fails or is stopped, carries on from the next at the same byte.
// Each open of a source is a sourceStream, which times it: the numbers
// order the sources (readSources) and show in the Sources list.

// sourceReader reads bytes off to end of the file id, for as long as ctx
// lasts, from e's source and then whichever comes next.
type sourceReader struct {
	s   *streamServer
	ctx context.Context
	id  string
	end int64
	// from is the open of the source it reads, for leave to cut short.
	from atomic.Pointer[sourceOpen]

	// mu is held by Read, and by leave, which moves an open reader off a
	// stopped source between two reads. s.mu may be taken while it is
	// held, never the other way round.
	mu  sync.Mutex
	off int64 // the next byte
	e   objEntry
	rc  io.ReadCloser
	err error // no source is left, or it is closed
}

// sourceOpen is one open of a file, on a source by its id, and what ends
// it.
type sourceOpen struct {
	source string
	size   int64
	cancel context.CancelFunc
}

// openReader opens bytes start to end of the file id at e, or at the next
// source that opens.
func (s *streamServer) openReader(ctx context.Context, id string, e objEntry, start, end int64) (*sourceReader, error) {
	r := &sourceReader{s: s, ctx: ctx, id: id, off: start, end: end, e: e}
	s.readers.Store(r, nil) // before it opens, so a stop meanwhile finds it
	r.mu.Lock()
	r.open()
	err := r.err
	r.mu.Unlock()
	if err != nil {
		s.readers.Delete(r)
		return nil, err
	}
	return r, nil
}

// open opens the file at off, going on to the next source while that
// fails, and sets err if none opens. The caller holds mu.
func (r *sourceReader) open() {
	for {
		ctx, cancel := context.WithCancel(r.ctx)
		r.from.Store(&sourceOpen{r.e.src.ID, r.e.o.Size(), cancel})
		rc, err := r.s.openStream(ctx, r.e, r.s.hasOther(ctx, r.e.src, r.e.o.Remote(), r.e.o.Size()), r.off, r.end)
		if err == nil {
			r.rc = rc
			r.s.noteServed(r.id, r.e)
			if id := r.e.src.ID; r.s.c.stopped(id) {
				go r.leave(id) // stopped after e was chosen; from is set, so a later stop finds it
			}
			return
		}
		cancel()
		if !r.next() {
			r.err = err
			return
		}
	}
}

// shut closes the source being read. The caller holds mu.
func (r *sourceReader) shut() {
	if r.rc != nil {
		r.from.Load().cancel()
		_ = r.rc.Close()
		r.rc = nil
	}
}

// entry is what it reads from now.
func (r *sourceReader) entry() objEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.e
}

// next moves to the source after the one that just failed, or returns
// false if there is none. The caller holds mu.
func (r *sourceReader) next() bool {
	e, ok := r.s.failed(r.ctx, r.id, r.e)
	if ok {
		r.e = e
	}
	return ok
}

func (r *sourceReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		if r.off > r.end {
			return 0, io.EOF
		}
		if r.err != nil {
			return 0, r.err
		}
		n, err := r.rc.Read(p[:min(int64(len(p)), r.end-r.off+1)])
		r.off += int64(n)
		if err != nil && r.off <= r.end {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF // the file is longer than that
			}
			r.shut()
			if r.next() {
				r.open()
			} else {
				r.err = err
			}
		}
		if n > 0 || len(p) == 0 {
			return n, nil
		}
	}
}

func (r *sourceReader) Close() error {
	r.s.readers.Delete(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = io.ErrClosedPipe
	r.shut()
	return nil
}

// leave moves the reader off the source, which was stopped, if another
// one has the file.
func (r *sourceReader) leave(source string) {
	from := r.from.Load()
	if from == nil || from.source != source {
		return
	}
	e, _, err := r.s.object(r.ctx, r.id)
	if err != nil || e.src.ID == source || e.o.Size() != from.size {
		return // nowhere else to read it
	}
	from.cancel() // a read waiting on the source fails, and moves on itself
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rc == nil || r.off > r.end || r.e.src.ID != source || r.ctx.Err() != nil {
		return
	}
	r.shut()
	r.e = e
	r.open()
}

// leave moves every open reader off a source that was stopped, without
// waiting for them. The caller may hold c.mu.
func (s *streamServer) leave(source string) {
	s.mu.Lock()
	// What it served stays marked only if it is still read, elsewhere.
	kept := s.served[:0]
	for _, f := range s.served {
		if f.source != source {
			kept = append(kept, f)
		}
	}
	s.served = kept
	s.mu.Unlock()
	s.forgetAll() // and choose again
	s.readers.Range(func(r, _ any) bool {
		go r.(*sourceReader).leave(source)
		return true
	})
}

// streamObject is e's object, whose opens are sourceReaders from the
// source the file is read from by then, for code that reads an fs.Object.
type streamObject struct {
	fs.Object
	s  *streamServer
	id string
	e  objEntry
}

func (s *streamServer) following(id string, e objEntry) fs.Object {
	return streamObject{e.o, s, id, e}
}

func (o streamObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	start, end := int64(0), o.Size()-1
	for _, opt := range options {
		if r, ok := opt.(*fs.RangeOption); ok {
			start, end = r.Start, min(r.End, end)
		}
	}
	e := o.e
	if now, _, err := o.s.object(ctx, o.id); err == nil && now.o.Size() == e.o.Size() {
		e = now // an earlier open may have moved on
	}
	return o.s.openReader(ctx, o.id, e, start, end)
}

// stallAfter is how long a disk or a server on the network may take to
// answer a stream before the next source is read instead: a server
// switched off, or a lost network, gives no error for minutes. A cloud
// may be this slow, and has its own timeouts.
const stallAfter = 3 * time.Second

var errStalled = errors.New("the source stopped answering")

// hasOther looks whether another source than src has the file at path, so
// a stream needn't wait for src.
func (s *streamServer) hasOther(ctx context.Context, src readSource, path string, size int64) func() bool {
	return func() bool {
		return slices.ContainsFunc(s.c.readSources(), func(r readSource) bool {
			if r.ID == src.ID || !r.primary && s.unusable(r.source) {
				return false
			}
			_, err := s.sourceObject(ctx, r, always, path, size)
			return err == nil
		})
	}
}

func always() bool { return true }

// answers runs f, which uses src, until ctx ends or src took stallAfter
// and giveUp, asked that often meanwhile, says so. A cloud is always
// waited for.
// What f returns later goes to late.
func answers[T any](ctx context.Context, s *streamServer, src source, giveUp func() bool, f func() (T, error), late func(T)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := f()
		ch <- result{v, err}
	}()
	t := time.NewTicker(s.stallAfter)
	defer t.Stop()
	var asked chan bool // giveUp's answer, while it is asked
	var err error
	for err == nil {
		select {
		case r := <-ch:
			return r.v, r.err
		case <-ctx.Done():
			err = ctx.Err()
		case <-t.C:
			if !src.cloud() && asked == nil {
				asked = make(chan bool, 1)
				go func(answer chan<- bool) { answer <- giveUp() }(asked)
			}
		case yes := <-asked:
			if asked = nil; yes {
				err = errStalled
			}
		}
	}
	go func() {
		if r := <-ch; r.err == nil && late != nil {
			late(r.v)
		}
	}()
	var none T
	return none, err
}

// sourceStream is one open read of a source.
type sourceStream struct {
	s      *streamServer
	ctx    context.Context
	src    source
	rc     io.ReadCloser
	giveUp func() bool // as answers takes it
	// A disk or server is read in pieces of up to sourceBuf: on SMB each
	// read is a round trip. rest is what is left of the last piece.
	buf, rest []byte
	err       error // of the last piece

	began time.Time     // when it was opened
	busy  time.Duration // spent opening and reading, not waiting for the player
	n     int64         // read so far
	timed bool          // whether its speed counts, once speedBytes are read
}

const sourceBuf = 256 << 10

func (s *streamServer) openStream(ctx context.Context, e objEntry, giveUp func() bool, start, end int64) (*sourceStream, error) {
	st := &sourceStream{s: s, ctx: ctx, src: e.src.source, giveUp: giveUp, began: time.Now()}
	// Proton sends whole 4 MB blocks: a read from inside one gets more
	// than it asked for, and would look slow.
	st.timed = st.src.sourceType() != protonType || start%(4<<20) == 0
	open := func() (io.ReadCloser, error) { return e.o.Open(ctx, &fs.RangeOption{Start: start, End: end}) }
	var err error
	if st.src.cloud() {
		st.rc, err = open()
	} else {
		st.buf = make([]byte, min(sourceBuf, end-start+1))
		st.rc, err = answers(ctx, s, st.src, giveUp, open, func(rc io.ReadCloser) { _ = rc.Close() })
	}
	if err != nil {
		return nil, err
	}
	st.busy = time.Since(st.began)
	return st, nil
}

func (st *sourceStream) Read(p []byte) (int, error) {
	if st.src.cloud() {
		return st.timedRead(p, st.rc.Read)
	}
	for len(st.rest) == 0 {
		if st.err != nil {
			return 0, st.err
		}
		buf := st.buf
		var n int
		n, st.err = st.timedRead(buf, func(p []byte) (int, error) {
			type read struct {
				n   int
				err error
			}
			r, err := answers(st.ctx, st.s, st.src, st.giveUp, func() (read, error) {
				n, err := st.rc.Read(p)
				return read{n, err}, nil
			}, nil)
			return r.n, cmp.Or(err, r.err) // after a stall, the read may still write to buf
		})
		st.rest = buf[:n]
	}
	n := copy(p, st.rest)
	st.rest = st.rest[n:]
	return n, nil
}

// timedRead is read(p), timed.
func (st *sourceStream) timedRead(p []byte, read func([]byte) (int, error)) (int, error) {
	began := time.Now()
	n, err := read(p)
	st.busy += time.Since(began)
	if st.n == 0 && n > 0 {
		st.s.measured(st.src.ID, st.busy, 0)
	}
	st.n += int64(n)
	if st.timed && st.n >= st.s.speedBytes {
		st.timed = false
		// When the player kept it waiting, the bytes came meanwhile.
		if all := time.Since(st.began); st.busy > all*3/4 {
			st.s.measured(st.src.ID, 0, float64(st.n)/all.Seconds())
		}
	}
	return n, err
}

func (st *sourceStream) Close() error {
	if st.src.cloud() {
		return st.rc.Close()
	}
	go func() { _ = st.rc.Close() }() // a server that is gone may not answer
	return nil
}

// speedBytes is how much of a file is read to measure a source's speed:
// one of Proton's blocks, so what it sends is what is counted.
const speedBytes = 4 << 20

// speed is what a source did lately: how long its first bytes take, and
// bytes a second, that wait included. Each is a moving average, 0 until
// measured. They are kept while the app runs only, as they describe the
// network it is on; every sync measures again (measureSources).
type speed struct {
	latency time.Duration
	rate    float64
}

// measured adds a latency or a rate, whichever isn't 0, to a source's
// averages: a new one counts for a third.
func (s *streamServer) measured(source string, latency time.Duration, rate float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.speeds[source]
	switch {
	case latency > 0 && v.latency > 0:
		v.latency += (latency - v.latency) / 3
	case latency > 0:
		v.latency = latency
	}
	switch {
	case rate > 0 && v.rate > 0:
		v.rate += (rate - v.rate) / 3
	case rate > 0:
		v.rate = rate
	}
	s.speeds[source] = v
}

// speedOf returns a source's averages.
func (s *streamServer) speedOf(source string) speed {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.speeds[source]
}

// cost is how long the first megabyte of a read takes, or 0 if the
// source isn't measured yet.
func (v speed) cost() time.Duration {
	if v.latency == 0 || v.rate == 0 {
		return 0
	}
	return v.latency + time.Duration(float64(1<<20)/v.rate*float64(time.Second))
}

// measureWait bounds measureSources, which a sync waits for.
const measureWait = 15 * time.Second

// measureSources reads the start of a random track from each source that
// isn't stopped, to time it. Each sync does it once; a track being
// streamed comes first, and times its own source.
func (c *Core) measureSources(ctx context.Context) {
	db := c.currentDB()
	if db == nil {
		return
	}
	files, err := db.FilesToStart()
	if err != nil {
		return
	}
	type track struct {
		path string
		size int64
	}
	var tracks []track
	for _, f := range files {
		if f.Size >= c.stream.speedBytes {
			tracks = append(tracks, track{f.Path, f.Size})
		}
	}
	if len(tracks) == 0 {
		return
	}
	c.mu.Lock()
	var srcs []readSource
	for _, s := range append([]readSource{c.primaryLocked()}, c.secondariesLocked()...) {
		if !c.settings.Stopped[s.ID] {
			srcs = append(srcs, s)
		}
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, measureWait)
	defer cancel()
	_ = forEach(ctx, srcs, len(srcs), func(src readSource) error {
		// An added folder may not have every track yet.
		for range 3 {
			if c.stream.serving() || c.stopped(src.ID) || c.stream.unusable(src.source) {
				return nil
			}
			t := tracks[rand.IntN(len(tracks))]
			o, err := c.stream.sourceObject(ctx, src, always, t.path, t.size)
			if err != nil || o.Size() < c.stream.speedBytes {
				continue
			}
			st, err := c.stream.openStream(ctx, objEntry{o: o, src: src}, always, 0, o.Size()-1)
			if err != nil {
				continue
			}
			_, err = io.CopyN(io.Discard, st, c.stream.speedBytes)
			_ = st.Close()
			if err == nil {
				return nil
			}
		}
		return nil
	})
}
