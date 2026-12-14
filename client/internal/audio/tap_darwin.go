//go:build darwin

package audio

/*
#cgo CFLAGS: -I${SRCDIR}/../../native/macos
#cgo LDFLAGS: -L${SRCDIR}/../../native/macos/build -lbotlessaudio
#cgo LDFLAGS: -framework CoreAudio -framework AudioToolbox -framework AVFoundation -framework Foundation
#cgo LDFLAGS: -L/usr/lib/swift -Wl,-rpath,/usr/lib/swift
#include <stdint.h>
#include "botless_audio.h"
int32_t botless_go_tap_start(uintptr_t handle, char *err, int32_t errlen);
*/
import "C"

import (
	"context"
	"fmt"
	"runtime/cgo"
	"sync"
	"unsafe"
)

// NewDefaultSource captures the microphone through miniaudio and the system
// output through a Core Audio process tap (macOS 14.2+).
func NewDefaultSource() (Source, error) {
	return newDualSource(&malgoTrack{track: TrackMic}, &tapTrack{}), nil
}

type tapTrack struct {
	mu       sync.Mutex
	handle   cgo.Handle
	out      chan<- Frame
	clock    Clock
	started  bool
	firstAt  int64
	position int64
}

func (t *tapTrack) start(_ context.Context, out chan<- Frame, clock Clock) error {
	t.mu.Lock()
	t.out, t.clock, t.started, t.position = out, clock, false, 0
	t.handle = cgo.NewHandle(t)
	t.mu.Unlock()

	var errBuf [256]C.char
	if C.botless_go_tap_start(C.uintptr_t(t.handle), &errBuf[0], C.int32_t(len(errBuf))) != 0 {
		t.handle.Delete()
		return fmt.Errorf("%w: system audio tap: %s", ErrDevice, C.GoString(&errBuf[0]))
	}
	return nil
}

func (t *tapTrack) stop() error {
	C.botless_tap_stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handle != 0 {
		t.handle.Delete()
		t.handle = 0
	}
	return nil
}

func (t *tapTrack) deliver(samples []int16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.out == nil {
		return
	}
	n := int64(len(samples))
	if !t.started {
		t.started = true
		t.firstAt = max(SamplesFor(t.clock())-n, 0)
	}
	emit(t.out, Frame{Track: TrackSystem, Samples: samples, At: DurationOf(t.firstAt + t.position)})
	t.position += n
}

//export botlessSystemAudio
func botlessSystemAudio(handle C.uintptr_t, samples *C.int16_t, count C.int32_t) {
	if count <= 0 || samples == nil {
		return
	}
	defer func() { _ = recover() }() // the handle may be deleted while a last callback is in flight
	t, ok := cgo.Handle(handle).Value().(*tapTrack)
	if !ok {
		return
	}
	buf := make([]int16, int(count))
	copy(buf, unsafe.Slice((*int16)(unsafe.Pointer(samples)), int(count)))
	t.deliver(buf)
}
