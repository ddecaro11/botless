//go:build linux

package detect

import (
	"context"
	"os/exec"
)

// On Linux (a development platform) PulseAudio or PipeWire list the streams
// recording from a microphone.
func platformMicUsers(ctx context.Context) ([]MicUser, error) {
	out, err := exec.CommandContext(ctx, "pactl", "-f", "json", "list", "source-outputs").Output()
	if err != nil {
		return nil, err
	}
	return parsePactl(out)
}

// Window titles are not read on Linux: browser calls are reported as "other".
func platformWindowTitles(context.Context) ([]Window, error) { return nil, nil }
