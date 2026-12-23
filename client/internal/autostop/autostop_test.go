package autostop

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestWait(t *testing.T) {
	var quiet atomic.Int64
	s := Stopper{Quiet: 50 * time.Millisecond, Limit: time.Hour, Every: time.Millisecond,
		QuietFor: func() time.Duration { return time.Duration(quiet.Load()) }}

	done := make(chan bool, 1)
	go func() { done <- s.Wait(context.Background()) }()
	select {
	case <-done:
		t.Fatal("stopped while the others were talking")
	case <-time.After(30 * time.Millisecond):
	}
	quiet.Store(int64(time.Second))
	if !<-done {
		t.Fatal("did not stop after the silence")
	}

	quiet.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- s.Wait(ctx) }()
	cancel() // the call came back
	if <-done {
		t.Fatal("stopped although the call came back")
	}

	s.Limit = 20 * time.Millisecond
	if !s.Wait(context.Background()) {
		t.Fatal("music after the call must not record forever")
	}
}
