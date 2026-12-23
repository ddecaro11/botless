//go:build linux

package detect

import (
	"bufio"
	"context"
	"os/exec"
	"strings"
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

// platformChanges follows `pactl subscribe`, which prints a line for each
// stream that starts or stops recording.
func platformChanges(ctx context.Context) <-chan struct{} {
	cmd := exec.CommandContext(ctx, "pactl", "subscribe")
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil
	}
	out := make(chan struct{}, 1)
	go func() {
		defer close(out)
		defer cmd.Wait() //nolint:errcheck // the exit status says nothing useful
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "source-output") {
				signal(out)
			}
		}
	}()
	return out
}
