package media

import (
	"bytes"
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

// ExpandStart returns the bytes a start cache entry stands for: entry is
// a start header (FLACStartHeader's, or nothing for MP3) followed by the
// first bytes of a file's audio, and audioStart is where the file's audio
// starts. The header is grown to audioStart bytes with what players skip,
// FLAC PADDING blocks or for MP3 an ID3v2 tag holding only padding, so
// the result is the start of a file of the file's own length with its
// audio where it is in the file: from audioStart on, the file's own bytes.
func ExpandStart(format string, entry []byte, audioStart int64) ([]byte, error) {
	var h []byte
	last := -1
	switch format {
	case "flac":
		start, end, err := flacLastBlock(entry)
		if err != nil {
			return nil, err
		}
		h, last = entry[:end], start
	case "mp3":
	default:
		return nil, fmt.Errorf("no start entry for format %q", format)
	}
	out, err := padHeader(format, h, last, audioStart, int64(len(entry)-len(h)))
	if err != nil {
		return nil, err
	}
	return append(out, entry[len(h):]...), nil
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

// padHeader returns h grown to n bytes with padding, with room for extra
// bytes more. For FLAC, last is where h's last block starts.
func padHeader(format string, h []byte, last int, n, extra int64) ([]byte, error) {
	d := n - int64(len(h))
	if d < 0 {
		return nil, fmt.Errorf("a start header of %d bytes for audio at %d", len(h), n)
	}
	out := make([]byte, len(h), n+extra)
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
