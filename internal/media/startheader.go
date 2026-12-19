package media

import (
	"bytes"
	"errors"
	"fmt"
)

// The start cache (internal/core/startcache.go) keeps the first seconds
// of a track's audio with as little of its header as a player needs, so
// that a retagged file keeps its entry. These build that header and, when
// the entry is played, stand it in for the file's own header at the
// file's own length.

const (
	flacSeekTable = 3
	flacPadding   = 1
	// maxFLACBlock is the most a FLAC metadata block can hold.
	maxFLACBlock = 1<<24 - 1
)

// FLACStartHeader returns what a start cache entry keeps of a FLAC file's
// header, which is the bytes FLACHeader returned (complete): the "fLaC"
// marker, STREAMINFO and any SEEKTABLE, without ID3v2 tags, Vorbis
// comments, pictures or padding.
func FLACStartHeader(header []byte) ([]byte, error) {
	pos := id3v2Prefix(header)
	if len(header) < pos+4 || !bytes.Equal(header[pos:pos+4], []byte("fLaC")) {
		return nil, ErrNotFLAC
	}
	pos += 4
	out := []byte("fLaC")
	last := -1 // where the last block kept starts in out
	for range maxBlocks {
		if pos+4 > len(header) {
			return nil, fmt.Errorf("FLAC header cut short: %w", ErrNotFLAC)
		}
		end := pos + 4 + (int(header[pos+1])<<16 | int(header[pos+2])<<8 | int(header[pos+3]))
		if end > len(header) {
			return nil, fmt.Errorf("FLAC header cut short: %w", ErrNotFLAC)
		}
		if typ := header[pos] & 0x7f; typ == flacStreamInfo || typ == flacSeekTable {
			last = len(out)
			out = append(out, header[pos:end]...)
			out[last] &^= 0x80
		}
		isLast := header[pos]&0x80 != 0
		pos = end
		if isLast {
			if last < 0 || out[4]&0x7f != flacStreamInfo {
				return nil, fmt.Errorf("no STREAMINFO block first: %w", ErrNotFLAC)
			}
			out[last] |= 0x80
			return out, nil
		}
	}
	return nil, fmt.Errorf("more than %d FLAC metadata blocks: %w", maxBlocks, ErrNotFLAC)
}

// StartHead lays out h, the start header a start cache entry keeps, as
// the pieces of the file it stands in for, at the file's own offsets,
// audioStart being where the file's audio starts: the bytes before the
// audio, less the tags, and for an MP4 file whose "moov" box follows its
// audio, that box too. So with the file's own audio bytes the pieces make
// the file at its own length, with every byte the player reads where it
// is. For FLAC, h is FLACStartHeader's, grown with PADDING blocks; for
// MP3 it is empty, and the pieces an ID3v2 tag holding only padding; for
// MP4 and CAF, see MP4StartHeader. Ogg entries hold the file's own bytes:
// h and audioStart are empty.
func StartHead(format string, h []byte, audioStart int64) ([]Piece, error) {
	var b []byte
	var err error
	switch format {
	case "flac":
		start, end, ferr := flacLastBlock(h)
		if ferr != nil {
			return nil, ferr
		}
		if end != len(h) {
			return nil, fmt.Errorf("start header with %d bytes past its last block: %w", len(h)-end, ErrNotFLAC)
		}
		b, err = padHeader(format, h, start, audioStart)
	case "mp3":
		if len(h) != 0 {
			return nil, errors.New("an MP3 start header holds nothing")
		}
		b, err = padHeader(format, h, -1, audioStart)
	case "m4a":
		return mp4StartPieces(h, audioStart)
	case "caf":
		return cafStartPieces(h, audioStart)
	default:
		if len(h) != 0 || audioStart != 0 {
			return nil, fmt.Errorf("no start header for format %q", format)
		}
		return nil, nil
	}
	if err != nil || len(b) == 0 {
		return nil, err
	}
	return []Piece{{0, b}}, nil
}

// flacLastBlock returns where the last metadata block of the FLAC header
// that b starts with starts and ends.
func flacLastBlock(b []byte) (start, end int, err error) {
	if len(b) < 4 || !bytes.Equal(b[:4], []byte("fLaC")) {
		return 0, 0, fmt.Errorf("start entry: %w", ErrNotFLAC)
	}
	for pos := 4; pos+4 <= len(b); {
		next := pos + 4 + (int(b[pos+1])<<16 | int(b[pos+2])<<8 | int(b[pos+3]))
		if next > len(b) {
			break
		}
		if b[pos]&0x80 != 0 {
			return pos, next, nil
		}
		pos = next
	}
	return 0, 0, fmt.Errorf("start entry cut short: %w", ErrNotFLAC)
}

// padHeader returns h grown to n bytes with padding. For FLAC, last is
// where h's last block starts.
func padHeader(format string, h []byte, last int, n int64) ([]byte, error) {
	d := n - int64(len(h))
	if d < 0 {
		return nil, fmt.Errorf("a start header of %d bytes for audio at %d", len(h), n)
	}
	out := make([]byte, len(h), n)
	copy(out, h)
	if d == 0 {
		return out, nil
	}
	switch format {
	case "flac":
		if d < 4 {
			return nil, fmt.Errorf("no room for %d bytes of FLAC padding", d)
		}
		out[last] &^= 0x80 // no longer the last block
		for d > 0 {
			k := min(d, 4+maxFLACBlock)
			if r := d - k; r > 0 && r < 4 {
				k -= 4 // leave room for the next block's own header
			}
			d -= k
			typ := byte(flacPadding)
			if d == 0 {
				typ |= 0x80
			}
			body := k - 4
			out = append(out, typ, byte(body>>16), byte(body>>8), byte(body))
			out = append(out, make([]byte, body)...)
		}
		return out, nil
	default: // mp3
		if d < 10 || d-10 >= 1<<28 {
			return nil, fmt.Errorf("no ID3v2 padding of %d bytes", d)
		}
		s := d - 10
		out = append(out, 'I', 'D', '3', 4, 0, 0,
			byte(s>>21&0x7f), byte(s>>14&0x7f), byte(s>>7&0x7f), byte(s&0x7f))
		return append(out, make([]byte, s)...), nil
	}
}
