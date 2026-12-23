// Package autostop decides when to end a recording after its call ended.
//
// The conferencing app releasing the microphone is not enough: some apps let
// go of it while the user is muted. So we also wait for the other
// participants to go quiet, with a limit in case something else (music, a
// video) keeps playing after the call.
package autostop

import (
	"context"
	"time"
)

// Stopper waits for the right moment to stop.
type Stopper struct {
	Quiet    time.Duration        // silence needed on the system track; default 5 s
	Limit    time.Duration        // stop anyway after this long; default 2 min
	Every    time.Duration        // how often to check; default 1 s
	QuietFor func() time.Duration // how long the system track has been silent
}

// Wait blocks until it is time to stop and returns true, or returns false if
// ctx is cancelled first (the call came back, the user stopped by hand).
func (s Stopper) Wait(ctx context.Context) bool {
	quiet, limit, every := s.Quiet, s.Limit, s.Every
	if quiet <= 0 {
		quiet = 5 * time.Second
	}
	if limit <= 0 {
		limit = 2 * time.Minute
	}
	if every <= 0 {
		every = time.Second
	}
	deadline := time.Now().Add(limit)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		if s.QuietFor() >= quiet || !time.Now().Before(deadline) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}
