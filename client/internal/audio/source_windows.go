//go:build windows

package audio

// NewDefaultSource captures the microphone and, through WASAPI loopback, the
// default output device.
func NewDefaultSource() (Source, error) {
	return newDualSource(
		&malgoTrack{track: TrackMic},
		&malgoTrack{track: TrackSystem, loopback: true},
	), nil
}
