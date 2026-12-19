package media

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/gen2brain/vorbis"
	"github.com/kazzmir/opus-go/opus"
)

// Vorbis and Opus in Ogg: lossy audio. A stream's first packet, its
// identification header, gives the channels and sample rate, the second
// its tags as Vorbis comments, and for Vorbis a third its codebooks; the
// audio starts on a new page, a block of samples a packet. A page's
// granule position counts the samples to the end of the last packet that
// ends on it: for Opus at 48 kHz, its only decoding rate, and counting
// the pre-skip, samples the decoder makes at the start that are dropped.
// Vorbis is decoded with github.com/gen2brain/vorbis (libvorbis in Go),
// Opus with github.com/kazzmir/opus-go (libopus, translated to Go).

// oggMaxPacket bounds an audio packet: Vorbis and Opus packets are a few
// kilobytes.
const oggMaxPacket = 1 << 20

// opusPreroll is how far before a seek's sample Opus decoding starts, so
// the decoder has settled by then: 240 ms. RFC 7845 asks for at least
// 80 ms, but a decoder's error then is still about -40 dB; it halves each
// 20 ms after.
const opusPreroll = 11520

// oggLossyHeader is what a Vorbis or Opus stream's header packets hold.
type oggLossyHeader struct {
	codec    string // "vorbis" or "opus"
	ident    []byte // the identification header
	setup    []byte // Vorbis's setup header, its codebooks; nil for Opus
	comment  []byte // the Vorbis comments; nil if over the header limit
	rate     int    // samples a second, as decoded
	channels int
	preSkip  int64   // Opus: samples to drop at the start
	gain     float32 // Opus: the output gain, as a factor
	// Opus's channel mapping: family 0 (mono or stereo, one stream) or
	// 1 (up to 8 channels in Vorbis order, in several streams).
	family, streams, coupled byte
	mapping                  []byte
}

// readOggLossyHeader reads the header packets of the Vorbis or Opus
// stream s, at its first page, leaving s at the first audio page.
func readOggLossyHeader(codec string, s *oggStream, max int) (*oggLossyHeader, error) {
	h := &oggLossyHeader{codec: codec, gain: 1}
	bad := func(what string) error { return fmt.Errorf("bad %s %s header: %w", codec, what, ErrNotOgg) }
	packet := func(max int, what, magic string) ([]byte, error) {
		p, err := s.packet(max)
		switch {
		case errors.Is(err, io.EOF):
			return nil, fmt.Errorf("file ends in the header packets: %w", ErrNotOgg)
		case err == nil && !bytes.HasPrefix(p, []byte(magic)):
			return nil, bad(what)
		}
		return p, err
	}
	vorbisCodec := codec == "vorbis"
	magic := "OpusHead"
	if vorbisCodec {
		magic = "\x01vorbis"
	}
	b, err := packet(1<<10, "identification", magic)
	if errors.Is(err, errBigPacket) {
		return nil, bad("identification")
	}
	if err != nil {
		return nil, err
	}
	h.ident = b
	if vorbisCodec {
		// Version 0, channels, rate, three bit rates, the two block
		// sizes and the framing bit.
		if len(b) != 30 || binary.LittleEndian.Uint32(b[7:]) != 0 || b[29]&1 == 0 {
			return nil, bad("identification")
		}
		h.channels, h.rate = int(b[11]), int(binary.LittleEndian.Uint32(b[12:]))
	} else {
		// Version (major 0), channels, pre-skip, the input's rate, the
		// output gain in 1/256 dB, the mapping family and, for a family
		// other than 0, the stream counts and the channel mapping.
		if len(b) < 19 || b[8]>>4 != 0 {
			return nil, bad("identification")
		}
		h.channels, h.rate, h.preSkip = int(b[9]), 48000, int64(binary.LittleEndian.Uint16(b[10:]))
		h.gain = float32(math.Pow(10, float64(int16(binary.LittleEndian.Uint16(b[16:])))/(20*256)))
		h.family = b[18]
		if h.family != 0 {
			if len(b) < 21+h.channels {
				return nil, bad("identification")
			}
			h.streams, h.coupled, h.mapping = b[19], b[20], b[21:21+h.channels]
		}
	}
	if h.channels == 0 || h.rate == 0 {
		return nil, bad("identification")
	}
	// More than 8 channels, or Opus's other mapping families, have no
	// WAVE channel order: such a file couldn't be played.
	if h.channels > len(vorbisToWAVE) || h.family > 1 {
		return nil, fmt.Errorf("%s with %d channels (mapping family %d): %w", codec, h.channels, h.family, ErrUnsupported)
	}
	magic = "OpusTags"
	if vorbisCodec {
		magic = "\x03vorbis"
	}
	switch c, err := packet(max, "comment", magic); {
	case errors.Is(err, errBigPacket): // a cover over the header limit: no tags
	case err != nil:
		return nil, err
	default:
		h.comment = c[len(magic):]
	}
	if vorbisCodec {
		if h.setup, err = packet(max, "setup", "\x05vorbis"); err != nil {
			if errors.Is(err, errBigPacket) {
				err = fmt.Errorf("Vorbis setup header over %d bytes: %w", max, ErrNotOgg)
			}
			return nil, err
		}
	}
	if s.page != nil && s.seg != len(s.page.segs) {
		return nil, fmt.Errorf("audio on the last header page: %w", ErrNotOgg)
	}
	return h, nil
}

// info is the stream's Info, less its length: the tags, and the pictures
// that METADATA_BLOCK_PICTURE comments hold (a FLAC PICTURE block in
// base64). A picture that doesn't decode is left out.
func (h *oggLossyHeader) info() (*Info, error) {
	info := &Info{Format: h.codec, SampleRate: h.rate, Channels: h.channels}
	if h.comment == nil {
		return info, nil
	}
	tags, err := parseVorbisComment(h.comment)
	if err != nil {
		return nil, err
	}
	for _, t := range tags {
		if t.Key != "METADATA_BLOCK_PICTURE" {
			info.Tags = append(info.Tags, t)
			continue
		}
		if b, err := base64.StdEncoding.DecodeString(t.Value); err == nil {
			if p, err := parseFLACPicture(b); err == nil {
				info.Pictures = append(info.Pictures, p)
			}
		}
	}
	repairTags(info.Tags)
	return info, nil
}

// parseOggLossy reads the Info of the Vorbis or Opus stream s; its
// length comes from the last page's position.
func parseOggLossy(fetch FetchFunc, size int64, codec string, s *oggStream, max int) (*Info, error) {
	h, err := readOggLossyHeader(codec, s, max)
	if err != nil {
		return nil, err
	}
	info, err := h.info()
	if err != nil {
		return nil, err
	}
	base, _ := oggBase(h, s) // a damaged first page: count from 0
	if n := oggLength(fetch, size, s.serial, uint64(base+h.preSkip)); n > 0 {
		info.DurationMS = int64(n) * 1000 / int64(h.rate)
	}
	return info, nil
}

// hashOggLossy returns the audio hash of the Vorbis or Opus stream s, at
// its first page. As for other lossy files (see AudioSpan), it hashes the
// audio as coded: "ogg", a zero byte, the codec's name and a zero byte,
// then the identification header, Vorbis's setup header and every audio
// packet, in order, each after its length (4 bytes, little-endian). The
// comment header, which holds the tags, is left out, and so are the
// pages, whose numbers and CRCs change when the tags take another page;
// the CRCs and numbers are checked.
func hashOggLossy(codec string, s *oggStream) ([]byte, error) {
	h, err := readOggLossyHeader(codec, s, MaxHeader)
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	sum.Write([]byte("ogg\x00" + codec + "\x00"))
	add := func(p []byte) {
		sum.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(p))))
		sum.Write(p)
	}
	add(h.ident)
	if h.setup != nil {
		add(h.setup)
	}
	n := 0
	for ; ; n++ {
		p, err := s.packet(oggMaxPacket)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s packet %d: %w", codec, n, err)
		}
		add(p)
	}
	if n == 0 {
		return nil, ErrNoAudio
	}
	if s.page == nil || s.page.flags&4 == 0 {
		return nil, fmt.Errorf("the %s stream ends without its last page: %w", codec, ErrNotOgg)
	}
	return sum.Sum(nil), nil
}

// oggBase is the granule position of the stream's start: 0, but in a
// stream cut from a longer one without renumbering its pages, the first
// position less the samples of the packets that end on that page. It
// decodes them from s, at the first audio page, which it leaves past them.
func oggBase(h *oggLossyHeader, s *oggStream) (int64, error) {
	d, err := newOggDecoder(h)
	if err != nil {
		return 0, err
	}
	defer d.close()
	var n int64
	for {
		p, err := s.packet(oggMaxPacket)
		if errors.Is(err, io.EOF) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		pcm, err := d.decode(p)
		if err != nil {
			return 0, fmt.Errorf("decode %s: %w (%w)", h.codec, err, ErrNotOgg)
		}
		n += int64(len(pcm) / h.channels)
		if g := s.page.granule; g >= 0 && !s.endsOnPage() {
			if s.page.flags&4 != 0 { // the last page: its samples may be cut short
				return 0, nil
			}
			return max(g-n, 0), nil
		}
	}
}

// OggSource is a Vorbis or Opus stream that can be decoded from any
// sample, for players that can't play it themselves (Apple's): the
// stream is served to them decoded, and a seek finds the page to decode
// from by bisecting the file on the pages' granule positions.
type OggSource struct {
	h          *oggLossyHeader
	serial     uint32
	audioStart int64 // where the first audio page starts
	size       int64
	base       int64  // the granule position of the stream's start (see oggBase)
	total      uint64 // samples, as decoded, after Opus's pre-skip
}

// OpenOggSource reads the header of an Ogg file's Vorbis or Opus stream
// through fetch. Its length comes from the last page.
func OpenOggSource(fetch FetchFunc, size, maxHeader int64) (*OggSource, error) {
	fr := &fetchReader{fetch: fetch, size: size}
	r := bufio.NewReaderSize(fr, oggMaxPage+1)
	codec, s, err := findOggStream(r)
	if err != nil {
		return nil, err
	}
	if codec != "vorbis" && codec != "opus" {
		return nil, fmt.Errorf("%s, not Vorbis or Opus: %w", codec, ErrNotOgg)
	}
	h, err := readOggLossyHeader(codec, s, int(maxHeader))
	if err != nil {
		return nil, err
	}
	h.comment = nil // not needed, and it can hold a big cover
	src := &OggSource{h: h, serial: s.serial, size: size, audioStart: s.at(fr)}
	if src.base, err = oggBase(h, s); err != nil {
		return nil, err
	}
	if src.total = oggLength(fetch, size, s.serial, uint64(src.base+h.preSkip)); src.total == 0 {
		return nil, fmt.Errorf("a %s stream of unknown length: %w", codec, ErrNotOgg)
	}
	return src, nil
}

// PCMFormat is the decoded stream's sample rate, channels and length.
func (s *OggSource) PCMFormat() (rate uint32, channels int, total uint64) {
	return uint32(s.h.rate), s.h.channels, s.total
}

// PCMLayout lays decoded Vorbis and Opus out as 24-bit WAVE PCM.
func (s *OggSource) PCMLayout() (width int, shift uint) { return 3, 0 }

// Seek returns frames starting at or before sample, read through open to
// the end of the file.
func (s *OggSource) Seek(open OpenFunc, sample uint64) (PCMFrames, error) {
	target := s.base + s.h.preSkip + int64(sample) // a granule position
	if s.h.codec == "opus" {
		target = max(target-opusPreroll, s.base)
	}
	lo, hi := s.audioStart, s.size
	loG, hiG := s.base, s.base+s.h.preSkip+int64(s.total)
	for probes := 0; target > s.base && hi-lo > seekSpan && probes < 32; probes++ {
		// As FLACSource.Seek: a guess by the bit rate between the
		// bounds, kept off the ends.
		frac := 0.5
		if hiG > loG {
			frac = float64(target-loG) / float64(hiG-loG)
		}
		frac = min(max(frac, 0.1), 0.9)
		mid := lo + int64(float64(hi-lo)*frac)
		g, ok := s.probe(open, mid)
		if !ok || g > target {
			hi, hiG = mid, max(g, loG)
		} else {
			lo, loG = mid, g
		}
	}
	f, err := s.framesAt(open, lo, s.size-lo, target, lo == s.audioStart)
	if err != nil {
		return nil, err // not a nil *oggFrames in a PCMFrames
	}
	return f, nil
}

// probe returns the granule position of the first anchor page (see
// anchorPage) at or after off.
func (s *OggSource) probe(open OpenFunc, off int64) (int64, bool) {
	rc, err := open(off, min(probeLen, s.size-off))
	if err != nil {
		return 0, false
	}
	defer func() { _ = rc.Close() }()
	br := bufio.NewReaderSize(rc, oggMaxPage+1)
	for {
		p, err := nextOggPage(br, s.serial)
		if err != nil {
			return 0, false
		}
		if anchorPage(p) {
			return p.granule, true
		}
	}
}

// framesAt opens the file at off for length bytes and starts decoding
// there, as oggFrames.start does.
func (s *OggSource) framesAt(open OpenFunc, off, length, target int64, atStart bool) (*oggFrames, error) {
	rc, err := open(off, length)
	if err != nil {
		return nil, err
	}
	f := &oggFrames{src: s, rc: rc, br: bufio.NewReaderSize(rc, oggMaxPage+1)}
	f.order = vorbisToWAVE[s.h.channels-1]
	f.samples = make([][]int64, s.h.channels)
	if err := f.start(target, atStart); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return f, nil
}

// vorbisToWAVE gives, for each channel count, the Vorbis channel (the
// order Opus uses too) that each WAVE channel takes.
var vorbisToWAVE = [][]int{{0}, {0, 1}, {0, 2, 1}, {0, 1, 2, 3}, {0, 2, 1, 3, 4},
	{0, 2, 1, 5, 3, 4}, {0, 2, 1, 6, 5, 3, 4}, {0, 2, 1, 7, 5, 6, 3, 4}}

// anchorPage reports whether decoding can start at p: it has a granule
// position, and the last packet that ends on it, which ends at that
// position, starts on it too.
func anchorPage(p *oggPage) bool {
	ends := 0
	for _, l := range p.segs {
		if l < 255 {
			ends++
		}
	}
	return p.granule >= 0 && (ends >= 2 || ends == 1 && p.flags&1 == 0)
}

// oggFrames decodes a Vorbis or Opus stream from a point in an OggSource.
type oggFrames struct {
	src     *OggSource
	rc      io.ReadCloser
	br      *bufio.Reader
	st      *oggStream
	d       oggDecoder
	pos     int64 // the granule position of the next sample decoded, less the base
	prime   bool  // the next packet only primes the decoder
	order   []int
	samples [][]int64
}

// start finds where to decode from in br, which is at a page boundary or
// any point in the stream's pages: the last anchor page whose granule
// position is target or less, before the first page past target (target
// -1: the first anchor page), or, if atStart and there is none, the start
// of the stream. Decoding starts with the last packet that ends on the
// anchor page, whose samples, which end at its position, are dropped: it
// gives Vorbis the window to overlap the next packet's with.
func (f *oggFrames) start(target int64, atStart bool) error {
	var p0 *oggPage
	var after []*oggPage // the pages read after p0
	var pending []*oggPage
	if f.st != nil {
		pending = f.st.back // read ahead before a Resync, not yet decoded
	}
	for {
		var p *oggPage
		if len(pending) > 0 {
			p, pending = pending[0], pending[1:]
		} else if p, _ = nextOggPage(f.br, f.src.serial); p == nil {
			break
		}
		if anchorPage(p) && (target < 0 || p.granule <= target) {
			p0, after = p, nil
			if target < 0 || p.flags&4 != 0 {
				break
			}
			continue
		}
		after = append(after, p)
		if target >= 0 && p.granule > target || p.flags&4 != 0 {
			break
		}
	}
	st := &oggStream{r: f.br, serial: f.src.serial, pastBOS: true, back: append(after, pending...)}
	switch {
	case p0 != nil:
		st.page, st.seq, st.seqOK, st.ended = p0, p0.seq, true, p0.flags&4 != 0
		// To the start of the last packet that ends on p0: after the
		// packet that ends before it, if one does.
		var ends []int
		for i, l := range p0.segs {
			if l < 255 {
				ends = append(ends, i)
			}
		}
		if len(ends) >= 2 {
			st.seg = ends[len(ends)-2] + 1
		}
		for _, l := range p0.segs[:st.seg] {
			st.off += int(l)
		}
		st.pos = st.off
		f.pos, f.prime = p0.granule-f.src.base, true
	case atStart && len(after) > 0:
		f.pos, f.prime = 0, false
	default:
		return ErrNoFrame
	}
	d, err := newOggDecoder(f.src.h)
	if err != nil {
		return err
	}
	if f.d != nil {
		f.d.close()
	}
	f.st, f.d = st, d
	return nil
}

// Next decodes the next packet that gives samples and returns its first
// sample's number and its length; Samples holds them.
func (f *oggFrames) Next() (first uint64, n int, err error) {
	h := f.src.h
	end := int64(f.src.total) + h.preSkip // the last page's position
	for {
		p, err := f.st.packet(oggMaxPacket)
		if err != nil {
			return 0, 0, err
		}
		pcm, err := f.d.decode(p)
		if err != nil {
			return 0, 0, fmt.Errorf("decode %s: %w", h.codec, err)
		}
		if f.prime {
			f.prime = false
			continue
		}
		at := f.pos
		k := int64(len(pcm) / h.channels)
		f.pos += k
		k = min(k, end-at) // the last packet's samples past the end are padding
		drop := max(h.preSkip-at, 0)
		if k <= drop {
			continue
		}
		for c, from := range f.order {
			out := f.samples[c][:0]
			for i := drop; i < k; i++ {
				v := math.Round(float64(pcm[int(i)*h.channels+from]*h.gain) * (1 << 23))
				out = append(out, int64(min(max(v, -1<<23), 1<<23-1)))
			}
			f.samples[c] = out
		}
		return uint64(at + drop - h.preSkip), int(k - drop), nil
	}
}

// Resync carries on after Next failed, from the next anchor page.
func (f *oggFrames) Resync() error { return f.start(-1, false) }

// Samples is the last packet's samples, by channel, in WAVE order.
func (f *oggFrames) Samples() [][]int64 { return f.samples }

func (f *oggFrames) Close() error {
	f.d.close()
	return f.rc.Close()
}

// oggDecoder decodes packets to interleaved samples, nominally in -1..1.
type oggDecoder interface {
	decode(packet []byte) ([]float32, error)
	close()
}

func newOggDecoder(h *oggLossyHeader) (oggDecoder, error) {
	if h.codec == "vorbis" {
		v := &vorbisDecoder{}
		if err := v.guard(func() error {
			var err error
			// The tags aren't needed: an empty comment header.
			v.d, err = vorbis.NewDecoder(h.ident, []byte("\x03vorbis\x00\x00\x00\x00\x00\x00\x00\x00\x01"), h.setup)
			return err
		}); err != nil {
			return nil, fmt.Errorf("Vorbis headers: %v: %w", err, ErrNotOgg)
		}
		return v, nil
	}
	var d *opus.Decoder
	var err error
	if h.family == 0 {
		d, err = opus.NewDecoder(h.rate, h.channels)
	} else {
		d, err = opus.NewMultistreamDecoder(h.rate, h.channels, int(h.streams), int(h.coupled), h.mapping)
	}
	if err != nil {
		return nil, fmt.Errorf("%v: %w", err, ErrNotOgg)
	}
	return &opusDecoder{d: d, buf: make([]float32, 5760*h.channels)}, nil
}

type vorbisDecoder struct {
	d   *vorbis.Decoder
	buf []float32
}

// guard runs f, turning a panic in the decoder, which a damaged packet
// can cause, into an error.
func (v *vorbisDecoder) guard(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("vorbis: %v", r)
		}
	}()
	return f()
}

func (v *vorbisDecoder) decode(p []byte) (pcm []float32, err error) {
	err = v.guard(func() error {
		var err error
		v.buf, err = v.d.Decode(v.buf[:0], p)
		pcm = v.buf
		return err
	})
	return pcm, err
}

func (v *vorbisDecoder) close() {}

type opusDecoder struct {
	d   *opus.Decoder
	buf []float32 // 120 ms, the longest packet
}

func (o *opusDecoder) decode(p []byte) ([]float32, error) {
	n, err := o.d.DecodeF32(p, o.buf, len(o.buf)/o.d.Channels(), false)
	return o.buf[:n*o.d.Channels()], err
}

func (o *opusDecoder) close() { _ = o.d.Close() }
