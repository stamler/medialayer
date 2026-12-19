package media

import (
	"encoding/binary"
	"fmt"
)

// Start headers for MP4 and CAF files, as FLACStartHeader is for FLAC: a
// file's own boxes (MP4) or chunks (CAF), less its pictures (MP4) or tags
// (CAF). In the header, a
// "free" box or chunk keeps its size but not its body, and the audio's box
// ("mdat") or chunk ("data") ends at its own header: StartHead lays them
// out again at the file's own offsets, the free bodies zeros, so the
// player finds every byte where the sample table says it is.

// Piece is bytes of a file at an offset.
type Piece struct {
	Off int64
	B   []byte
}

// End is the offset just past the piece.
func (p Piece) End() int64 { return p.Off + int64(len(p.B)) }

// maxKept bounds a top-level box or chunk kept as it is, other than the
// "moov" box.
const maxKept = 1 << 20

// maxHead bounds the bytes an MP4 or CAF start header is laid out as,
// other than the audio: what a request for the entry allocates.
const maxHead = maxMoov + maxKept

func boxHeader(typ string, n int64) []byte {
	if n < 1<<32 {
		return append(binary.BigEndian.AppendUint32(nil, uint32(n)), typ...)
	}
	b := append(binary.BigEndian.AppendUint32(nil, 1), typ...)
	return binary.BigEndian.AppendUint64(b, uint64(n))
}

// MP4StartHeader returns an MP4 file's start header, read through fetch,
// and where its audio, the "mdat" box's body, starts and ends.
func MP4StartHeader(fetch FetchFunc, size int64) (h []byte, audioStart, audioEnd int64, err error) {
	audioStart = -1
	for pos := int64(0); pos < size; {
		b, err := fetch(pos, min(16, size-pos))
		if err != nil {
			return nil, 0, 0, err
		}
		if len(b) < 8 {
			return nil, 0, 0, ErrNotMP4
		}
		n, hdr, typ := int64(binary.BigEndian.Uint32(b)), int64(8), string(b[4:8])
		switch n {
		case 0:
			n = size - pos
		case 1:
			if len(b) < 16 {
				return nil, 0, 0, ErrNotMP4
			}
			n, hdr = int64(binary.BigEndian.Uint64(b[8:])), 16
		}
		if n < hdr || n > size-pos || pos == 0 && typ != "ftyp" {
			return nil, 0, 0, fmt.Errorf("box %q at %d: %w", typ, pos, ErrNotMP4)
		}
		switch {
		case typ == "mdat":
			if audioStart >= 0 {
				return nil, 0, 0, fmt.Errorf("two mdat boxes: %w", ErrUnsupported)
			}
			h = append(h, b[:hdr]...)
			audioStart, audioEnd = pos+hdr, pos+n
		case typ == "moov":
			if n-hdr > maxMoov {
				return nil, 0, 0, fmt.Errorf("moov of %d bytes: %w", n, ErrNotMP4)
			}
			body, err := fetch(pos+hdr, n-hdr)
			if err != nil {
				return nil, 0, 0, err
			}
			if int64(len(body)) < n-hdr {
				return nil, 0, 0, fmt.Errorf("short read of moov: %w", ErrNotMP4)
			}
			kept := withoutPictures(body)
			moov := append(boxHeader("moov", int64(8+len(kept))), kept...)
			if gap := n - int64(len(moov)); gap == 0 || gap >= 8 {
				h = append(h, moov...)
				if gap > 0 {
					h = append(h, boxHeader("free", gap)...)
				}
			} else { // no room for a free box: kept as it is, tags and all
				h = append(append(h, b[:hdr]...), body...)
			}
		case typ == "ftyp":
			if n > maxKept {
				return nil, 0, 0, fmt.Errorf("ftyp of %d bytes: %w", n, ErrNotMP4)
			}
			k, err := fetch(pos, n)
			if err != nil {
				return nil, 0, 0, err
			}
			if int64(len(k)) < n {
				return nil, 0, 0, fmt.Errorf("short read of %q: %w", typ, ErrNotMP4)
			}
			h = append(h, k...)
		default: // tags, padding and anything else players needn't read
			h = append(h, boxHeader("free", n)...)
		}
		pos += n
	}
	if audioStart < 0 {
		return nil, 0, 0, fmt.Errorf("no mdat box: %w", ErrNotMP4)
	}
	return h, audioStart, audioEnd, nil
}

// withoutPictures returns the boxes b holds, less the pictures ("covr")
// among the tags (moov/udta/meta/ilst), which the player doesn't read:
// the text tags stay, as they hold AAC's gapless details (iTunSMPB).
// Boxes it can't split are kept as they are.
func withoutPictures(b []byte) []byte {
	var out []byte
	n := 0
	for _, c := range boxes(b) {
		n += len(c.raw)
		switch c.typ {
		case "covr":
		case "udta", "ilst":
			inner := withoutPictures(c.body)
			out = append(append(out, boxHeader(c.typ, int64(8+len(inner)))...), inner...)
		case "meta":
			var full []byte // version and flags, but not in QuickTime files
			body := c.body
			if len(body) >= 12 && string(body[4:8]) != "hdlr" {
				full, body = body[:4], body[4:]
			}
			inner := append(append([]byte(nil), full...), withoutPictures(body)...)
			out = append(append(out, boxHeader(c.typ, int64(8+len(inner)))...), inner...)
		default:
			out = append(out, c.raw...)
		}
	}
	if n != len(b) {
		return b
	}
	return out
}

// CAFStartHeader returns a CAF file's start header, read through fetch,
// and where its audio, the "data" chunk's packets, starts and ends.
func CAFStartHeader(fetch FetchFunc, size int64) (h []byte, audioStart, audioEnd int64, err error) {
	if size < 8 {
		return nil, 0, 0, ErrNotCAF
	}
	b, err := fetch(0, 8)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(b) < 8 || string(b[:4]) != "caff" {
		return nil, 0, 0, ErrNotCAF
	}
	h = append(h, b[:8]...)
	audioStart = -1
	for pos, chunks := int64(8), 0; pos < size; chunks++ {
		if chunks > 1000 || pos+12 > size {
			return nil, 0, 0, fmt.Errorf("chunks: %w", ErrNotCAF)
		}
		b, err := fetch(pos, min(16, size-pos))
		if err != nil {
			return nil, 0, 0, err
		}
		if len(b) < 12 {
			return nil, 0, 0, ErrNotCAF
		}
		typ, n := string(b[:4]), int64(binary.BigEndian.Uint64(b[4:]))
		body := pos + 12
		if n == -1 && typ == "data" {
			n = size - body
		}
		if n < 0 || n > size-body {
			return nil, 0, 0, fmt.Errorf("chunk %q runs past the end of the file: %w", typ, ErrNotCAF)
		}
		switch typ {
		case "data":
			if n < 4 || len(b) < 16 || audioStart >= 0 {
				return nil, 0, 0, fmt.Errorf("data chunk: %w", ErrNotCAF)
			}
			h = append(h, b[:16]...) // with the edit count
			audioStart, audioEnd = body+4, body+n
		case "info", "free", "uuid":
			if n > maxMoov {
				return nil, 0, 0, fmt.Errorf("%q chunk of %d bytes: %w", typ, n, ErrNotCAF)
			}
			h = append(h, "free"...)
			h = binary.BigEndian.AppendUint64(h, uint64(n))
		default: // desc, kuki, pakt, chan ...: what the player reads
			if n > maxMoov {
				return nil, 0, 0, fmt.Errorf("%q chunk of %d bytes: %w", typ, n, ErrNotCAF)
			}
			k, err := fetch(pos, 12+n)
			if err != nil {
				return nil, 0, 0, err
			}
			if int64(len(k)) < 12+n {
				return nil, 0, 0, fmt.Errorf("short read of %q: %w", typ, ErrNotCAF)
			}
			h = append(h, k...)
		}
		pos = body + n
	}
	if audioStart < 0 {
		return nil, 0, 0, fmt.Errorf("no data chunk: %w", ErrNotCAF)
	}
	return h, audioStart, audioEnd, nil
}

// mp4StartPieces lays out an MP4 start header: the bytes before the
// audio, and those after it, if any.
func mp4StartPieces(h []byte, audioStart int64) ([]Piece, error) {
	var pieces []Piece
	var cur []byte
	var pos, laid int64
	for len(h) > 0 {
		if len(h) < 8 {
			return nil, ErrNotMP4
		}
		n, hdr, typ := int64(binary.BigEndian.Uint32(h)), int64(8), string(h[4:8])
		if n == 1 {
			if len(h) < 16 {
				return nil, ErrNotMP4
			}
			n, hdr = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		switch {
		case typ == "mdat" && n == 0: // to the end of the file
			if pos+hdr != audioStart || len(h) != int(hdr) {
				return nil, fmt.Errorf("mdat at %d, audio at %d: %w", pos, audioStart, ErrNotMP4)
			}
			return []Piece{{pos - int64(len(cur)), append(cur, h...)}}, nil
		case typ == "mdat":
			if pos+hdr != audioStart {
				return nil, fmt.Errorf("mdat at %d, audio at %d: %w", pos, audioStart, ErrNotMP4)
			}
			pieces = append(pieces, Piece{pos - int64(len(cur)), append(cur, h[:hdr]...)})
			cur, pos, h = nil, pos+n, h[hdr:]
			continue
		case typ == "free":
			if n < hdr || n > maxHead {
				return nil, ErrNotMP4
			}
			cur = append(append(cur, h[:hdr]...), make([]byte, n-hdr)...)
			h = h[hdr:]
		default:
			if n < hdr || n > int64(len(h)) {
				return nil, ErrNotMP4
			}
			cur, h = append(cur, h[:n]...), h[n:]
		}
		pos += n
		if laid += n; laid > maxHead {
			return nil, fmt.Errorf("start header of over %d bytes: %w", maxHead, ErrNotMP4)
		}
	}
	if len(cur) > 0 {
		pieces = append(pieces, Piece{pos - int64(len(cur)), cur})
	}
	if len(pieces) == 0 || pieces[0].Off != 0 || pieces[0].End() != audioStart {
		return nil, fmt.Errorf("start header doesn't lead to the audio: %w", ErrNotMP4)
	}
	return pieces, nil
}

// cafStartPieces lays out a CAF start header: the bytes before the
// audio, and those after it, if any.
func cafStartPieces(h []byte, audioStart int64) ([]Piece, error) {
	if len(h) < 8 || string(h[:4]) != "caff" {
		return nil, ErrNotCAF
	}
	var pieces []Piece
	cur := append([]byte(nil), h[:8]...)
	pos, laid := int64(8), int64(8)
	for h = h[8:]; len(h) > 0; {
		if len(h) < 12 {
			return nil, ErrNotCAF
		}
		typ, n := string(h[:4]), int64(binary.BigEndian.Uint64(h[4:]))
		switch {
		case typ == "data":
			if len(h) < 16 || pos+16 != audioStart || n == -1 && len(h) != 16 {
				return nil, fmt.Errorf("data chunk doesn't lead to the audio: %w", ErrNotCAF)
			}
			pieces = append(pieces, Piece{pos - int64(len(cur)), append(cur, h[:16]...)})
			if n == -1 { // to the end of the file
				return pieces, nil
			}
			cur, pos, h = nil, pos+12+n, h[16:]
			continue
		case typ == "free":
			if n < 0 || n > maxHead {
				return nil, ErrNotCAF
			}
			cur = append(append(cur, h[:12]...), make([]byte, n)...)
			h = h[12:]
		default:
			if n < 0 || n > int64(len(h)-12) {
				return nil, ErrNotCAF
			}
			cur, h = append(cur, h[:12+n]...), h[12+n:]
		}
		pos += 12 + n
		if laid += 12 + n; laid > maxHead {
			return nil, fmt.Errorf("start header of over %d bytes: %w", maxHead, ErrNotCAF)
		}
	}
	if len(cur) > 0 {
		pieces = append(pieces, Piece{pos - int64(len(cur)), cur})
	}
	if len(pieces) == 0 || pieces[0].Off != 0 || pieces[0].End() != audioStart {
		return nil, fmt.Errorf("start header doesn't lead to the audio: %w", ErrNotCAF)
	}
	return pieces, nil
}
