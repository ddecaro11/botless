//go:build linux

package audio

import "context"

// NewDefaultSource on Linux captures only the microphone: Linux is a
// development platform, not a release target. The system track is padded with
// silence by the chunker.
func NewDefaultSource() (Source, error) {
	return newDualSource(&malgoTrack{track: TrackMic}, silentTrack{}), nil
}

type silentTrack struct{}

func (silentTrack) start(context.Context, chan<- Frame, Clock) error { return nil }
func (silentTrack) stop() error                                      { return nil }
