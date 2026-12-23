//go:build !linux && !darwin && !windows

package detect

import (
	"context"
	"errors"
)

func platformMicUsers(context.Context) ([]MicUser, error) {
	return nil, errors.New("detect: microphone usage not available on this OS")
}

func platformWindowTitles(context.Context) ([]Window, error) { return nil, nil }

func platformChanges(context.Context) <-chan struct{} { return nil }
