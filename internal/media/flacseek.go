package media

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
)

// Decoding a FLAC stream, native or in Ogg, from any point, for players
// that can't play it themselves (FLAC in Ogg, and 32-bit FLAC, on Apple's
// platforms): the stream is served to them decoded, and a seek finds the
// frame that holds a sample by bisecting the file on the sample numbers
// that frame headers carry.

// PCMSource is a stream that can be decoded from any sample, for the
// core's WAVE stream: a FLACSource or an OggSource.
type PCMSource interface {
	PCMFormat() (rate uint32, channels int, total uint64)
	PCMLayout() (width int, shift uint)
	Seek(open OpenFunc, sample uint64) (PCMFrames, error)
}

// PCMFrames decodes a PCMSource from a point, a frame or packet at a time.
type PCMFrames interface {
	// Next decodes the next frame and returns its first sample's number
	// and its length; Samples holds it, by channel, in WAVE order.
	Next() (first uint64, n int, err error)
	// Resync carries on after Next failed, from the next frame found.
	Resync() error
	Samples() [][]int64
	Close() error
}

// FLACSource is a FLAC stream that can be decoded from any sample.
type FLACSource struct {
	Info  StreamInfo
	Total uint64 // samples in the stream
	ogg   bool
	// serial is the Ogg stream's.
	serial uint32
	// audioStart is where the first frame (or audio page) starts.
	audioStart, size int64
	// base is the first frame's number for its first sample: not 0 in a
	// stream cut from a longer one without renumbering its frames.
	base      uint64
	baseKnown bool
}

// ErrNoFrame is returned when no frame starts in the part of the file
// searched.
var ErrNoFrame = errors.New("no FLAC frame found")

// OpenFLACSource reads a FLAC file's header through fetch: a native FLAC
// file, or FLAC in Ogg if ogg is set. Its length must be known, from
// STREAMINFO or (in Ogg) the last page.
func OpenFLACSource(fetch FetchFunc, size, maxHeader int64, ogg bool) (*FLACSource, error) {
	s := &FLACSource{ogg: ogg, size: size}
	if ogg {
		h, start, err := fetchOggFLACHeader(fetch, size, maxHeader)
		if err != nil {
			return nil, err
		}
		s.Info, s.serial, s.audioStart = h.Info, h.Serial, start
		s.base = firstFrameNumber(fetch, start, size, h.Info, true, h.Serial)
		s.Total = h.Info.TotalSamples
		if s.Total == 0 {
			s.Total = oggLength(fetch, size, h.Serial, s.base)
		}
	} else {
		header, complete, err := FLACHeader(fetch, size, maxHeader)
		if err != nil {
			return nil, err
		}
		if !complete {
			return nil, fmt.Errorf("FLAC metadata over %d bytes: %w", maxHeader, ErrNotFLAC)
		}
		d, err := NewFLACDecoder(bytes.NewReader(header))
		if err != nil {
			return nil, err
		}
		s.Info, s.Total, s.audioStart = d.Info, d.Info.TotalSamples, int64(len(header))
		s.base = firstFrameNumber(fetch, s.audioStart, size, d.Info, false, 0)
	}
	if s.Total == 0 {
		return nil, fmt.Errorf("a FLAC stream of unknown length: %w", ErrNotFLAC)
	}
	s.baseKnown = true
	return s, nil
}

// firstFrameNumber reads the number of the frame header exactly at off,
// the stream's first sample: 0, unless the stream was cut from a longer
// one without renumbering. A damaged header there gives 0, the usual.
func firstFrameNumber(fetch FetchFunc, off, size int64, info StreamInfo, ogg bool, serial uint32) uint64 {
	n := int64(16)
	if ogg {
		n = oggMaxPage
	}
	b, err := fetch(off, min(n, size-off))
	if err != nil {
		return 0
	}
	if ogg {
		p, _, err := parseOggPage(b)
		if err != nil || p.serial != serial || p.flags&1 != 0 {
			return 0
		}
		b = p.body
	}
	probe := &FLACDecoder{Info: info, br: newBitReader(bytes.NewReader(b[:min(len(b), 16)]))}
	if probe.checkHeader() != nil {
		return 0
	}
	return probe.First
}

// FLACFrames decodes frames from a point in a FLACSource.
type FLACFrames struct {
	d    *FLACDecoder
	src  *FLACSource
	br   *bufio.Reader
	st   *oggStream // in Ogg
	base uint64     // FLACSource.base
	rc   io.ReadCloser
	next uint64 // the next frame's first sample
	seen bool
}

// Next decodes the next frame and returns its first sample's number and
// its length; Samples holds it.
func (f *FLACFrames) Next() (first uint64, n int, err error) {
	n, err = f.d.Next()
	if err != nil {
		return 0, 0, err
	}
	if !f.seen { // later frames follow on, whatever their headers say
		if f.d.First < f.base {
			return 0, 0, fmt.Errorf("frame numbered before the stream's first: %w", ErrFLACFrame)
		}
		f.next, f.seen = f.d.First-f.base, true
	}
	first = f.next
	f.next += uint64(n)
	return first, n, nil
}

// Resync carries on after a frame Next failed to decode, from the next
// frame found: the frame numbers then say where it is.
func (f *FLACFrames) Resync() error {
	if f.st != nil {
		// From the next page whose CRC checks, as a new run of pages: a
		// page lost or damaged leaves a gap, not an end.
		d, err := f.src.oggFrames(f.br)
		if err != nil {
			return err
		}
		f.d, f.st = d, d.br.r.(*oggStream)
	} else {
		d, err := f.src.nativeFrames(f.br)
		if err != nil {
			return err
		}
		f.d = d
	}
	f.seen = false
	return nil
}

// Samples is the last frame's samples, by channel.
func (f *FLACFrames) Samples() [][]int64 { return f.d.Samples }

func (f *FLACFrames) Close() error { return f.rc.Close() }

// framesAt opens the file at off for length bytes and finds the first
// frame that starts there or after.
func (s *FLACSource) framesAt(open OpenFunc, off, length int64) (*FLACFrames, error) {
	rc, err := open(off, length)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(rc, oggMaxPage+1)
	var d *FLACDecoder
	if s.ogg {
		d, err = s.oggFrames(br)
	} else {
		d, err = s.nativeFrames(br)
	}
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	f := &FLACFrames{d: d, rc: rc, src: s, br: br, base: s.base}
	if s.ogg {
		f.st = d.br.r.(*oggStream)
	}
	return f, nil
}

// nativeFrames finds a frame in a native FLAC stream: a sync code and a
// header whose CRC-8 checks and that fits the stream.
func (s *FLACSource) nativeFrames(br *bufio.Reader) (*FLACDecoder, error) {
	for {
		c, err := br.ReadByte()
		if err != nil {
			return nil, ErrNoFrame
		}
		if c != 0xff {
			continue
		}
		_ = br.UnreadByte() // right after ReadByte, so it can't fail
		p, _ := br.Peek(16)
		probe := &FLACDecoder{Info: s.Info, br: newBitReader(bytes.NewReader(p))}
		// A plausible sample number makes a false sync code all but
		// impossible, past the CRC-8.
		if probe.checkHeader() == nil && (!s.baseKnown || probe.First >= s.base && probe.First-s.base < s.Total) {
			return newFLACFrameDecoder(s.Info, br), nil
		}
		_, _ = br.Discard(1)
	}
}

// checkHeader reads a frame's sync code and header.
func (d *FLACDecoder) checkHeader() error {
	br := d.br
	br.crc, br.crc8, br.crc16 = true, 0, 0
	if v, err := br.bits(15); err != nil || v != 0x7ffc {
		return ErrNoFrame
	}
	_, _, _, err := d.header()
	return err
}

// oggFrames finds a page of the FLAC stream whose CRC checks, and the
// first packet, a frame, that starts on it or after.
func (s *FLACSource) oggFrames(br *bufio.Reader) (*FLACDecoder, error) {
	p, err := nextOggPage(br, s.serial)
	if err != nil {
		return nil, err
	}
	st := &oggStream{r: br, serial: s.serial, seq: p.seq, seqOK: true, page: p, ended: p.flags&4 != 0, pastBOS: true}
	for !st.skipContinued() { // pages within one long frame
		if err := st.next(); err != nil {
			return nil, ErrNoFrame
		}
	}
	return newFLACFrameDecoder(s.Info, st), nil
}

// nextOggPage finds the next page of the stream serial in br whose CRC
// checks, from any point.
func nextOggPage(br *bufio.Reader, serial uint32) (*oggPage, error) {
	for {
		c, err := br.ReadByte()
		if err != nil {
			return nil, ErrNoFrame
		}
		if c != 'O' {
			continue
		}
		_ = br.UnreadByte()
		h, _ := br.Peek(27)
		if len(h) < 27 || string(h[:4]) != "OggS" {
			_, _ = br.Discard(1)
			continue
		}
		n := 27 + int(h[26])
		b, _ := br.Peek(n)
		if len(b) == n {
			for _, l := range b[27:] {
				n += int(l)
			}
			b, _ = br.Peek(n)
		}
		p, _, err := parseOggPage(b)
		if err != nil || p.serial != serial {
			_, _ = br.Discard(1)
			continue
		}
		p.segs, p.body = bytes.Clone(p.segs), bytes.Clone(p.body)
		_, _ = br.Discard(n)
		return p, nil
	}
}

// seekSpan is how close Seek's bisection comes before decoding on.
var seekSpan int64 = 256 << 10

// probeLen is how far past a probe point a frame is looked for. The
// read stops as soon as one is found, so it costs little to be long.
const probeLen = 4 << 20

// Seek returns frames starting at or before the frame that holds sample,
// read through open to the end of the file.
func (s *FLACSource) Seek(open OpenFunc, sample uint64) (PCMFrames, error) {
	lo, hi := s.audioStart, s.size
	loS, hiS := uint64(0), s.Total
	for probes := 0; sample > 0 && hi-lo > seekSpan && probes < 32; probes++ {
		// Guess by the bit rate between the bounds, kept off the ends
		// so the bracket shrinks however wrong the guess is.
		frac := 0.5
		if hiS > loS {
			frac = float64(sample-loS) / float64(hiS-loS)
		}
		frac = min(max(frac, 0.1), 0.9)
		mid := lo + int64(float64(hi-lo)*frac)
		first, ok := s.probe(open, mid)
		switch {
		case !ok || first > sample:
			hi, hiS = mid, max(first, loS)
		case first+uint64(s.Info.MaxBlock) > sample:
			lo, loS = mid, first // the frame holds it, or the next
			hi = lo
		default:
			lo, loS = mid, first
		}
	}
	f, err := s.framesAt(open, lo, s.size-lo)
	if err != nil {
		return nil, err // not a nil *FLACFrames in a PCMFrames
	}
	return f, nil
}

// probe returns the first sample of the first frame at or after off.
func (s *FLACSource) probe(open OpenFunc, off int64) (uint64, bool) {
	f, err := s.framesAt(open, off, min(probeLen, s.size-off))
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	first, _, err := f.Next()
	return first, err == nil
}

// PCMFormat is the stream's sample rate, channels and length.
func (s *FLACSource) PCMFormat() (rate uint32, channels int, total uint64) {
	return s.Info.SampleRate, int(s.Info.Channels), s.Total
}

// PCMLayout is how decoded FLAC is laid out as WAVE PCM: whole bytes of
// at least 16 bits (8-bit WAVE is unsigned), samples shifted up to fill
// them.
func (s *FLACSource) PCMLayout() (width int, shift uint) {
	width = max(2, (int(s.Info.BitsPerSample)+7)/8)
	return width, uint(width*8) - uint(s.Info.BitsPerSample)
}

// AppendPCM appends samples [from, to) of each channel, interleaved,
// little-endian, width bytes each, shifted up by shift bits.
func AppendPCM(dst []byte, chans [][]int64, from, to, width int, shift uint) []byte {
	for i := from; i < to; i++ {
		for _, c := range chans {
			v := c[i] << shift
			for b := range width {
				dst = append(dst, byte(v>>(8*b)))
			}
		}
	}
	return dst
}
