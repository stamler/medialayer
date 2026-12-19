package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// decodeOgg decodes src from its start, by channel, checking that each
// packet's samples follow on.
func decodeOgg(t *testing.T, src *OggSource, open OpenFunc) [][]int64 {
	t.Helper()
	f, err := src.Seek(open, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, channels, _ := src.PCMFormat()
	out := make([][]int64, channels)
	for {
		first, n, err := f.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if first != uint64(len(out[0])) {
			t.Fatalf("packet at %d after %d samples", first, len(out[0]))
		}
		for c := range out {
			out[c] = append(out[c], f.Samples()[c][:n]...)
		}
	}
}

// TestOggLossyMatchesFFmpeg decodes Vorbis and Opus files, stereo and
// 5.1 (each channel a different tone), and checks the samples against
// libvorbis's and libopus's own decoding, through ffmpeg, in WAVE order:
// the same length, and the same 16-bit samples but for rounding.
func TestOggLossyMatchesFFmpeg(t *testing.T) {
	for _, name := range []string{"vorbis.ogg", "vorbis-51.ogg", "opus.opus", "opus-51.opus"} {
		t.Run(name, func(t *testing.T) {
			fetch, open, size := fileFuncs(t, name)
			src, err := OpenOggSource(fetch, size, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			got := decodeOgg(t, src, open)
			ref, err := os.ReadFile(filepath.Join("testdata", name[:len(name)-len(filepath.Ext(name))]+".s16"))
			if err != nil {
				t.Fatal(err)
			}
			_, channels, total := src.PCMFormat()
			if want := uint64(len(ref) / 2 / channels); total != want || uint64(len(got[0])) != want {
				t.Fatalf("%d samples, decoded %d; ffmpeg decodes %d", total, len(got[0]), want)
			}
			worst := 0
			for i := range got[0] {
				for c := range got {
					r := int(int16(binary.LittleEndian.Uint16(ref[2*(i*channels+c):])))
					d := int((got[c][i]+128)>>8) - r
					worst = max(worst, d, -d)
				}
			}
			if worst > 2 {
				t.Errorf("samples differ from ffmpeg's by up to %d", worst)
			}
		})
	}
}

func TestOggLossySeeks(t *testing.T) {
	defer func(old int64) { seekSpan = old }(seekSpan)
	seekSpan = 1 << 10 // bisect even in small files
	for _, name := range []string{"vorbis.ogg", "vorbis-51.ogg", "opus.opus", "opus-51.opus"} {
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			opens := 0
			open := func(off, n int64) (io.ReadCloser, error) {
				opens++
				return io.NopCloser(bytes.NewReader(b[off : off+n])), nil
			}
			src, err := OpenOggSource(fetchAll(b), int64(len(b)), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			ref := decodeOgg(t, src, open)
			_, _, total := src.PCMFormat()
			// Vorbis decodes the same from any page; Opus, from 240 ms
			// before, all but the same.
			tolerance := int64(0)
			if src.h.codec == "opus" {
				tolerance = 1 << 12 // -66 dB
			}
			for _, want := range []uint64{1, 1023, 1024, 4097, total / 3, total / 2, total - 1025, total - 1} {
				opens = 0
				f, err := src.Seek(open, want)
				if err != nil {
					t.Fatalf("seek to %d: %v", want, err)
				}
				for {
					first, n, err := f.Next()
					if err != nil {
						t.Fatalf("seek to %d: %v", want, err)
					}
					if first > want {
						t.Fatalf("seek to %d started at %d", want, first)
					}
					if first+uint64(n) <= want {
						continue
					}
					for c := range ref {
						if d := f.Samples()[c][want-first] - ref[c][want]; d > tolerance || d < -tolerance {
							t.Fatalf("seek to %d: channel %d differs by %d", want, c, d)
						}
					}
					break
				}
				_ = f.Close()
				// (Opus starts too early in these short files to bisect.)
				if opens < 2 && want > total/4 && src.h.codec == "vorbis" {
					t.Errorf("seek to %d bisected with %d reads", want, opens)
				}
			}
		})
	}
}

func TestParseOggLossy(t *testing.T) {
	for name, want := range map[string]Info{
		"vorbis.ogg":   {Format: "vorbis", SampleRate: 44100, Channels: 2, DurationMS: 300},
		"opus.opus":    {Format: "opus", SampleRate: 48000, Channels: 2, DurationMS: 300},
		"opus-51.opus": {Format: "opus", SampleRate: 48000, Channels: 6, DurationMS: 100},
		"opus.ogg":     {Format: "opus", SampleRate: 48000, Channels: 2, DurationMS: 300},
	} {
		fetch, _, size := fileFuncs(t, name)
		info, err := ReadInfo(fetch, name, size)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		tags := map[string]string{}
		for _, tag := range info.Tags {
			tags[tag.Key] = tag.Value
		}
		if info.Format != want.Format || info.SampleRate != want.SampleRate || info.Channels != want.Channels ||
			info.DurationMS != want.DurationMS || info.BitDepth != 0 {
			t.Errorf("%s: %+v", name, info)
		}
		if name != "opus-51.opus" && name != "opus.ogg" && (tags["TITLE"] != "A Title" || tags["ARTIST"] != "An Artist") {
			t.Errorf("%s: tags %v", name, tags)
		}
		if name == "vorbis.ogg" {
			if len(info.Pictures) != 1 || info.Pictures[0].Type != 3 || info.Pictures[0].MIME != "image/png" ||
				info.Pictures[0].Width != 32 || tags["METADATA_BLOCK_PICTURE"] != "" {
				t.Errorf("%s: pictures %+v", name, info.Pictures)
			}
		}
	}
}

func TestHashOggLossy(t *testing.T) {
	hash := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		h, err := HashOgg(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return h
	}
	// New tags, and no cover: the same audio.
	if v := hash("vorbis.ogg"); !bytes.Equal(v, hash("vorbis-retagged.ogg")) || bytes.Equal(v, hash("vorbis-51.ogg")) {
		t.Error("a retagged Vorbis file hashes differently, or other audio the same")
	}
	if bytes.Equal(hash("opus.opus"), hash("opus.ogg")) {
		t.Error("two Opus files hash the same")
	}
	// A lost page is damage.
	b, err := os.ReadFile("testdata/opus.opus")
	if err != nil {
		t.Fatal(err)
	}
	var pages []int
	for i := 0; i+4 <= len(b); i++ {
		if string(b[i:i+4]) == "OggS" {
			pages = append(pages, i)
		}
	}
	cut := cat(b[:pages[len(pages)-3]], b[pages[len(pages)-2]:])
	if _, err := HashOgg(bytes.NewReader(cut)); err == nil {
		t.Error("a file missing a page hashed")
	}
}

// TestDamagedOggLossyDoesntPanic flips bytes in the Vorbis and Opus
// fixtures: reading, hashing and decoding may fail, but must not panic
// or hang.
func TestDamagedOggLossyDoesntPanic(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, name := range []string{"vorbis.ogg", "vorbis-51.ogg", "opus.opus", "opus-51.opus"} {
		orig, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		for range 150 {
			b := bytes.Clone(orig)
			for range 1 + r.Intn(4) {
				i := r.Intn(len(b))
				if r.Intn(3) == 0 {
					i = r.Intn(min(len(b), 4096)) // the headers
				}
				b[i] ^= byte(1 << r.Intn(8))
			}
			// Damage that leaves the CRCs right, as a decoder could see.
			if r.Intn(2) == 0 {
				fixOggCRCs(b)
			}
			fetch := fetchAll(b)
			open := func(off, n int64) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(b[off : off+n])), nil
			}
			_, _ = HashOgg(bytes.NewReader(b))
			_, _ = ParseOgg(fetch, int64(len(b)), 1<<20)
			src, err := OpenOggSource(fetch, int64(len(b)), 1<<20)
			if err != nil {
				continue
			}
			_, _, total := src.PCMFormat()
			for _, at := range []uint64{0, total / 2} {
				f, err := src.Seek(open, at)
				if err != nil {
					continue
				}
				for range 1000 {
					if _, _, err := f.Next(); err != nil {
						if errors.Is(err, io.EOF) || f.Resync() != nil {
							break
						}
					}
				}
				_ = f.Close()
			}
		}
	}
}

// fixOggCRCs sets the CRC of each page in b that is whole.
func fixOggCRCs(b []byte) {
	for i := 0; i+27 <= len(b); i++ {
		if string(b[i:i+4]) != "OggS" {
			continue
		}
		n := 27 + int(b[i+26])
		if i+n > len(b) {
			return
		}
		for _, l := range b[i+27 : i+n] {
			n += int(l)
		}
		if i+n > len(b) {
			return
		}
		crc := oggCRC(0, b[i:i+22])
		crc = oggCRC(crc, []byte{0, 0, 0, 0})
		crc = oggCRC(crc, b[i+26:i+n])
		binary.LittleEndian.PutUint32(b[i+22:], crc)
	}
}

// TestOggLossyCutStream reads streams whose positions don't start at 0,
// as in one cut from a longer stream: the same length and samples.
func TestOggLossyCutStream(t *testing.T) {
	for _, name := range []string{"vorbis.ogg", "opus.opus"} {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		cut := bytes.Clone(b)
		for i := 0; i+27 <= len(cut); i++ {
			if string(cut[i:i+4]) == "OggS" {
				if g := int64(binary.LittleEndian.Uint64(cut[i+6:])); g > 0 {
					binary.LittleEndian.PutUint64(cut[i+6:], uint64(g+480000)) // 10 s on
				}
			}
		}
		fixOggCRCs(cut)
		if info, err := ParseOgg(fetchAll(cut), int64(len(cut)), 1<<20); err != nil || info.DurationMS != 300 {
			t.Errorf("%s: %+v, %v", name, info, err)
		}
		open := func(b []byte) OpenFunc {
			return func(off, n int64) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b[off : off+n])), nil }
		}
		src, err := OpenOggSource(fetchAll(b), int64(len(b)), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		cutSrc, err := OpenOggSource(fetchAll(cut), int64(len(cut)), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		ref, got := decodeOgg(t, src, open(b)), decodeOgg(t, cutSrc, open(cut))
		if len(got[0]) != len(ref[0]) || got[0][len(ref[0])/2] != ref[0][len(ref[0])/2] {
			t.Errorf("%s: %d samples, want %d", name, len(got[0]), len(ref[0]))
		}
		want := uint64(len(ref[0]) * 3 / 4)
		f, err := cutSrc.Seek(open(cut), want)
		if err != nil {
			t.Fatal(err)
		}
		for {
			first, n, err := f.Next()
			if err != nil || first > want {
				t.Fatalf("%s: seek to %d: at %d, %v", name, want, first, err)
			}
			if first+uint64(n) > want {
				if d := f.Samples()[0][want-first] - ref[0][want]; d > 1<<12 || d < -1<<12 {
					t.Errorf("%s: seek to %d: differs by %d", name, want, d)
				}
				break
			}
		}
		_ = f.Close()
	}
}

// TestOggVideoIsNotATrack: a Theora stream beside the Vorbis one.
func TestOggVideoIsNotATrack(t *testing.T) {
	b, err := os.ReadFile("testdata/vorbis.ogg")
	if err != nil {
		t.Fatal(err)
	}
	n := 27 + int(b[26]) + int(b[27]) // the first page: one segment
	video := bytes.Clone(b[:n])
	copy(video[n-30:], "\x80theora")
	video[14]++ // another stream
	v := cat(b[:n], video, b[n:])
	fixOggCRCs(v)
	if _, err := ParseOgg(fetchAll(v), int64(len(v)), 1<<20); !errors.Is(err, ErrUnsupported) {
		t.Errorf("a video: %v", err)
	}
	if _, err := ParseOgg(fetchAll(b), int64(len(b)), 1<<20); err != nil {
		t.Error(err)
	}
}

// failingReader fails with errFailed after n bytes.
type failingReader struct {
	r io.Reader
	n int
}

var errFailed = errors.New("the source failed")

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errFailed
	}
	p = p[:min(len(p), f.n)]
	n, err := f.r.Read(p)
	f.n -= n
	return n, err
}

// A read that fails mid-stream shows as itself, not as the stream's end
// or a damaged frame alone: the start cache cuts such a stream short.
func TestOggReadErrorsShowThrough(t *testing.T) {
	for _, name := range []string{"vorbis.ogg", "opus.opus", "flac16.oga"} {
		file, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		var calls int
		size := int64(len(file))
		var src PCMSource
		if name == "flac16.oga" {
			src, err = OpenFLACSource(fetcherFor(file, &calls), size, MaxHeader, true)
		} else {
			src, err = OpenOggSource(fetcherFor(file, &calls), size, MaxHeader)
		}
		if err != nil {
			t.Fatal(err)
		}
		open := func(off, n int64) (io.ReadCloser, error) {
			return io.NopCloser(&failingReader{bytes.NewReader(file[off : off+n]), int(n / 2)}), nil
		}
		f, err := src.Seek(open, 0)
		if err != nil {
			t.Fatal(err)
		}
		for err == nil {
			_, _, err = f.Next()
		}
		_ = f.Close()
		if !errors.Is(err, errFailed) {
			t.Errorf("%s: %v, want the read's error", name, err)
		}
	}
}
