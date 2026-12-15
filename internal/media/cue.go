package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// CueFramesPerSecond is the cue sheet's time unit: a CD frame is 1/75 s.
const CueFramesPerSecond = 75

// maxCueSize bounds a cue sheet read; real ones are a few KB.
const maxCueSize = 1 << 20

// CueSheet is what MediaLayer takes from a cue sheet. A sheet that names
// more than one FILE describes tracks that are already separate files,
// so only a sheet with one FILE gives a file's tracks.
type CueSheet struct {
	Title      string     `json:"title,omitempty"`
	Performer  string     `json:"performer,omitempty"`
	Songwriter string     `json:"songwriter,omitempty"`
	Composer   string     `json:"composer,omitempty"` // REM COMPOSER
	Genre      string     `json:"genre,omitempty"`    // REM GENRE
	Date       string     `json:"date,omitempty"`     // REM DATE
	Disc       string     `json:"disc,omitempty"`     // REM DISCNUMBER
	Files      []string   `json:"files"`
	Tracks     []CueTrack `json:"tracks"`
}

// CueTrack is one TRACK of a sheet.
type CueTrack struct {
	Number     int    `json:"number"`
	File       int    `json:"file"` // index into Files
	Audio      bool   `json:"audio"`
	Title      string `json:"title,omitempty"`
	Performer  string `json:"performer,omitempty"`
	Songwriter string `json:"songwriter,omitempty"`
	Composer   string `json:"composer,omitempty"`
	ISRC       string `json:"isrc,omitempty"`
	// Start is INDEX 01, in CD frames from the start of the file; -1 if
	// the track has none.
	Start int64 `json:"start"`
}

// CueFileStem is the name, without folder or extension and in lower
// case, of the one file a sheet describes, or "" if it describes more
// or none. Rippers write the image's name before encoding it, so a FILE
// line often says "Album.wav" beside "Album.flac".
func (s *CueSheet) CueFileStem() string {
	if len(s.Files) != 1 {
		return ""
	}
	return FileStem(s.Files[0])
}

// FileStem is a file name's base without its extension, in lower case.
// Cue sheets from Windows use \ in FILE lines.
func FileStem(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	base := path.Base(name)
	return strings.ToLower(strings.TrimSuffix(base, path.Ext(base)))
}

// CuePart is one track of a file, as a cue sheet places it.
type CuePart struct {
	Number int
	// Start and End are CD frames from the start of the file; End is -1
	// for the last track, which runs to the end of the file.
	Start, End int64
	Tags       []Tag
}

// ErrNoParts is returned by Parts for a sheet that doesn't split its
// file into two or more tracks.
var ErrNoParts = errors.New("the cue sheet doesn't split its file into tracks")

// Parts are the tracks of the sheet's one file, each running from its
// INDEX 01 to the next track's (so a pregap, INDEX 00, belongs to the
// track before, as a CD player plays it). durationFrames is the file's
// length in CD frames, or 0 if unknown: tracks that start at or past it
// are dropped. A sheet with fewer than two tracks left, or with starts
// out of order, gives ErrNoParts.
func (s *CueSheet) Parts(durationFrames int64) ([]CuePart, error) {
	if len(s.Files) != 1 {
		return nil, ErrNoParts
	}
	var out []CuePart
	for _, t := range s.Tracks {
		if !t.Audio || t.Start < 0 {
			continue
		}
		if durationFrames > 0 && t.Start >= durationFrames {
			break
		}
		if n := len(out); n > 0 {
			if t.Start <= out[n-1].Start || t.Number <= out[n-1].Number {
				return nil, fmt.Errorf("%w: track %d starts out of order", ErrNoParts, t.Number)
			}
			out[n-1].End = t.Start
		}
		out = append(out, CuePart{Number: t.Number, Start: t.Start, End: -1, Tags: s.tags(t)})
	}
	if len(out) < 2 {
		return nil, ErrNoParts
	}
	return out, nil
}

// tags are a track's tags: its own, then the sheet's for the rest.
func (s *CueSheet) tags(t CueTrack) []Tag {
	var out []Tag
	add := func(key string, values ...string) {
		for _, v := range values {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, Tag{Key: key, Value: RepairText(v)})
				return
			}
		}
	}
	add("TITLE", t.Title)
	add("ARTIST", t.Performer, s.Performer)
	add("ALBUMARTIST", s.Performer)
	add("ALBUM", s.Title)
	add("COMPOSER", t.Composer, t.Songwriter, s.Composer, s.Songwriter)
	add("GENRE", s.Genre)
	add("DATE", s.Date)
	add("DISCNUMBER", s.Disc)
	add("TRACKNUMBER", strconv.Itoa(t.Number))
	add("ISRC", t.ISRC)
	return out
}

// ParseCue reads a cue sheet. Its text may be UTF-8 (with or without a
// byte order mark), UTF-16 with a byte order mark, or, failing those,
// Windows-1251 where it reads as Cyrillic (see cyrillicWords), or else
// Windows-1252, which is what most older rippers wrote. Commands it
// doesn't know are skipped.
func ParseCue(data []byte) (*CueSheet, error) {
	if len(data) > maxCueSize {
		return nil, fmt.Errorf("cue sheet of %d bytes is too large", len(data))
	}
	text, err := cueText(data)
	if err != nil {
		return nil, err
	}
	s := &CueSheet{}
	var cur *CueTrack // the TRACK being read, nil before the first
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		line = strings.TrimSpace(line)
		cmd, rest := line, ""
		if i := strings.IndexFunc(line, unicode.IsSpace); i >= 0 {
			cmd, rest = line[:i], strings.TrimSpace(line[i:])
		}
		switch strings.ToUpper(cmd) {
		case "REM":
			key, value := rest, ""
			if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
				key, value = rest[:i], rest[i:]
			}
			value = unquote(value)
			key = strings.ToUpper(key)
			if cur != nil {
				if key == "COMPOSER" {
					cur.Composer = value
				}
				continue
			}
			switch key {
			case "GENRE":
				s.Genre = value
			case "DATE":
				s.Date = value
			case "DISCNUMBER":
				s.Disc = value
			case "COMPOSER":
				s.Composer = value
			}
		case "TITLE", "PERFORMER", "SONGWRITER":
			title, performer, songwriter := &s.Title, &s.Performer, &s.Songwriter
			if cur != nil {
				title, performer, songwriter = &cur.Title, &cur.Performer, &cur.Songwriter
			}
			field := map[string]*string{"TITLE": title, "PERFORMER": performer, "SONGWRITER": songwriter}
			*field[strings.ToUpper(cmd)] = unquote(rest)
		case "ISRC":
			if cur != nil {
				cur.ISRC = unquote(rest)
			}
		case "FILE":
			name := rest
			if strings.HasPrefix(name, `"`) {
				if i := strings.LastIndex(name, `"`); i > 0 {
					name = name[1:i]
				} else {
					name = name[1:]
				}
			} else if i := strings.LastIndex(name, " "); i > 0 {
				name = name[:i] // the file type follows the name
			}
			if name == "" {
				return nil, errors.New("cue sheet: FILE without a name")
			}
			s.Files = append(s.Files, name)
			cur = nil
		case "TRACK":
			if len(s.Files) == 0 {
				return nil, errors.New("cue sheet: TRACK before FILE")
			}
			f := strings.Fields(rest)
			if len(f) < 1 {
				return nil, errors.New("cue sheet: TRACK without a number")
			}
			n, err := strconv.Atoi(f[0])
			if err != nil || n < 1 || n > 99 {
				return nil, fmt.Errorf("cue sheet: bad track number %q", f[0])
			}
			s.Tracks = append(s.Tracks, CueTrack{Number: n, File: len(s.Files) - 1, Start: -1,
				Audio: len(f) < 2 || strings.EqualFold(f[1], "AUDIO")})
			cur = &s.Tracks[len(s.Tracks)-1]
		case "INDEX":
			f := strings.Fields(rest)
			if cur == nil || len(f) < 2 {
				continue
			}
			if n, err := strconv.Atoi(f[0]); err != nil || n != 1 {
				continue // only INDEX 01 starts a track
			}
			at, err := cueTime(f[1])
			if err != nil {
				return nil, err
			}
			if cur.File != len(s.Files)-1 {
				cur.Start = -1 // INDEX 01 in a later file than its TRACK
				continue
			}
			cur.Start = at
		}
	}
	if len(s.Files) == 0 {
		return nil, errors.New("cue sheet: no FILE")
	}
	return s, nil
}

// cueTime parses mm:ss:ff into CD frames.
func cueTime(s string) (int64, error) {
	p := strings.Split(s, ":")
	if len(p) != 3 {
		return 0, fmt.Errorf("cue sheet: bad time %q", s)
	}
	var v [3]int64
	for i, x := range p {
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("cue sheet: bad time %q", s)
		}
		v[i] = n
	}
	if v[1] > 59 || v[2] >= CueFramesPerSecond {
		return 0, fmt.Errorf("cue sheet: bad time %q", s)
	}
	return (v[0]*60+v[1])*CueFramesPerSecond + v[2], nil
}

// unquote takes the quotes off a value that has them. A value whose
// text holds quotes too ("Ouvertüre zu "Fidelio"") keeps those.
func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return strings.Trim(s, `"`)
}

// cueText decodes a sheet's bytes.
func cueText(b []byte) (string, error) {
	switch {
	case bytes.HasPrefix(b, []byte{0xef, 0xbb, 0xbf}):
		b = b[3:]
	case bytes.HasPrefix(b, []byte{0xff, 0xfe}), bytes.HasPrefix(b, []byte{0xfe, 0xff}):
		var order binary.ByteOrder = binary.LittleEndian
		if b[0] == 0xfe {
			order = binary.BigEndian
		}
		b = b[2:]
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = order.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u)), nil
	}
	if utf8.Valid(b) {
		return string(b), nil
	}
	if s, ok := cyrillicWords(b); ok {
		return s, nil
	}
	s, err := charmap.Windows1252.NewDecoder().Bytes(b)
	if err != nil {
		return "", fmt.Errorf("cue sheet: %w", err)
	}
	return string(s), nil
}
