package media

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// ParserVersion names what the parsers return for a file. The host
// helper's rows (core's host.go) are used by a device only when its
// parser version is the device's, so any change to the tags, the
// audio properties or the pictures a file gives bumps it.
const ParserVersion = "3"

// Info is what MediaLayer indexes about one audio file.
type Info struct {
	Format     string // "flac", "mp3", "m4a", "caf", or in Ogg "oga" (FLAC), "vorbis" or "opus"
	DurationMS int64  // 0 if unknown
	SampleRate int    // 0 if unknown
	BitDepth   int    // 0 if unknown or not meaningful (lossy formats)
	Channels   int    // 0 if unknown
	Tags       []Tag
	Pictures   []Picture
}

// ErrUnsupported is wrapped by the errors for a file in a container
// MediaLayer reads (MP4, CAF, Ogg) whose audio is in a codec it doesn't,
// or that holds no audio at all: not a track, rather than a damaged one.
var ErrUnsupported = errors.New("no audio in a codec MediaLayer reads")

// MaxHeader bounds the FLAC header read, against files with huge
// embedded pictures. A cut header still gives tags and STREAMINFO.
const MaxHeader = 16 << 20

// FormatOf is the format MediaLayer reads a file as, by its name's
// extension, or "" for a file it doesn't read.
func FormatOf(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".flac":
		return "flac"
	case ".mp3":
		return "mp3"
	case ".m4a", ".mp4", ".m4b":
		return "m4a" // ALAC or AAC in MP4
	case ".caf":
		return "caf" // ALAC in Apple's Core Audio Format
	case ".oga", ".ogg", ".opus":
		return "oga" // FLAC, Vorbis or Opus in Ogg: ReadInfo's Format names which
	}
	return ""
}

// ReadInfo reads the header of the file name, of size bytes, with fetch.
func ReadInfo(fetch FetchFunc, name string, size int64) (*Info, error) {
	switch FormatOf(name) {
	case "flac":
		header, _, err := FLACHeader(fetch, size, MaxHeader)
		if err != nil {
			return nil, err
		}
		return ParseFLAC(header)
	case "mp3":
		return ParseMP3(fetch, size)
	case "m4a":
		return ParseMP4(fetch, size)
	case "caf":
		return ParseCAF(fetch, size)
	case "oga":
		return ParseOgg(fetch, size, MaxHeader)
	}
	return nil, fmt.Errorf("%s: %w", path.Base(name), ErrUnsupported)
}

// Tag is one tag value as the file holds it. Keys are upper-cased Vorbis
// comment names ("ARTIST", "TRACKNUMBER"); ID3 frames are mapped to them.
// A tag with several values appears once per value, in file order.
type Tag struct {
	Key   string
	Value string
}

// Picture is an embedded image.
type Picture struct {
	Type   int // FLAC/ID3 picture type: 3 = front cover, 4 = back cover ...
	MIME   string
	Width  int // 0 if the file does not say
	Height int
	Data   []byte
}
