package core

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/media"
)

// The stream server also serves FLAC, Vorbis and Opus decoded, as WAVE:
// at <file id>.wav for a file of format "flac", "oga", "vorbis" or
// "opus". Apple's players can't play Ogg or 32-bit FLAC, so the app asks
// for those this way. The WAVE file is never made whole: each request
// decodes just the samples its byte range covers, from the frame (or
// packet) that holds the first, found by bisecting the file (see
// media.FLACSource.Seek and media.OggSource.Seek).
//
// <file id>-<n>.wav is track n of a file a cue sheet splits: a WAVE file
// of just the samples the index places the track at (index.Part).

// wavHeaderLen is the length of the WAVE header: RIFF, a
// WAVE_FORMAT_EXTENSIBLE fmt chunk and the data chunk's header.
const wavHeaderLen = 68

// maxPCMSources bounds streamServer.pcm.
const maxPCMSources = 16

// pcmSource is a file's decoding state that outlives one request.
type pcmSource struct {
	version string // objectVersion it was read at
	src     media.PCMSource
}

// wavLayout is the WAVE file a decoded stream, or samples [first, last)
// of it, becomes.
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
func newWAVLayout(src media.PCMSource, first, last uint64) (wavLayout, error) {
	rate, channels, total := src.PCMFormat()
	last = min(last, total)
	if first >= last {
		return wavLayout{}, fmt.Errorf("no samples from %d to %d of %d", first, last, total)
	}
	l := wavLayout{first: first, last: last}
	l.width, l.shift = src.PCMLayout()
	l.frameBytes = int64(l.width) * int64(channels)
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
	h = binary.LittleEndian.AppendUint16(h, uint16(channels))
	h = binary.LittleEndian.AppendUint32(h, rate)
	h = binary.LittleEndian.AppendUint32(h, rate*uint32(l.frameBytes))
	h = binary.LittleEndian.AppendUint16(h, uint16(l.frameBytes))
	h = binary.LittleEndian.AppendUint16(h, uint16(l.width*8))
	h = binary.LittleEndian.AppendUint16(h, 22)
	h = binary.LittleEndian.AppendUint16(h, uint16(l.width*8)) // valid bits: shifted to fill
	// FLAC's channel orders, which are WAVE's (Ogg's are put in them).
	masks := [...]uint32{0x4, 0x3, 0x7, 0x33, 0x37, 0x3f, 0x70f, 0x63f}
	h = binary.LittleEndian.AppendUint32(h, masks[channels-1])
	h = append(h, 1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71) // KSDATAFORMAT_SUBTYPE_PCM
	h = append(h, "data"...)
	h = binary.LittleEndian.AppendUint32(h, uint32(data))
	l.header = h
	return l, nil
}

// pcmSourceFor reads (or recalls) the header of o.
func (s *streamServer) pcmSourceFor(ctx context.Context, id string, o fs.Object, format string) (media.PCMSource, error) {
	v := objectVersion(o)
	s.mu.Lock()
	p := s.pcm[id]
	s.mu.Unlock()
	if p != nil && p.version == v {
		return p.src, nil
	}
	src, err := openPCMSource(format, objectFetch(ctx, o), o.Size())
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

// openPCMSource reads the header of a file of the index's format, size
// bytes, through fetch, to decode it.
func openPCMSource(format string, fetch media.FetchFunc, size int64) (media.PCMSource, error) {
	if decodedFormat(format) == "ogg" {
		return media.OpenOggSource(fetch, size, media.MaxHeader)
	}
	return media.OpenFLACSource(fetch, size, media.MaxHeader, format == "oga")
}

// servePCM answers a request for <id>.wav, or <id>-<part>.wav for a
// part other than 0.
func (s *streamServer) servePCM(w http.ResponseWriter, r *http.Request, id string, part int, e objEntry, format string) {
	ctx := r.Context()
	if decodedFormat(format) == "" {
		http.Error(w, "only FLAC, Vorbis and Opus are served decoded", http.StatusNotFound)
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
			fs.Errorf(e.o, "stream track %d: %v", part, err)
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
	}
	for {
		o := s.following(id, e)
		src, err := s.pcmSourceFor(ctx, id, o, format)
		if err == nil {
			rate, _, total := src.PCMFormat()
			first, last := partSamples(rate, startFrame, endFrame, total)
			var l wavLayout
			l, lerr := newWAVLayout(src, first, last)
			if lerr != nil { // the file's own fault, wherever it is read from
				fs.Errorf(o, "stream decoded: %v", lerr)
				http.Error(w, lerr.Error(), http.StatusBadGateway)
				return
			}
			if err = s.writePCM(w, r, src, l, objectOpen(ctx, o), o.ModTime(ctx), o); err == nil {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		delete(s.pcm, id)
		s.mu.Unlock()
		if next, ok := s.failed(ctx, id, e); ok {
			e = next // a copy that doesn't decode: read the next source
			continue
		}
		fs.Errorf(o, "stream decoded: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
}

// writePCM answers the request from src, reading the audio with open,
// for a file last modified at modTime; errors are logged against o. It
// returns an error, having written nothing, if the audio can't be read.
func (s *streamServer) writePCM(w http.ResponseWriter, r *http.Request, src media.PCMSource, l wavLayout,
	open media.OpenFunc, modTime time.Time, o any) error {
	ctx := r.Context()
	start, end, partial, err := parseRange(r.Header.Get("Range"), l.size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", l.size))
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return nil
	}
	status := streamHeaders(w, "wav", start, end, l.size, partial, modTime)
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}

	// Find the first frame before answering, so a failure is an error.
	var frames media.PCMFrames
	from := max(start, wavHeaderLen) - wavHeaderLen
	sample := l.first + uint64(from/l.frameBytes)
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
			if errors.Is(err, errSourceLost) {
				// Past a start cache entry: cut short, as a plain
				// stream is when its source fails, not silent to the end.
				fs.Errorf(o, "stream decoded: after sample %d: %v", sample, err)
				panic(http.ErrAbortHandler)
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

// decodedFormat is how a file of the index's format is decoded: "flac"
// (native or in Ogg), "ogg" (Vorbis or Opus) or "" for one that isn't.
func decodedFormat(format string) string {
	switch format {
	case "flac", "oga":
		return "flac"
	case "vorbis", "opus":
		return "ogg"
	}
	return ""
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
