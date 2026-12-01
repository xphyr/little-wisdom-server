package audio

import (
	"math"
	"sync"
)

// Resample converts mono PCM from one sample rate to another using a
// windowed-sinc (Kaiser window) interpolator. When downsampling, the cutoff
// is lowered to the output Nyquist frequency so there is no aliasing.
//
// This processes a whole buffer at once, which is how TTS output is handled
// (one sentence at a time). For uplink audio in fixed-size frames, use a
// Resampler, which keeps state between calls so frame edges are seamless.
func Resample(pcm []int16, from, to int) []int16 {
	if from == to || len(pcm) == 0 {
		return pcm
	}
	r := NewResampler(from, to)
	out := r.Process(pcm)
	return append(out, r.Flush()...)
}

const (
	sincZeroCrossings = 16  // half-width of the filter, in input samples at unity ratio
	sincTableRes      = 512 // table entries per zero crossing
	kaiserBeta        = 8.0
)

var (
	sincTableOnce sync.Once
	sincTable     []float64 // windowed sinc, indexed by |x| * sincTableRes
)

func buildSincTable() {
	n := sincZeroCrossings*sincTableRes + 2
	sincTable = make([]float64, n)
	i0b := besselI0(kaiserBeta)
	for i := range n {
		x := float64(i) / sincTableRes
		var s float64
		if i == 0 {
			s = 1
		} else {
			s = math.Sin(math.Pi*x) / (math.Pi * x)
		}
		t := x / sincZeroCrossings
		var w float64
		if t <= 1 {
			w = besselI0(kaiserBeta*math.Sqrt(1-t*t)) / i0b
		}
		sincTable[i] = s * w
	}
}

func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1; k < 50; k++ {
		term *= (x / (2 * float64(k))) * (x / (2 * float64(k)))
		sum += term
		if term < 1e-12*sum {
			break
		}
	}
	return sum
}

func sincAt(x float64) float64 {
	x = math.Abs(x) * sincTableRes
	i := int(x)
	if i+1 >= len(sincTable) {
		return 0
	}
	frac := x - float64(i)
	return sincTable[i] + frac*(sincTable[i+1]-sincTable[i])
}

// Resampler is a streaming sample-rate converter. Not safe for concurrent use.
type Resampler struct {
	from, to int
	step     float64 // input samples per output sample
	scale    float64 // filter scale (<1 when downsampling)
	width    int     // filter half-width in input samples
	hist     []float64
	pos      float64 // position of the next output sample, relative to hist[0]
}

// NewResampler returns a converter from rate from to rate to.
func NewResampler(from, to int) *Resampler {
	sincTableOnce.Do(buildSincTable)
	r := &Resampler{from: from, to: to, step: float64(from) / float64(to), scale: 1}
	if to < from {
		r.scale = float64(to) / float64(from)
	}
	r.width = int(math.Ceil(sincZeroCrossings / r.scale))
	// Prime with silence so the first output sample is centred on input 0.
	r.hist = make([]float64, r.width)
	r.pos = float64(r.width)
	return r
}

// Process converts a chunk of input and returns the output produced so far.
// Output lags input by the filter half-width; call Flush at the end.
func (r *Resampler) Process(pcm []int16) []int16 {
	if r.from == r.to {
		return append([]int16(nil), pcm...)
	}
	for _, s := range pcm {
		r.hist = append(r.hist, float64(s))
	}
	return r.drain(false)
}

// Flush returns the remaining output, padding the input with silence.
func (r *Resampler) Flush() []int16 {
	if r.from == r.to {
		return nil
	}
	for range r.width {
		r.hist = append(r.hist, 0)
	}
	out := r.drain(true)
	r.hist = r.hist[:0]
	r.hist = append(r.hist, make([]float64, r.width)...)
	r.pos = float64(r.width)
	return out
}

func (r *Resampler) drain(final bool) []int16 {
	var out []int16
	limit := float64(len(r.hist) - r.width)
	if final {
		limit = float64(len(r.hist) - r.width)
	}
	for r.pos < limit {
		center := int(math.Floor(r.pos))
		frac := r.pos - float64(center)
		var acc float64
		for k := center - r.width + 1; k <= center+r.width; k++ {
			if k < 0 || k >= len(r.hist) {
				continue
			}
			acc += r.hist[k] * sincAt((float64(k)-float64(center)-frac)*r.scale)
		}
		out = append(out, clamp16(acc*r.scale))
		r.pos += r.step
	}
	// Discard history that no future output sample can reach.
	drop := int(math.Floor(r.pos)) - r.width
	if drop > 0 {
		r.hist = append(r.hist[:0], r.hist[drop:]...)
		r.pos -= float64(drop)
	}
	return out
}
