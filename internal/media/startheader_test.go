package media

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A start header padded to the file's own header length, followed by the
// file's own audio, decodes to the same samples as the file, whatever
// blocks the file's header had.
func TestFLACStartHeaderPlaysTheSameAudio(t *testing.T) {
	for _, name := range []string{"flac16.flac", "flac16-51.flac", "flac24.flac", "flac16-fixed.flac"} {
		t.Run(name, func(t *testing.T) {
			file, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			var calls int
			header, complete, err := FLACHeader(fetcherFor(file, &calls), int64(len(file)), MaxHeader)
			if err != nil || !complete {
				t.Fatal(complete, err)
			}
			// The same audio behind a header with an ID3v2 tag in front and
			// an application block at the end, as a tagger might leave it.
			tagged := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x05"), make([]byte, 5)...)
			blocks := append([]byte(nil), header[4:]...)
			for pos := 0; pos+4 <= len(blocks); {
				isLast := blocks[pos]&0x80 != 0
				blocks[pos] &^= 0x80
				pos += 4 + (int(blocks[pos+1])<<16 | int(blocks[pos+2])<<8 | int(blocks[pos+3]))
				if isLast {
					break
				}
			}
			tagged = append(append(append(tagged, "fLaC"...), blocks...), 0x82, 0, 0x13, 0x88)
			tagged = append(tagged, make([]byte, 5000)...)
			taggedHeader := len(tagged)
			tagged = append(tagged, file[len(header):]...)

			want, err := HashFLACAudio(bytes.NewReader(file))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []struct {
				file   []byte
				header int
			}{{file, len(header)}, {tagged, taggedHeader}} {
				sh, err := FLACStartHeader(f.file[:f.header])
				if err != nil {
					t.Fatal(err)
				}
				if len(sh) > len(header) || !bytes.Equal(sh[:4], []byte("fLaC")) {
					t.Fatalf("start header of %d bytes", len(sh))
				}
				// An entry with the first 1000 audio bytes.
				entry := append(append([]byte(nil), sh...), f.file[f.header:f.header+1000]...)
				start, err := startBytes("flac", sh, int64(f.header))
				start = append(start, entry[len(sh):]...)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(start[f.header:], f.file[f.header:f.header+1000]) || len(start) != f.header+1000 {
					t.Fatalf("expanded to %d bytes, want the file's audio from %d", len(start), f.header)
				}
				got, err := HashFLACAudio(bytes.NewReader(append(start, f.file[f.header+1000:]...)))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("audio hash %x, want %x", got, want)
				}
			}
		})
	}
}

// Padding over a FLAC block's limit is split across blocks.
func TestStartHeadLargeFLACPadding(t *testing.T) {
	sh := append([]byte("fLaC\x80\x00\x00\x22"), make([]byte, 34)...)
	for _, n := range []int64{int64(len(sh)) + 4, int64(len(sh)) + 4 + maxFLACBlock + 2, 40 << 20} {
		padded, err := startBytes("flac", sh, n)
		padded = append(padded, 0xff, 0xf8)
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(padded)) != n+2 {
			t.Fatalf("%d bytes, want %d", len(padded), n+2)
		}
		var calls int
		header, complete, err := FLACHeader(fetcherFor(padded, &calls), n+2, 64<<20)
		if err != nil || !complete || int64(len(header)) != n {
			t.Fatalf("header %d bytes, %v, %v; want %d", len(header), complete, err, n)
		}
	}
}

// For MP3 the padding is an ID3v2 tag that AudioSpan steps over.
func TestStartHeadMP3(t *testing.T) {
	audio := bytes.Repeat([]byte{0xff, 0xfb, 0x90, 0x00}, 100)
	for _, n := range []int64{0, 10, 4096} {
		file, err := startBytes("mp3", nil, n)
		file = append(file, audio...)
		if err != nil || int64(len(file)) != n+int64(len(audio)) || !bytes.Equal(file[n:], audio) {
			t.Fatalf("%d bytes, %v; want %d", len(file), err, n+int64(len(audio)))
		}
		var calls int
		s, err := AudioSpan(fetcherFor(file, &calls), int64(len(file)), "mp3")
		if err != nil || s.Start != n {
			t.Fatalf("audio starts at %d (%v), want %d", s.Start, err, n)
		}
	}
	if _, err := StartHead("mp3", nil, 5); err == nil {
		t.Fatal("no error for 5 bytes")
	}
}

// A damaged entry is refused, never read past its end.
func TestStartHeadRefusesDamagedEntries(t *testing.T) {
	for _, e := range [][]byte{nil, []byte("fLa"), []byte("fLaC"), []byte("fLaC\x80\xff\xff\xff\x00"), []byte("fLaC\x00\x00\x00\x00")} {
		if _, err := StartHead("flac", e, 100); err == nil {
			t.Errorf("entry %q: no error", e)
		}
	}
}

// startBytes is StartHead's one piece, at the file's start.
func startBytes(format string, h []byte, audioStart int64) ([]byte, error) {
	pieces, err := StartHead(format, h, audioStart)
	if err != nil || len(pieces) == 0 {
		return nil, err
	}
	if len(pieces) != 1 || pieces[0].Off != 0 {
		return nil, fmt.Errorf("pieces %v", pieces)
	}
	return pieces[0].B, nil
}

// An MP4 or CAF file with its start header laid out over it plays the
// same audio, at the same offsets, without its pictures (CAF: its tags).
func TestMP4AndCAFStartHeaders(t *testing.T) {
	for _, name := range []string{"aac-remux.m4a", "aac-tagged.m4a", "alac16-tagged.m4a", "alac16-qt.m4a", "alac16-mono.mp4",
		"alac16.caf", "alac24-51.caf"} {
		t.Run(name, func(t *testing.T) {
			file, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			var calls int
			fetch := fetcherFor(file, &calls)
			size := int64(len(file))
			format, header, hash, parse := "m4a", MP4StartHeader, HashMP4Audio, ParseMP4
			if filepath.Ext(name) == ".caf" {
				format, header, hash, parse = "caf", CAFStartHeader, HashCAFAudio, ParseCAF
			}
			h, audioStart, audioEnd, err := header(fetch, size)
			if err != nil {
				t.Fatal(err)
			}
			if audioStart <= 0 || audioEnd <= audioStart || audioEnd > size || len(h) >= len(file) {
				t.Fatalf("audio [%d, %d) of %d, header %d bytes", audioStart, audioEnd, size, len(h))
			}
			pieces, err := StartHead(format, h, audioStart)
			if err != nil {
				t.Fatal(err)
			}
			served := bytes.Clone(file)
			for _, p := range pieces {
				if p.Off < audioEnd && p.End() > audioStart {
					t.Fatalf("piece [%d, %d) over the audio [%d, %d)", p.Off, p.End(), audioStart, audioEnd)
				}
				copy(served[p.Off:], p.B)
			}
			if len(served) != len(file) {
				t.Fatalf("pieces past the file's end")
			}
			open := func(off, n int64) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(served[off : off+n])), nil
			}
			wantOpen := func(off, n int64) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(file[off : off+n])), nil
			}
			want, err := hash(fetch, wantOpen, size)
			if err != nil {
				t.Fatal(err)
			}
			got, err := hash(fetcherFor(served, &calls), open, size)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("audio hash %x (%v), want %x", got, err, want)
			}
			info, err := parse(fetcherFor(served, &calls), size)
			if err != nil {
				t.Fatal(err)
			}
			orig, err := parse(fetch, size)
			if err != nil {
				t.Fatal(err)
			}
			if len(info.Pictures) != 0 {
				t.Errorf("%d of %d pictures left", len(info.Pictures), len(orig.Pictures))
			}
			// MP4 text tags stay, for AAC's gapless details; CAF ones go.
			if format == "m4a" && !reflect.DeepEqual(info.Tags, orig.Tags) || format == "caf" && len(info.Tags) != 0 {
				t.Errorf("tags %v, file's %v", info.Tags, orig.Tags)
			}
		})
	}
}
