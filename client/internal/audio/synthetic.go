package audio

import (
	"context"
	"math"
	"sync"
	"time"
)

// Synthetic is a Source that generates tones instead of reading devices. It is
// used by the CLI, by tests and on machines without audio hardware.
//
// The mic track plays a 220 Hz tone and the system track a 440 Hz tone, in
// alternating 4-second turns, like two people talking. SystemGaps leaves the
// system track silent (no frames at all) during the user's turns, which is
// what WASAPI loopback does when nothing is playing.
type Synthetic struct {
	Clock      Clock         // defaults to a wall clock
	Block      time.Duration // frame length, default 100 ms
	SystemGaps bool
	// Play replaces the tones with these recordings, one per track, then
	// silence.
	Play map[Track][]int16

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Synthetic) Start(ctx context.Context) (<-chan Frame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Clock == nil {
		s.Clock = NewWallClock()
	}
	if s.Block == 0 {
		s.Block = 100 * time.Millisecond
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	out := make(chan Frame, 64)
	go s.run(ctx, out)
	return out, nil
}

func (s *Synthetic) run(ctx context.Context, out chan<- Frame) {
	defer close(s.done)
	defer close(out)
	block := SamplesFor(s.Block)
	var pos int64
	for {
		// Produce every block whose end the clock has passed.
		for SamplesFor(s.Clock()) >= pos+block {
			at := DurationOf(pos)
			micTurn := (at/(4*time.Second))%2 == 0
			for _, tr := range Tracks {
				speaking := (tr == TrackMic) == micTurn
				if tr == TrackSystem && s.SystemGaps && !speaking && s.Play == nil {
					continue
				}
				f := Frame{Track: tr, At: at}
				if s.Play != nil {
					f.Samples = make([]int16, block)
					if rec := s.Play[tr]; pos < int64(len(rec)) {
						copy(f.Samples, rec[pos:])
					}
				} else {
					f.Samples = tone(pos, block, tr, speaking)
				}
				select {
				case out <- f:
				case <-ctx.Done():
					return
				}
			}
			pos += block
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func tone(start, n int64, tr Track, speaking bool) []int16 {
	samples := make([]int16, n)
	if !speaking {
		return samples
	}
	freq := 220.0
	if tr == TrackSystem {
		freq = 440.0
	}
	for i := range samples {
		t := float64(start+int64(i)) / SampleRate
		samples[i] = int16(8000 * math.Sin(2*math.Pi*freq*t))
	}
	return samples
}

func (s *Synthetic) Stop() error {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.cancel = nil
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	<-done
	return nil
}
