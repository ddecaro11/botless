package audio

import "time"

// NewWallClock returns a Clock that starts now and follows the monotonic clock.
func NewWallClock() Clock {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// NewScaledClock returns a Clock that runs speed times faster than real time.
// It is meant for tests and demos with the synthetic source.
func NewScaledClock(speed float64) Clock {
	start := time.Now()
	return func() time.Duration { return time.Duration(float64(time.Since(start)) * speed) }
}
