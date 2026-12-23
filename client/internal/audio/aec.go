package audio

import (
	"context"
	"math"
	"math/cmplx"
)

// Echo cancellation: without headphones the microphone also hears the others
// from the loudspeakers. What the computer plays is known, so an adaptive
// filter learns how the room changes it and subtracts it from the microphone.
//
// It is a partitioned frequency-domain filter with a second copy: one learns
// all the time, the other is used and takes over what the first learned only
// when that proved better. This way the user talking over the others does not
// spoil the filter.

const (
	aecBlock = 256 // 16 ms
	aecFFT   = 2 * aecBlock
	aecBins  = aecBlock + 1
	aecParts = 20 // 320 ms of room
	// aecLead lets the echo come slightly "before" the sound that caused it,
	// because the clocks of the two devices are aligned only roughly.
	aecLead = SampleRate * 60 / 1000
)

type canceller struct {
	far            [aecParts][]complex128 // spectra, the most recent first
	fg, bg         [aecParts][]complex128
	power          []float64
	prevFar        []float64
	fgErr, bgErr   float64
	better, turn   int
	echoP, errP    []float64
	overlap        []float64
	prevOut, prevE []float64
	window         []float64
	gain           []float64
}

func newCanceller() *canceller {
	c := &canceller{power: make([]float64, aecFFT), prevFar: make([]float64, aecBlock), echoP: make([]float64, aecBlock+1), errP: make([]float64, aecBlock+1),
		overlap: make([]float64, aecBlock), prevE: make([]float64, aecBlock), prevOut: make([]float64, aecBlock), window: make([]float64, aecFFT), gain: make([]float64, aecBlock+1)}
	for i := range c.far {
		c.far[i], c.fg[i], c.bg[i] = make([]complex128, aecFFT), make([]complex128, aecFFT), make([]complex128, aecFFT)
	}
	for i := range c.window {
		c.window[i] = math.Sin(math.Pi * (float64(i) + 0.5) / aecFFT)
	}
	for i := range c.gain {
		c.gain[i] = 1
	}
	return c
}

// Tables for transforms of aecFFT points.
var (
	aecTwiddle [aecFFT / 2]complex128
	aecSwap    [][2]int
)

func init() {
	for i := range aecTwiddle {
		aecTwiddle[i] = cmplx.Rect(1, -2*math.Pi*float64(i)/aecFFT)
	}
	for i, j := 1, 0; i < aecFFT; i++ {
		bit := aecFFT >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		if j ^= bit; i < j {
			aecSwap = append(aecSwap, [2]int{i, j})
		}
	}
}

// fft transforms aecFFT points in place.
func fft(a []complex128, inverse bool) {
	a = a[:aecFFT]
	for _, p := range aecSwap {
		a[p[0]], a[p[1]] = a[p[1]], a[p[0]]
	}
	if inverse {
		for i, v := range a {
			a[i] = complex(real(v), -imag(v))
		}
	}
	for l, step := 1, aecFFT/2; l < aecFFT; l, step = l*2, step/2 {
		for i := 0; i < aecFFT; i += 2 * l {
			lo, hi := a[i:i+l], a[i+l:i+2*l]
			for k := range lo {
				w, x := aecTwiddle[k*step], hi[k]
				v := complex(real(x)*real(w)-imag(x)*imag(w), real(x)*imag(w)+imag(x)*real(w))
				u := lo[k]
				lo[k], hi[k] = u+v, u-v
			}
		}
	}
	if inverse {
		for i, v := range a {
			a[i] = complex(real(v)/aecFFT, -imag(v)/aecFFT)
		}
	}
}

// mirror completes the spectrum of a real signal from its first half.
func mirror(a []complex128) {
	for k := 1; k < aecBlock; k++ {
		a[aecFFT-k] = cmplx.Conj(a[k])
	}
}

func (c *canceller) filter(w *[aecParts][]complex128) []float64 {
	y := make([]complex128, aecFFT)
	for p := range w {
		x, f, out := c.far[p][:aecBins], w[p][:aecBins], y[:aecBins]
		for k := range out {
			a, b := x[k], f[k]
			out[k] += complex(real(a)*real(b)-imag(a)*imag(b), real(a)*imag(b)+imag(a)*real(b))
		}
	}
	mirror(y)
	fft(y, true)
	out := make([]float64, aecBlock)
	for i := range out {
		out[i] = real(y[aecBlock+i])
	}
	return out
}

// process takes 256 samples of what was played and of the microphone, and
// returns the microphone without the echo, 256 samples later.
func (c *canceller) process(far, mic []float64) []float64 {
	last := c.far[aecParts-1]
	copy(c.far[1:], c.far[:aecParts-1])
	for i := range aecBlock {
		last[i], last[aecBlock+i] = complex(c.prevFar[i], 0), complex(far[i], 0)
	}
	fft(last, false)
	c.far[0] = last
	copy(c.prevFar, far)

	yf, yb := c.filter(&c.fg), c.filter(&c.bg)
	e, eb := make([]float64, aecBlock), make([]complex128, aecFFT)
	var pf, pb, pm, px float64
	for i := range mic {
		e[i] = mic[i] - yf[i]
		b := mic[i] - yb[i]
		eb[aecBlock+i] = complex(b, 0)
		pf, pb, pm, px = pf+e[i]*e[i], pb+b*b, pm+mic[i]*mic[i], px+far[i]*far[i]
	}
	const quiet = aecBlock * 1e-7
	if px > quiet {
		c.fgErr, c.bgErr = 0.8*c.fgErr+0.2*pf, 0.8*c.bgErr+0.2*pb
		if c.bgErr < 0.9*c.fgErr && pb < pm {
			c.better++
		} else {
			c.better = 0
		}
		if c.better >= 4 {
			for p := range c.fg {
				copy(c.fg[p], c.bg[p])
			}
			c.fgErr, c.better = c.bgErr, 0
		} else if c.bgErr > 1.5*c.fgErr && pb > 1.2*pf {
			for p := range c.bg { // the user is talking: go back
				copy(c.bg[p], c.fg[p])
			}
			c.bgErr = c.fgErr
		}
	}

	// Learn.
	fft(eb, false)
	for k := range aecBins {
		s := 0.0
		for p := range c.far {
			x := c.far[p][k]
			s += real(x)*real(x) + imag(x)*imag(x)
		}
		c.power[k] = s
	}
	if px > quiet {
		g := make([]complex128, aecFFT)
		c.turn = (c.turn + 1) % 4
		for p := range c.bg {
			x, w := c.far[p], c.bg[p]
			for k := range aecBins {
				a, b, mu := x[k], eb[k], 0.5/(c.power[k]+1e-2)
				w[k] += complex((real(a)*real(b)+imag(a)*imag(b))*mu, (real(a)*imag(b)-imag(a)*real(b))*mu)
			}
			if p%4 != c.turn {
				continue
			}
			// Keep the filter causal. A part in turn is enough: the error
			// stays small in between.
			copy(g, w[:aecBins])
			mirror(g)
			fft(g, true)
			for i := aecBlock; i < aecFFT; i++ {
				g[i] = 0
			}
			fft(g, false)
			copy(w, g[:aecBins])
		}
	}

	// What the filter misses is turned down where the echo is louder than
	// everything else.
	se, sy := make([]complex128, aecFFT), make([]complex128, aecFFT)
	for i := range aecBlock {
		se[i], se[aecBlock+i] = complex(c.prevE[i]*c.window[i], 0), complex(e[i]*c.window[aecBlock+i], 0)
		sy[i], sy[aecBlock+i] = complex(c.prevOut[i]*c.window[i], 0), complex(yf[i]*c.window[aecBlock+i], 0)
	}
	copy(c.prevE, e)
	copy(c.prevOut, yf)
	fft(se, false)
	fft(sy, false)
	for k := range c.gain {
		p := func(z complex128) float64 { return real(z)*real(z) + imag(z)*imag(z) }
		c.errP[k] = 0.6*c.errP[k] + 0.4*p(se[k])
		c.echoP[k] = 0.6*c.echoP[k] + 0.4*p(sy[k])
		g := math.Max(0.1, 1-0.35*c.echoP[k]/(c.errP[k]+1e-9))
		if g < c.gain[k] {
			c.gain[k] = 0.4*c.gain[k] + 0.6*g
		} else {
			c.gain[k] = 0.7*c.gain[k] + 0.3*g
		}
	}
	for k := range aecFFT {
		se[k] *= complex(c.gain[min(k, aecFFT-k)], 0)
	}
	fft(se, true)
	out := make([]float64, aecBlock)
	for i := range out {
		out[i] = c.overlap[i] + real(se[i])*c.window[i]
		c.overlap[i] = real(se[aecBlock+i]) * c.window[aecBlock+i]
	}
	return out
}

// echoSource removes the echo from the microphone track of another source.
type echoSource struct{ Source }

// CancelEcho wraps a source.
func CancelEcho(s Source) Source { return &echoSource{s} }

// line is a track laid on the clock, with silence in the holes.
type line struct {
	start int64 // position of pcm[0]
	pcm   []float64
}

func (l *line) end() int64 { return l.start + int64(len(l.pcm)) }

func (l *line) add(f Frame) {
	at := SamplesFor(f.At)
	if len(l.pcm) == 0 && at > l.end() {
		l.start = at
	}
	// Small differences are jitter: the samples follow each other.
	if gap := at - l.end(); gap > SampleRate/5 {
		l.pcm = append(l.pcm, make([]float64, gap)...)
	}
	for _, s := range f.Samples {
		l.pcm = append(l.pcm, float64(s)/32768)
	}
}

// at copies the samples from pos, silent where there are none.
func (l *line) at(pos int64, out []float64) {
	for i := range out {
		if k := pos + int64(i) - l.start; k >= 0 && k < int64(len(l.pcm)) {
			out[i] = l.pcm[k]
		} else {
			out[i] = 0
		}
	}
}

func (l *line) drop(until int64) {
	if n := min(until-l.start, int64(len(l.pcm))); n > SampleRate {
		l.pcm = append([]float64(nil), l.pcm[n:]...)
		l.start += n
	}
}

// Start implements Source.
func (s *echoSource) Start(ctx context.Context) (<-chan Frame, error) {
	in, err := s.Source.Start(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan Frame, 256)
	go func() {
		defer close(out)
		c := newCanceller()
		var mic, far line
		pos, begun := int64(0), false // next microphone sample to process
		far1, mic1 := make([]float64, aecBlock), make([]float64, aecBlock)
		run := func(end bool) {
			var pcm []int16
			first := pos
			for {
				limit := mic.end()
				if pos+aecBlock > limit && !(end && pos < limit) {
					break
				}
				// Wait for what was playing, unless it is so late that nothing was.
				if far.end() < pos+aecBlock+aecLead && mic.end()-pos < SampleRate/2 && !end {
					break
				}
				mic.at(pos, mic1)
				far.at(pos+aecLead, far1)
				for _, v := range c.process(far1, mic1) {
					pcm = append(pcm, int16(math.Max(-32768, math.Min(32767, math.Round(v*32768)))))
				}
				pos += aecBlock
			}
			if len(pcm) == 0 {
				return
			}
			// The output is one block late: give it its real time.
			at := first - aecBlock
			if at < 0 {
				pcm, at = pcm[min(int64(len(pcm)), -at):], 0
			}
			if len(pcm) > 0 {
				out <- Frame{Track: TrackMic, Samples: pcm, At: DurationOf(at)}
			}
			mic.drop(pos)
			far.drop(pos)
		}
		for f := range in {
			if f.Track == TrackSystem {
				far.add(f)
				out <- f
			} else {
				if !begun {
					begun, pos = true, SamplesFor(f.At)
				}
				if SamplesFor(f.At)-mic.end() > SampleRate*2 && len(mic.pcm) > 0 {
					run(true) // the device stopped for a while
					mic = line{}
					pos = SamplesFor(f.At)
				}
				mic.add(f)
			}
			run(false)
		}
		run(true)
	}()
	return out, nil
}

// micSource keeps only the microphone, for meetings in person.
type micSource struct{ Source }

// MicOnly wraps a source.
func MicOnly(s Source) Source { return &micSource{s} }

// Start implements Source.
func (s *micSource) Start(ctx context.Context) (<-chan Frame, error) {
	in, err := s.Source.Start(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan Frame, 256)
	go func() {
		defer close(out)
		for f := range in {
			if f.Track == TrackMic {
				out <- f
			}
		}
	}()
	return out, nil
}
