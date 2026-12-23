package audio

import (
	"context"
	"math"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/ddecaro11/botless/core/wav"
)

type replay struct{ frames []Frame }

func (r *replay) Start(context.Context) (<-chan Frame, error) {
	c := make(chan Frame, len(r.frames))
	for _, f := range r.frames {
		c <- f
	}
	close(c)
	return c, nil
}
func (r *replay) Stop() error { return nil }

func power(x []float64) float64 {
	s := 1e-12
	for _, v := range x {
		s += v * v
	}
	return s / float64(len(x))
}

func db(r float64) float64 { return 10 * math.Log10(r) }

func TestEchoIsRemovedAndTheUserIsNot(t *testing.T) {
	t.Run("in turn", func(t *testing.T) { t.Parallel(); tryEcho(t, 0) })
	t.Run("together", func(t *testing.T) { t.Parallel(); tryEcho(t, 4*SampleRate) })
}

// tryEcho moves the user's voice by shift samples, so that it falls on the others'.
func tryEcho(t *testing.T, shift int) {
	load := func(name string) []float64 {
		b, err := os.ReadFile("../../../testdata/" + name + ".wav")
		if err != nil {
			t.Fatal(err)
		}
		p, err := wav.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]float64, len(p))
		for i, v := range p {
			out[i] = float64(v) / 32768
		}
		return out
	}
	far, near := load("system"), load("mic")
	n := min(len(far), len(near))
	far, near = far[:n], near[:n]
	near = append(append([]float64{}, near[shift:]...), near[:shift]...)
	// A room: a delay, a strong first path and a decaying tail.
	r := rand.New(rand.NewPCG(1, 2))
	room := make([]float64, SampleRate/5)
	for i := 400; i < len(room); i++ {
		room[i] = 0.08 * (r.Float64()*2 - 1) * math.Exp(-float64(i-400)/600)
	}
	room[400] = 0.5
	mic, echo := make([]float64, n), make([]float64, n)
	for i := range n {
		for k := 400; k < len(room) && k <= i; k++ {
			echo[i] += room[k] * far[i-k]
		}
		mic[i] = near[i] + echo[i] + 0.0003*(r.Float64()*2-1)
	}
	var frames []Frame
	const step = 1600
	for i := 0; i+step <= n; i += step {
		for _, tr := range []Track{TrackMic, TrackSystem} {
			src := mic
			if tr == TrackSystem {
				src = far
			}
			s := make([]int16, step)
			for k := range s {
				s[k] = int16(math.Max(-32768, math.Min(32767, src[i+k]*32768)))
			}
			frames = append(frames, Frame{Track: tr, Samples: s, At: DurationOf(int64(i))})
		}
	}
	begin := time.Now()
	c, err := CancelEcho(&replay{frames}).Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float64, n)
	last := int64(-1)
	for f := range c {
		if f.Track != TrackMic {
			continue
		}
		at := SamplesFor(f.At)
		if last >= 0 && at != last {
			t.Fatalf("hole in the output: %d instead of %d", at, last)
		}
		last = at + int64(len(f.Samples))
		for i, v := range f.Samples {
			if k := int(at) + i; k < n {
				out[k] = float64(v) / 32768
			}
		}
	}
	took := time.Since(begin)
	if last < int64(n)-2*step {
		t.Fatalf("output ends at %d of %d", last, n)
	}
	// Judge half-second pieces after the filter had five seconds to learn.
	var removed, kept, both []float64
	for i := 5 * SampleRate; i+8000 < n; i += 8000 {
		pn, pe := power(near[i:i+8000]), power(echo[i:i+8000])
		diff := make([]float64, 8000)
		for k := range diff {
			diff[k] = out[i+k] - near[i+k]
		}
		switch {
		case pe > 1e-5 && pn < pe/1000:
			removed = append(removed, db(pe/power(out[i:i+8000])))
		case pn > 1e-5 && pe < pn/1000:
			kept = append(kept, db(pn/power(diff)))
		case pn > 1e-5 && pe > 1e-5:
			both = append(both, db(pn/power(diff))-db(pn/pe))
		}
	}
	mean := func(x []float64) float64 {
		s := 0.0
		for _, v := range x {
			s += v
		}
		return s / float64(max(1, len(x)))
	}
	t.Logf("echo alone: -%.1f dB over %d pieces; user alone: %.1f dB of fidelity over %d; together: %.1f dB better over %d; %.0fx real time",
		mean(removed), len(removed), mean(kept), len(kept), mean(both), len(both), float64(n)/SampleRate/took.Seconds())
	if len(removed) == 0 || mean(removed) < 20 || len(kept) > 0 && mean(kept) < 15 || shift > 0 && (len(both) == 0 || mean(both) < 5) {
		t.Error("not good enough")
	}
}
