package media

import (
	"errors"
	"reflect"
	"testing"
)

const karajanCue = "\ufeffREM ACCURATERIPID 00160a9d-0097079a-7411ac08\r\n" +
	"REM GENRE \"Classical\"\r\n" +
	"REM DATE 2008\r\n" +
	"PERFORMER \"Herbert von Karajan\"\r\n" +
	"TITLE \"Complete Recordings CD001\"\r\n" +
	"FILE \"Karajan CD001.wav\" WAVE\r\n" +
	"  TRACK 01 AUDIO\r\n" +
	"    TITLE \"Mozart : Ouvertüre zu 'Die Zauberflöte' \"\r\n" +
	"    INDEX 01 00:00:00\r\n" +
	"  TRACK 02 AUDIO\r\n" +
	"    TITLE \"Verdi : Vorspiel zu \"La forza\"\"\r\n" +
	"    PERFORMER \"Berliner Philharmoniker\"\r\n" +
	"    SONGWRITER \"Giuseppe Verdi\"\r\n" +
	"    INDEX 00 06:20:00\r\n" +
	"    INDEX 01 06:25:25\r\n" +
	"  TRACK 03 AUDIO\r\n" +
	"    TITLE\t\"Wagner\"\r\n" +
	"    ISRC DEF123456789\r\n" +
	"    INDEX 00 13:25:00\r\n" +
	"    INDEX 01 13:31:00\r\n"

func TestParseCueParts(t *testing.T) {
	s, err := ParseCue([]byte(karajanCue))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.CueFileStem(); got != "karajan cd001" {
		t.Errorf("stem %q", got)
	}
	parts, err := s.Parts(0)
	if err != nil {
		t.Fatal(err)
	}
	want := []CuePart{
		{Number: 1, Start: 0, End: (6*60+25)*75 + 25, Tags: []Tag{
			{"TITLE", "Mozart : Ouvertüre zu 'Die Zauberflöte'"}, {"ARTIST", "Herbert von Karajan"},
			{"ALBUMARTIST", "Herbert von Karajan"}, {"ALBUM", "Complete Recordings CD001"},
			{"GENRE", "Classical"}, {"DATE", "2008"}, {"TRACKNUMBER", "1"}}},
		{Number: 2, Start: (6*60+25)*75 + 25, End: (13*60 + 31) * 75, Tags: []Tag{
			{"TITLE", `Verdi : Vorspiel zu "La forza"`}, {"ARTIST", "Berliner Philharmoniker"},
			{"ALBUMARTIST", "Herbert von Karajan"}, {"ALBUM", "Complete Recordings CD001"},
			{"COMPOSER", "Giuseppe Verdi"}, {"GENRE", "Classical"}, {"DATE", "2008"}, {"TRACKNUMBER", "2"}}},
		{Number: 3, Start: (13*60 + 31) * 75, End: -1, Tags: []Tag{
			{"TITLE", "Wagner"}, {"ARTIST", "Herbert von Karajan"},
			{"ALBUMARTIST", "Herbert von Karajan"}, {"ALBUM", "Complete Recordings CD001"},
			{"GENRE", "Classical"}, {"DATE", "2008"}, {"TRACKNUMBER", "3"}, {"ISRC", "DEF123456789"}}},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Errorf("parts\n got %+v\nwant %+v", parts, want)
	}
	// A track that starts past the end of the file is dropped.
	parts, err = s.Parts((13*60 + 31) * 75)
	if err != nil || len(parts) != 2 || parts[1].End != -1 {
		t.Errorf("short file: %+v, %v", parts, err)
	}
}

func TestParseCueEncodings(t *testing.T) {
	// Windows-1252: "Dvořák" can't be, but "Ouvertüre" is 0xfc.
	cp := []byte("FILE \"a.flac\" WAVE\r\nTRACK 01 AUDIO\r\nTITLE \"Ouvert\xfcre\"\r\nINDEX 01 00:00:00\r\n")
	s, err := ParseCue(cp)
	if err != nil || s.Tracks[0].Title != "Ouvertüre" {
		t.Errorf("1252: %+v, %v", s, err)
	}
	u := "FILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nTITLE \"Ouvertüre\"\n"
	b := []byte{0xff, 0xfe}
	for _, r := range u {
		b = append(b, byte(r), byte(r>>8))
	}
	s, err = ParseCue(b)
	if err != nil || s.Tracks[0].Title != "Ouvertüre" {
		t.Errorf("UTF-16: %+v, %v", s, err)
	}
}

func TestParseCueNoParts(t *testing.T) {
	for name, cue := range map[string]string{
		"two files": "FILE \"01.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n" +
			"FILE \"02.flac\" WAVE\nTRACK 02 AUDIO\nINDEX 01 00:00:00\n",
		"one track": "FILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:00:00\n",
		"out of order": "FILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 01:00:00\n" +
			"TRACK 02 AUDIO\nINDEX 01 00:30:00\n",
	} {
		s, err := ParseCue([]byte(cue))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if _, err := s.Parts(0); !errors.Is(err, ErrNoParts) {
			t.Errorf("%s: got %v, want ErrNoParts", name, err)
		}
	}
	if _, err := ParseCue([]byte("TITLE \"x\"\n")); err == nil {
		t.Error("a sheet with no FILE parsed")
	}
	if _, err := ParseCue([]byte("FILE \"a.flac\" WAVE\nTRACK 01 AUDIO\nINDEX 01 00:61:00\n")); err == nil {
		t.Error("a bad time parsed")
	}
}

func TestFileStem(t *testing.T) {
	for in, want := range map[string]string{
		"Album.WAV": "album", `C:\Rips\Album.flac`: "album", "a.b.flac": "a.b", "noext": "noext",
	} {
		if got := FileStem(in); got != want {
			t.Errorf("FileStem(%q) = %q, want %q", in, got, want)
		}
	}
}
