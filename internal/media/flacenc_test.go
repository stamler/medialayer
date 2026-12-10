package media

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mewkiz/flac"
)

// decodeAll decodes a FLAC file with MediaLayer's own decoder.
func decodeAll(t *testing.T, b []byte) (StreamInfo, [][]int64) {
	t.Helper()
	d, err := NewFLACDecoder(bufio.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := make([][]int64, d.Info.Channels)
	for {
		n, err := d.Next()
		if err != nil {
			break
		}
		for c := range out {
			out[c] = append(out[c], d.Samples[c][:n]...)
		}
	}
	return d.Info, out
}

func roundTrip(t *testing.T, rate uint32, bps int, chans [][]int64, chunk int) []byte {
	t.Helper()
	tags := []Tag{{"TITLE", "Ouvertüre"}, {"TRACKNUMBER", "1"}}
	pics := []Picture{{Type: 3, MIME: "image/png", Width: 1, Height: 1, Data: []byte("not really a png")}}
	w, err := NewFLACWriter(rate, len(chans), bps, tags, pics)
	if err != nil {
		t.Fatal(err)
	}
	n := len(chans[0])
	for i := 0; i < n; i += chunk {
		if err := w.Write(chans, i, min(i+chunk, n)); err != nil {
			t.Fatal(err)
		}
	}
	b, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	info, got := decodeAll(t, b)
	if info.SampleRate != rate || int(info.BitsPerSample) != bps || int(info.Channels) != len(chans) {
		t.Fatalf("STREAMINFO %+v", info)
	}
	for c := range chans {
		if !slices.Equal(got[c], chans[c]) {
			t.Fatalf("channel %d decodes to %d samples that differ from the %d written", c, len(got[c]), len(chans[c]))
		}
	}
	// The reference decoder agrees, with the MD5 the encoder wrote.
	stream, err := flac.Parse(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if stream.Info.NSamples != uint64(n) {
		t.Errorf("STREAMINFO says %d samples, want %d", stream.Info.NSamples, n)
	}
	h := md5.New()
	for {
		f, err := stream.ParseNext()
		if err != nil {
			break
		}
		f.Hash(h)
	}
	if !bytes.Equal(h.Sum(nil), stream.Info.MD5sum[:]) {
		t.Error("MD5 of the decoded audio isn't STREAMINFO's")
	}
	if meta, err := ParseFLAC(b[:min(len(b), 1<<16)]); err != nil || len(meta.Tags) != 2 || meta.Tags[0].Value != "Ouvertüre" ||
		len(meta.Pictures) != 1 {
		t.Errorf("metadata %+v, %v", meta, err)
	}
	return b
}

func TestFLACWriterRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	music := func(n int, bps int, phase float64) []int64 {
		out := make([]int64, n)
		amp := math.Pow(2, float64(bps-1)) * 0.4
		for i := range out {
			x := float64(i) / 44100
			v := amp*(0.6*math.Sin(2*math.Pi*220*x+phase)+0.3*math.Sin(2*math.Pi*1375*x)) + rng.NormFloat64()*amp*0.01
			out[i] = int64(math.Round(v))
		}
		return out
	}
	// Stereo CD audio of 3 frames and a short one, written in odd pieces.
	n := 3*encBlockSize + 1234
	l, r := music(n, 16, 0), music(n, 16, 0.3)
	b := roundTrip(t, 44100, 16, [][]int64{l, r}, 1000)
	if raw := n * 4; len(b) > raw*7/10 {
		t.Errorf("%d bytes for %d of PCM: not compressed", len(b), raw)
	}
	// Mono 24 bits, with silence and a full-scale square wave.
	m := music(encBlockSize+5, 24, 0)
	for i := 100; i < 2000; i++ {
		m[i] = 0
	}
	for i := 3000; i < 3200; i++ {
		m[i] = int64(1)<<23 - 1
		if i%2 == 0 {
			m[i] = -(1 << 23)
		}
	}
	roundTrip(t, 96000, 24, [][]int64{m}, encBlockSize)
	// Identical channels, noise, and a block of one sample.
	noise := make([]int64, encBlockSize+1)
	for i := range noise {
		noise[i] = int64(rng.IntN(1<<16)) - 1<<15
	}
	roundTrip(t, 48000, 16, [][]int64{noise, noise}, 333)
	if _, err := NewFLACWriter(44100, 2, 32, nil, nil); err == nil {
		t.Error("took 32-bit samples")
	}
	w, _ := NewFLACWriter(44100, 1, 16, nil, nil)
	if err := w.Write([][]int64{{1 << 15}}, 0, 1); err == nil {
		t.Error("took a sample that doesn't fit 16 bits")
	}
}

// The test files' audio, encoded again, decodes to the same samples.
func TestFLACWriterTestFiles(t *testing.T) {
	for _, name := range []string{"flac16.flac", "flac24.flac", "flac16-51.flac", "flac16-mono.flac"} {
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			info, chans := decodeAll(t, b)
			roundTrip(t, info.SampleRate, int(info.BitsPerSample), chans, 4000)
		})
	}
}

// MEDIALAYER_ENC_FILE names a real FLAC file to encode again, reporting
// the size against the original's.
func TestFLACWriterRealFile(t *testing.T) {
	p := os.Getenv("MEDIALAYER_ENC_FILE")
	if p == "" {
		t.Skip("MEDIALAYER_ENC_FILE not set")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	info, chans := decodeAll(t, b)
	out := roundTrip(t, info.SampleRate, int(info.BitsPerSample), chans, 1<<16)
	t.Logf("%d bytes, the original %d (%.1f%%)", len(out), len(b), 100*float64(len(out))/float64(len(b)))
}
