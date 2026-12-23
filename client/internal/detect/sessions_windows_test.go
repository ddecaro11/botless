//go:build windows

package detect

import (
	"context"
	"testing"
)

// Without this, a mistake in the COM code would hide behind the registry
// fallback.
func TestCaptureSessions(t *testing.T) {
	users, err := captureSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("capture sessions: %+v", users)
}
