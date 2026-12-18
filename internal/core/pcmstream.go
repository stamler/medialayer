package core

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/media"
)

// The stream server also serves FLAC decoded, as WAVE: at
// <file id>.wav for a file of format "flac" or "oga". Apple's players
// can't play FLAC in Ogg or 32-bit FLAC, so the app asks for those this
// way. The WAVE file is never made whole: each request decodes just the
// samples its byte range covers, from the frame that holds the first,
// found by bisecting the file (see media.FLACSource.Seek).
//
// <file id>-<n>.wav is track n of a file a cue sheet splits: a WAVE file
// of just the samples the index places the track at (index.Part).

// wavHeaderLen is the length of the WAVE header: RIFF, a
// WAVE_FORMAT_EXTENSIBLE fmt chunk and the data chunk's header.
const wavHeaderLen = 68

// maxPCMSources bounds streamServer.pcm.
const maxPCMSources = 16

// pcmSource is a FLAC file's decoding state that outlives one request.
type pcmSource struct {
	version string // objectVersion it was read at
	src     *media.FLACSource
}

// wavLayout is the WAVE file a FLAC stream, or samples [first, last) of
// it, becomes.
type wavLayout struct {
	width       int  // bytes a sample
	shift       uint // bits each sample is shifted up
	frameBytes  int64
	header      []byte
	size        int64
	first, last uint64
}

// newWAVLayout lays out samples [first, last) of src as WAVE; last is
// cut to the stream's end.
func newWAVLayout(src *media.FLACSource, first, last uint64) (wavLayout, error) {
	info := src.Info
	last = min(last, src.Total)
	if first >= last {
		return wavLayout{}, fmt.Errorf("no samples from %d to %d of %d", first, last, src.Total)
	}
	l := wavLayout{first: first, last: last}
	l.width, l.shift = src.PCMLayout()
	l.frameBytes = int64(l.width) * int64(info.Channels)
	count := last - first
	if count > uint64(1<<32-2-wavHeaderLen)/uint64(l.frameBytes) {
		return l, fmt.Errorf("%d samples are too many for a WAVE file (4 GB)", count)
	}
	data := int64(count) * l.frameBytes
	l.size = wavHeaderLen + data + data&1 // chunks are padded to even lengths
	h := make([]byte, 0, wavHeaderLen)
	h = append(h, "RIFF"...)
	h = binary.LittleEndian.AppendUint32(h, uint32(l.size-8))
	h = append(h, "WAVEfmt "...)
	h = binary.LittleEndian.AppendUint32(h, 40)
	h = binary.LittleEndian.AppendUint16(h, 0xfffe) // WAVE_FORMAT_EXTENSIBLE
	h = binary.LittleEndian.AppendUint16(h, uint16(info.Channels))
	h = binary.LittleEndian.AppendUint32(h, info.SampleRate)
	h = binary.LittleEndian.AppendUint32(h, info.SampleRate*uint32(l.frameBytes))
	h = binary.LittleEndian.AppendUint16(h, uint16(l.frameBytes))
	h = binary.LittleEndian.AppendUint16(h, uint16(l.width*8))
	h = binary.LittleEndian.AppendUint16(h, 22)
	h = binary.LittleEndian.AppendUint16(h, uint16(l.width*8)) // valid bits: shifted to fill
	// FLAC's channel orders, which are WAVE's.
	masks := [...]uint32{0x4, 0x3, 0x7, 0x33, 0x37, 0x3f, 0x70f, 0x63f}
	h = binary.LittleEndian.AppendUint32(h, masks[info.Channels-1])
	h = append(h, 1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71) // KSDATAFORMAT_SUBTYPE_PCM
	h = append(h, "data"...)
	h = binary.LittleEndian.AppendUint32(h, uint32(data))
	l.header = h
	return l, nil
}

// pcmSourceFor reads (or recalls) the FLAC header of o.
func (s *streamServer) pcmSourceFor(ctx context.Context, id string, o fs.Object, format string) (*media.FLACSource, error) {
	v := objectVersion(o)
	s.mu.Lock()
	p := s.pcm[id]
	s.mu.Unlock()
	if p != nil && p.version == v {
		return p.src, nil
	}
	src, err := media.OpenFLACSource(objectFetch(ctx, o), o.Size(), media.MaxHeader, format == "oga")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if len(s.pcm) >= maxPCMSources {
		clear(s.pcm)
	}
	s.pcm[id] = &pcmSource{version: v, src: src}
	s.mu.Unlock()
	return src, nil
}

// servePCM answers a request for <id>.wav, or <id>-<part>.wav for a
// part other than 0.
func (s *streamServer) servePCM(w http.ResponseWriter, r *http.Request, id string, part int, o fs.Object, format string) {
	ctx := r.Context()
	if format != "flac" && format != "oga" {
		http.Error(w, "only FLAC is served decoded", http.StatusNotFound)
		return
	}
	var startFrame, endFrame int64 = 0, -1
	if part != 0 {
		db := s.c.currentDB()
		if db == nil {
			http.Error(w, "no library", http.StatusNotFound)
			return
		}
		var err error
		if startFrame, endFrame, err = db.Part(id, part); err != nil {
			fs.Errorf(o, "stream track %d: %v", part, err)
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
	}
	for {
		src, err := s.pcmSourceFor(ctx, id, o, format)
		if err == nil {
			first, last := partSamples(src.Info.SampleRate, startFrame, endFrame, src.Total)
			var l wavLayout
			l, lerr := newWAVLayout(src, first, last)
			if lerr != nil { // the file's own fault, wherever it is read from
				fs.Errorf(o, "stream decoded: %v", lerr)
				http.Error(w, lerr.Error(), http.StatusBadGateway)
				return
			}
			s.noteServed(id, o)
			if err = s.writePCM(w, r, o, src, l); err == nil {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		delete(s.pcm, id)
		s.mu.Unlock()
		if next := s.failed(ctx, id, o); next != nil {
			o = next // a secondary failed: read the next source
			continue
		}
		fs.Errorf(o, "stream decoded: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
}

// writePCM answers the request from src. It returns an error, having
// written nothing, if the audio can't be read from o.
func (s *streamServer) writePCM(w http.ResponseWriter, r *http.Request, o fs.Object, src *media.FLACSource, l wavLayout) error {
	ctx := r.Context()
	start, end, partial, err := parseRange(r.Header.Get("Range"), l.size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", l.size))
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return nil
	}
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Type", "audio/wav")
	h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	h.Set("Last-Modified", o.ModTime(ctx).UTC().Format(http.TimeFormat))
	status := http.StatusOK
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, l.size))
		status = http.StatusPartialContent
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}

	// Find the first frame before answering, so a failure is an error.
	var frames *media.FLACFrames
	from := max(start, wavHeaderLen) - wavHeaderLen
	sample := l.first + uint64(from/l.frameBytes)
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
	defer func() {
		if frames != nil {
			_ = frames.Close()
		}
	}()
	if end >= wavHeaderLen {
		if frames, err = src.Seek(open, sample); err != nil {
			return fmt.Errorf("seek to sample %d: %w", sample, err)
		}
	}
	w.WriteHeader(status)
	if start < wavHeaderLen {
		if _, err := w.Write(l.header[start:min(end+1, wavHeaderLen)]); err != nil {
			return nil
		}
	}
	if frames == nil {
		return nil
	}
	left := end + 1 - max(start, wavHeaderLen) // bytes still to send
	skip := from % l.frameBytes                // of the first sample
	var buf []byte
	zeros := make([]byte, 64<<10)
	silence := func(n int64) bool {
		for n > 0 {
			k := min(n, int64(len(zeros)))
			if _, err := w.Write(zeros[:k]); err != nil {
				return false
			}
			n -= k
		}
		return true
	}
	retries := 0
	for left > 0 && sample < l.last {
		first, n, err := frames.Next()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				break
			}
			// A damaged frame: carry on from a frame past it, silent
			// in between, rather than silent to the end.
			fs.Errorf(o, "stream decoded: after sample %d: %v", sample, err)
			if retries++; retries > 64 || frames.Resync() != nil {
				break
			}
			continue
		}
		retries = 0
		n = int(min(uint64(n), l.last-min(first, l.last))) // past the track's end, or what the header promised
		if first+uint64(n) <= sample {
			continue
		}
		if first > sample { // samples lost to a damaged frame
			gap := min(int64(first-sample)*l.frameBytes-skip, left)
			if !silence(gap) {
				return nil
			}
			left -= gap
			sample, skip = first, 0
		}
		buf = media.AppendPCM(buf[:0], frames.Samples(), int(sample-first), n, l.width, l.shift)
		out := buf[min(skip, int64(len(buf))):]
		skip = 0
		out = out[:min(int64(len(out)), left)]
		if _, err := w.Write(out); err != nil {
			return nil // the player stopped or seeked
		}
		left -= int64(len(out))
		sample = first + uint64(n)
	}
	// A stream that ends early (a damaged file) ends in silence, so the
	// length matches what the header said; so does the pad byte.
	silence(left)
	return nil
}

// partSamples converts a track's place in CD frames (1/75 s; end -1 for
// the end of the stream) to samples [first, last) at rate.
func partSamples(rate uint32, startFrame, endFrame int64, total uint64) (first, last uint64) {
	at := func(frame int64) uint64 { return uint64(frame) * uint64(rate) / media.CueFramesPerSecond }
	first, last = at(max(startFrame, 0)), total
	if endFrame >= 0 {
		last = min(at(endFrame), total)
	}
	return first, last
}
