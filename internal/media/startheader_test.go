package media

import (
	"bytes"
	"os"
	"path/filepath"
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
				start, err := ExpandStart("flac", entry, int64(f.header))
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
func TestExpandStartLargeFLACPadding(t *testing.T) {
	sh := append([]byte("fLaC\x80\x00\x00\x22"), make([]byte, 34)...)
	for _, n := range []int64{int64(len(sh)) + 4, int64(len(sh)) + 4 + maxFLACBlock + 2, 40 << 20} {
		padded, err := ExpandStart("flac", append(sh, 0xff, 0xf8), n)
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
func TestExpandStartMP3(t *testing.T) {
	audio := bytes.Repeat([]byte{0xff, 0xfb, 0x90, 0x00}, 100)
	for _, n := range []int64{0, 10, 4096} {
		file, err := ExpandStart("mp3", audio, n)
		if err != nil || int64(len(file)) != n+int64(len(audio)) || !bytes.Equal(file[n:], audio) {
			t.Fatalf("%d bytes, %v; want %d", len(file), err, n+int64(len(audio)))
		}
		var calls int
		s, err := AudioSpan(fetcherFor(file, &calls), int64(len(file)), "mp3")
		if err != nil || s.Start != n {
			t.Fatalf("audio starts at %d (%v), want %d", s.Start, err, n)
		}
	}
	if _, err := ExpandStart("mp3", audio, 5); err == nil {
		t.Fatal("no error for 5 bytes")
	}
}

// A damaged entry is refused, never read past its end.
func TestExpandStartRefusesDamagedEntries(t *testing.T) {
	for _, e := range [][]byte{nil, []byte("fLa"), []byte("fLaC"), []byte("fLaC\x80\xff\xff\xff\x00"), []byte("fLaC\x00\x00\x00\x00")} {
		if _, err := ExpandStart("flac", e, 100); err == nil {
			t.Errorf("entry %q: no error", e)
		}
	}
}
