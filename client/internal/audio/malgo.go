//go:build darwin || windows || linux

package audio

import (
	"context"
	"fmt"
	"sync"
	"unsafe"

	"github.com/gen2brain/malgo"
)

// malgoTrack captures one track through miniaudio. miniaudio converts the
// device format to 16 kHz mono s16 for us, whatever the hardware delivers.
type malgoTrack struct {
	track    Track
	loopback bool // capture the system output instead of the microphone (WASAPI only)

	mu     sync.Mutex
	ctx    *malgo.AllocatedContext
	device *malgo.Device
}

func (m *malgoTrack) start(_ context.Context, out chan<- Frame, clock Clock) error {
	mctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return fmt.Errorf("%w: init %s context: %v", ErrDevice, m.track, err)
	}
	kind := malgo.Capture
	if m.loopback {
		kind = malgo.Loopback
	}
	cfg := malgo.DefaultDeviceConfig(kind)
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = 1
	cfg.SampleRate = SampleRate
	cfg.PeriodSizeInMilliseconds = 100

	var started bool
	var firstAt int64 // sample position of the first callback
	var position int64
	onData := func(_, input []byte, frameCount uint32) {
		if frameCount == 0 || len(input) < int(frameCount)*2 {
			return
		}
		// Anchor the sample counter to the shared clock on the first callback,
		// then count samples: that is steadier than reading the clock each time.
		if !started {
			started = true
			firstAt = SamplesFor(clock()) - int64(frameCount)
			if firstAt < 0 {
				firstAt = 0
			}
		}
		samples := make([]int16, frameCount)
		copy(samples, unsafe.Slice((*int16)(unsafe.Pointer(&input[0])), frameCount))
		emit(out, Frame{Track: m.track, Samples: samples, At: DurationOf(firstAt + position)})
		position += int64(frameCount)
	}
	dev, err := malgo.InitDevice(mctx.Context, cfg, malgo.DeviceCallbacks{Data: onData})
	if err != nil {
		_ = mctx.Uninit()
		mctx.Free()
		return fmt.Errorf("%w: open %s device: %v", ErrDevice, m.track, err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		_ = mctx.Uninit()
		mctx.Free()
		return fmt.Errorf("%w: start %s device: %v", ErrDevice, m.track, err)
	}
	m.mu.Lock()
	m.ctx, m.device = mctx, dev
	m.mu.Unlock()
	return nil
}

func (m *malgoTrack) stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.device != nil {
		_ = m.device.Stop()
		m.device.Uninit()
		m.device = nil
	}
	if m.ctx != nil {
		_ = m.ctx.Uninit()
		m.ctx.Free()
		m.ctx = nil
	}
	return nil
}
