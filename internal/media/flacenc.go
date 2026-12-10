package media

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/mewkiz/flac"
	"github.com/mewkiz/flac/frame"
	"github.com/mewkiz/flac/meta"
)

// FLACWriter encodes PCM samples as a FLAC file in memory, for splitting
// a CD image into its tracks. The mewkiz encoder writes the bit stream;
// the analysis here chooses each subframe's predictor (constant, fixed
// orders 0 to 4, or linear prediction of order 8 or 4), its partitioned
// Rice coding, and each frame's stereo decorrelation, as libFLAC does at
// its default level in spirit, though not byte for byte.
type FLACWriter struct {
	enc      *flac.Encoder
	out      *memFile
	rate     uint32
	channels int
	bps      int
	pending  [][]int32 // samples not yet in a frame, by channel
	total    uint64
	closed   bool
}

// encBlockSize is the samples in each frame but the last, libFLAC's
// default for 44.1 and 48 kHz.
const encBlockSize = 4096

// encVendor is the Vorbis comment vendor string of files MediaLayer makes.
const encVendor = "MediaLayer"

// EncodableBits reports whether FLACWriter encodes samples of bps bits:
// the depths a frame header can name (8, 12, 16, 20 or 24).
func EncodableBits(bps int) bool { return bps >= 8 && bps <= 24 && bps%4 == 0 }

// NewFLACWriter starts a FLAC file of this format, with these tags (as
// Vorbis comments, in order) and pictures. EncodableBits says which bps.
func NewFLACWriter(rate uint32, channels, bps int, tags []Tag, pictures []Picture) (*FLACWriter, error) {
	if channels < 1 || channels > 8 || !EncodableBits(bps) || rate == 0 || rate >= 1<<20 {
		return nil, fmt.Errorf("can't encode %d channels of %d bits at %d Hz as FLAC", channels, bps, rate)
	}
	w := &FLACWriter{out: &memFile{}, rate: rate, channels: channels, bps: bps, pending: make([][]int32, channels)}
	info := &meta.StreamInfo{BlockSizeMin: encBlockSize, BlockSizeMax: encBlockSize, SampleRate: rate,
		NChannels: uint8(channels), BitsPerSample: uint8(bps)}
	comment := &meta.VorbisComment{Vendor: encVendor}
	for _, t := range tags {
		comment.Tags = append(comment.Tags, [2]string{t.Key, t.Value})
	}
	// The encoder writes a block whose Length is 0 as an empty one; it
	// works the real length out itself.
	blocks := []*meta.Block{{Header: meta.Header{Type: meta.TypeVorbisComment, Length: 1}, Body: comment}}
	for _, p := range pictures {
		blocks = append(blocks, &meta.Block{Header: meta.Header{Type: meta.TypePicture, Length: 1}, Body: &meta.Picture{
			Type: uint32(p.Type), MIME: p.MIME, Width: uint32(p.Width), Height: uint32(p.Height), Data: p.Data}})
	}
	enc, err := flac.NewEncoder(w.out, info, blocks...)
	if err != nil {
		return nil, err
	}
	enc.EnablePredictionAnalysis(false) // done here, better
	w.enc = enc
	return w, nil
}

// Write adds samples [from, to) of each channel, as the decoder gives
// them.
func (w *FLACWriter) Write(chans [][]int64, from, to int) error {
	if w.closed {
		return errors.New("FLAC writer closed")
	}
	if len(chans) != w.channels {
		return fmt.Errorf("%d channels, want %d", len(chans), w.channels)
	}
	lo, hi := int64(-1)<<(w.bps-1), int64(1)<<(w.bps-1)-1
	for c, s := range chans {
		for _, v := range s[from:to] {
			if v < lo || v > hi {
				return fmt.Errorf("sample %d doesn't fit %d bits", v, w.bps)
			}
			w.pending[c] = append(w.pending[c], int32(v))
		}
	}
	for len(w.pending[0]) >= encBlockSize {
		if err := w.frame(encBlockSize); err != nil {
			return err
		}
	}
	return nil
}

// Close writes the last frame and the final STREAMINFO (sample count
// and MD5), and returns the file.
func (w *FLACWriter) Close() ([]byte, error) {
	if w.closed {
		return nil, errors.New("FLAC writer closed")
	}
	if n := len(w.pending[0]); n > 0 {
		if err := w.frame(n); err != nil {
			return nil, err
		}
	}
	w.closed = true
	if w.total == 0 {
		return nil, errors.New("no samples to encode")
	}
	if err := w.enc.Close(); err != nil {
		return nil, err
	}
	// The encoder counts the last frame, which may be short, in the
	// minimum block size; FLAC leaves it out.
	bs := uint16(min(w.total, encBlockSize))
	binary.BigEndian.PutUint16(w.out.b[8:], bs)
	binary.BigEndian.PutUint16(w.out.b[10:], bs)
	return w.out.b, nil
}

// Samples is how many samples (per channel) were written so far.
func (w *FLACWriter) Samples() uint64 { return w.total + uint64(len(w.pending[0])) }

// frame encodes the first n pending samples of each channel as a frame.
func (w *FLACWriter) frame(n int) error {
	chans := make([][]int32, w.channels)
	for c := range chans {
		chans[c] = append([]int32(nil), w.pending[c][:n]...)
		w.pending[c] = append(w.pending[c][:0], w.pending[c][n:]...)
	}
	f := &frame.Frame{Header: frame.Header{HasFixedBlockSize: true, BlockSize: uint16(n), SampleRate: w.rate,
		BitsPerSample: uint8(w.bps), Channels: frame.Channels(w.channels - 1)}}
	if w.channels == 2 {
		f.Header.Channels, f.Subframes = stereoFrame(chans[0], chans[1], w.bps)
	} else {
		for _, s := range chans {
			f.Subframes = append(f.Subframes, subframe(s, s, w.bps).sf)
		}
	}
	if err := w.enc.WriteFrame(f); err != nil {
		return err
	}
	w.total += uint64(n)
	return nil
}

// stereoFrame picks the cheapest of left/right, left/side, side/right
// and mid/side. The encoder decorrelates the samples it is given (left
// and right) itself, so each subframe carries left or right, with the
// predictor chosen for the channel that will be written.
func stereoFrame(l, r []int32, bps int) (frame.Channels, []*frame.Subframe) {
	side, mid := make([]int32, len(l)), make([]int32, len(l))
	for i := range l {
		side[i] = l[i] - r[i]
		mid[i] = int32((int64(l[i]) + int64(r[i])) >> 1)
	}
	sl, sr := subframe(l, l, bps), subframe(r, r, bps)
	ss, sm := subframe(r, side, bps+1), subframe(l, mid, bps)
	best, cost := frame.ChannelsLR, sl.bits+sr.bits
	subs := []*frame.Subframe{sl.sf, sr.sf}
	for _, m := range []struct {
		ch   frame.Channels
		a, b analysed
	}{
		{frame.ChannelsLeftSide, sl, ss}, {frame.ChannelsSideRight, ss, sr}, {frame.ChannelsMidSide, sm, ss},
	} {
		if c := m.a.bits + m.b.bits; c < cost {
			best, cost = m.ch, c
			// Each subframe carries the channel the encoder decorrelates
			// from: left for left/side, right for side/right, and left and
			// right for mid/side.
			a, b := *m.a.sf, *m.b.sf
			switch m.ch {
			case frame.ChannelsLeftSide:
				b.Samples = r
			case frame.ChannelsSideRight:
				a.Samples = l
			case frame.ChannelsMidSide:
				a.Samples, b.Samples = l, r
			}
			subs = []*frame.Subframe{&a, &b}
		}
	}
	return best, subs
}

// analysed is a subframe with its predictor chosen, and its cost in bits.
type analysed struct {
	sf   *frame.Subframe
	bits int64
}

// subframe chooses the predictor for signal, the channel's samples as
// they will be written (decorrelated), of bps bits. carry is what the
// subframe holds for the encoder, which decorrelates it into signal.
func subframe(carry, signal []int32, bps int) analysed {
	n := len(signal)
	sf := &frame.Subframe{Samples: carry, NSamples: n}
	constant := true
	for _, v := range signal[1:] {
		if v != signal[0] {
			constant = false
			break
		}
	}
	if constant {
		sf.Pred = frame.PredConstant
		return analysed{sf, int64(8 + bps)}
	}
	best := analysed{sf, int64(8 + n*bps)} // verbatim
	sf.Pred = frame.PredVerbatim
	try := func(pred frame.Pred, coeffs []int32, prec uint, shift int32, res []int64) {
		order := len(coeffs)
		head := int64(8 + order*bps)
		if pred == frame.PredFIR {
			head += 4 + 5 + int64(order)*int64(prec)
		}
		rice, bits, ok := riceCode(res, n, order)
		if !ok || head+bits >= best.bits {
			return
		}
		s := &frame.Subframe{Samples: carry, NSamples: n}
		s.Pred, s.Order, s.RiceSubframe = pred, order, rice
		s.ResidualCodingMethod = frame.ResidualCodingMethodRice1
		for _, p := range rice.Partitions {
			if p.Param > 14 {
				s.ResidualCodingMethod = frame.ResidualCodingMethodRice2
			}
		}
		if pred == frame.PredFIR {
			s.Coeffs, s.CoeffPrec, s.CoeffShift = coeffs, prec, shift
		}
		best = analysed{s, head + bits}
	}
	res := make([]int64, n)
	for order := 0; order <= 4 && order < n; order++ {
		coeffs := frame.FixedCoeffs[order]
		predict(signal, coeffs, 0, res)
		try(frame.PredFixed, coeffs, 0, 0, res[order:])
	}
	if n > 32 {
		lp := lpc(signal, maxLPCOrder)
		for _, order := range []int{maxLPCOrder, maxLPCOrder / 2} {
			if lp[order] == nil {
				continue
			}
			coeffs, shift, ok := quantize(lp[order], lpcPrecision)
			if !ok {
				continue
			}
			predict(signal, coeffs, shift, res)
			try(frame.PredFIR, coeffs, lpcPrecision, shift, res[order:])
		}
	}
	return best
}

const (
	maxLPCOrder  = 8
	lpcPrecision = 14 // bits of each quantized coefficient, sign included
)

// predict writes signal's residuals with these coefficients to res, from
// index len(coeffs) on, as a FLAC decoder adds them back.
func predict(signal, coeffs []int32, shift int32, res []int64) {
	order := len(coeffs)
	for i := order; i < len(signal); i++ {
		var p int64
		for j, c := range coeffs {
			p += int64(c) * int64(signal[i-j-1])
		}
		res[i] = int64(signal[i]) - p>>uint(shift)
	}
}

// riceCode chooses the partition order and Rice parameters for these
// residuals (a block of n samples, order warm-up samples first), and
// their cost in bits; ok is false if a residual is too large to code.
func riceCode(res []int64, n, order int) (*frame.RiceSubframe, int64, bool) {
	u := make([]uint64, len(res))
	for i, r := range res {
		if r >= 1<<30 || r < -(1<<30) {
			return nil, 0, false
		}
		u[i] = uint64(r<<1) ^ uint64(r>>63) // zigzag
	}
	var best *frame.RiceSubframe
	bestBits := int64(math.MaxInt64)
	for po := 0; po <= 8; po++ {
		parts := 1 << po
		if n%parts != 0 || n/parts <= order {
			break
		}
		rs := &frame.RiceSubframe{PartOrder: po}
		var bits int64 = 4
		i := 0
		for p := range parts {
			size := n / parts
			if p == 0 {
				size -= order
			}
			var sum uint64
			for _, v := range u[i : i+size] {
				sum += v
			}
			i += size
			k, b := riceParam(sum, size)
			rs.Partitions = append(rs.Partitions, frame.RicePartition{Param: k})
			bits += b + 5
		}
		if bits < bestBits {
			best, bestBits = rs, bits
		}
	}
	return best, bestBits + 2, best != nil
}

// riceParam is the Rice parameter for a partition of size residuals
// whose zigzag values sum to sum, and its estimated cost in bits.
func riceParam(sum uint64, size int) (uint, int64) {
	k := uint(0)
	if size > 0 && sum > uint64(size) {
		k = uint(math.Floor(math.Log2(float64(sum) / float64(size))))
	}
	k = min(k, 30)
	cost := func(k uint) int64 { return int64(size)*int64(k+1) + int64(sum>>k) }
	best, bestCost := k, cost(k)
	for _, c := range []uint{k - 1, k + 1} {
		if c <= 30 && cost(c) < bestCost {
			best, bestCost = c, cost(c)
		}
	}
	return best, bestCost
}

// lpc computes linear prediction coefficients of orders 1 to max for a
// signal, through a Tukey(0.5) window and the Levinson-Durbin recursion.
// lp[o] is nil where the recursion failed.
func lpc(signal []int32, maxOrder int) [][]float64 {
	n := len(signal)
	x := make([]float64, n)
	taper := n / 4 // Tukey(0.5): a cosine over a quarter at each end
	for i, v := range signal {
		w := 1.0
		if i < taper {
			w = 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(taper)))
		} else if i >= n-taper {
			w = 0.5 * (1 - math.Cos(math.Pi*float64(n-1-i)/float64(taper)))
		}
		x[i] = float64(v) * w
	}
	r := make([]float64, maxOrder+1)
	for lag := range r {
		var s float64
		for i := lag; i < n; i++ {
			s += x[i] * x[i-lag]
		}
		r[lag] = s
	}
	out := make([][]float64, maxOrder+1)
	if r[0] == 0 {
		return out
	}
	a := make([]float64, maxOrder+1)
	e := r[0]
	for m := 1; m <= maxOrder; m++ {
		acc := r[m]
		for j := 1; j < m; j++ {
			acc -= a[j] * r[m-j]
		}
		k := acc / e
		next := make([]float64, maxOrder+1)
		copy(next, a)
		next[m] = k
		for j := 1; j < m; j++ {
			next[j] = a[j] - k*a[m-j]
		}
		a = next
		e *= 1 - k*k
		if e <= 0 || math.IsNaN(e) {
			break
		}
		out[m] = append([]float64(nil), a[1:m+1]...)
	}
	return out
}

// quantize turns coefficients into integers of prec bits (sign
// included) and a right shift, carrying each one's rounding error into
// the next as libFLAC does.
func quantize(lp []float64, prec uint) ([]int32, int32, bool) {
	var cmax float64
	for _, c := range lp {
		cmax = max(cmax, math.Abs(c))
	}
	if cmax == 0 || math.IsNaN(cmax) || math.IsInf(cmax, 0) {
		return nil, 0, false
	}
	_, exp := math.Frexp(cmax) // cmax = frac × 2^exp, frac in [0.5, 1)
	shift := int32(prec) - 1 - int32(exp)
	shift = min(max(shift, 0), 15)
	qmax := int64(1)<<(prec-1) - 1
	qmin := -qmax - 1
	out := make([]int32, len(lp))
	var errAcc float64
	for i, c := range lp {
		errAcc += c * float64(int64(1)<<shift)
		q := int64(math.Round(errAcc))
		q = min(max(q, qmin), qmax)
		errAcc -= float64(q)
		out[i] = int32(q)
	}
	return out, shift, true
}

// memFile is an in-memory io.WriteSeeker, which the encoder needs to
// write the final STREAMINFO at the start.
type memFile struct {
	b   []byte
	off int
}

func (m *memFile) Write(p []byte) (int, error) {
	if end := m.off + len(p); end > len(m.b) {
		m.b = append(m.b, make([]byte, end-len(m.b))...)
	}
	copy(m.b[m.off:], p)
	m.off += len(p)
	return len(p), nil
}

func (m *memFile) WriteByte(c byte) error {
	if m.off == len(m.b) {
		m.b = append(m.b, c)
	} else {
		m.b[m.off] = c
	}
	m.off++
	return nil
}

func (m *memFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += int64(m.off)
	case io.SeekEnd:
		offset += int64(len(m.b))
	}
	if offset < 0 || offset > int64(len(m.b)) {
		return 0, errors.New("seek out of range")
	}
	m.off = int(offset)
	return offset, nil
}
