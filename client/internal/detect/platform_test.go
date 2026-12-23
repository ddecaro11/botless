package detect

import (
	"context"
	"testing"
	"time"
)

// The real system calls must not crash or hang, whatever hardware the
// machine has. What they find depends on the machine, so it is only logged.
func TestPlatformCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range 3 { // COM and Core Audio objects are released and taken again
		users, err := platformMicUsers(ctx)
		t.Logf("microphone users: %+v, err: %v", users, err)
	}
	windows, err := platformWindowTitles(ctx)
	t.Logf("%d windows, err: %v", len(windows), err)
	t.Logf("system events: %v", platformChanges(ctx) != nil)
}
