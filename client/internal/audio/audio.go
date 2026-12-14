// Package audio defines the capture model shared by every platform: two
// independent mono tracks ("mic" = the user, "system" = everyone else),
// both delivered as 16 kHz signed 16-bit PCM.
package audio

import (
	"context"
	"errors"
	"time"
)

// ErrDevice wraps every failure to open or start an audio device (missing
// permission, no device, device busy).
var ErrDevice = errors.New("audio device unavailable")

// Track identifies one of the two audio channels of a meeting.
type Track string

const (
	// TrackMic is the local microphone: always the user.
	TrackMic Track = "mic"
	// TrackSystem is the system output (what the user hears): the other participants.
	TrackSystem Track = "system"
)

// Tracks lists every track in a stable order.
var Tracks = []Track{TrackMic, TrackSystem}

// SampleRate is the rate every Source must deliver, in Hz.
const SampleRate = 16000

// Frame is a block of mono PCM samples captured from one track.
type Frame struct {
	Track   Track
	Samples []int16
	// At is the capture time of the first sample, measured from the moment
	// the Source was started. Both tracks share the same clock, which is what
	// keeps them aligned on the server.
	At time.Duration
}

// Source captures both tracks.
type Source interface {
	// Start begins capturing. Frames are delivered on the returned channel,
	// which is closed after Stop returns or ctx is cancelled.
	Start(ctx context.Context) (<-chan Frame, error)
	// Stop ends the capture and releases the devices.
	Stop() error
}

// Clock returns the time elapsed since a capture started.
type Clock func() time.Duration

// SamplesFor converts a duration into a sample count at SampleRate.
func SamplesFor(d time.Duration) int64 {
	return int64(d) * SampleRate / int64(time.Second)
}

// DurationOf converts a sample count at SampleRate into a duration.
func DurationOf(samples int64) time.Duration {
	return time.Duration(samples * int64(time.Second) / SampleRate)
}
