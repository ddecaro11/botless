package audio

import (
	"context"
	"errors"
	"sync"
)

// trackSource captures a single track.
type trackSource interface {
	start(ctx context.Context, out chan<- Frame, clock Clock) error
	stop() error
}

// dualSource combines a microphone and a system-audio capture into one Source
// that shares a single clock.
type dualSource struct {
	mic, system trackSource
	mu          sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	out         chan Frame
}

func newDualSource(mic, system trackSource) *dualSource {
	return &dualSource{mic: mic, system: system}
}

func (d *dualSource) Start(ctx context.Context) (<-chan Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cancel != nil {
		return nil, errors.New("audio: source already started")
	}
	ctx, cancel := context.WithCancel(ctx)
	clock := NewWallClock()
	d.out = make(chan Frame, 256)
	if err := d.mic.start(ctx, d.out, clock); err != nil {
		cancel()
		return nil, err
	}
	if err := d.system.start(ctx, d.out, clock); err != nil {
		_ = d.mic.stop()
		cancel()
		return nil, err
	}
	d.cancel = cancel
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		<-ctx.Done()
		_ = d.mic.stop()
		_ = d.system.stop()
		close(d.out)
	}()
	return d.out, nil
}

func (d *dualSource) Stop() error {
	d.mu.Lock()
	cancel := d.cancel
	d.cancel = nil
	d.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	d.wg.Wait()
	return nil
}

// emit sends a frame without ever blocking the audio callback thread: if the
// consumer is stalled the frame is dropped, and the chunker later fills the
// hole with silence so the timeline stays aligned.
func emit(out chan<- Frame, f Frame) {
	defer func() { _ = recover() }() // the channel may close during shutdown
	select {
	case out <- f:
	default:
	}
}
