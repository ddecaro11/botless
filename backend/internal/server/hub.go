package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

func itoa(n int) string { return strconv.Itoa(n) }

// hub spreads "this meeting changed" to whoever is watching it. Postgres
// carries the message, so it works across instances.
type hub struct {
	mu   sync.Mutex
	subs map[string]map[chan struct{}]bool
}

func (h *hub) subscribe(id string) (chan struct{}, func()) {
	c := make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[string]map[chan struct{}]bool{}
	}
	if h.subs[id] == nil {
		h.subs[id] = map[chan struct{}]bool{}
	}
	h.subs[id][c] = true
	return c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs[id], c)
		if len(h.subs[id]) == 0 {
			delete(h.subs, id)
		}
	}
}

func (h *hub) publish(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs[id] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Listen receives changes until ctx ends.
func (s *Server) Listen(ctx context.Context) {
	for ctx.Err() == nil {
		err := func() error {
			conn, err := s.DB.Acquire(ctx)
			if err != nil {
				return err
			}
			defer conn.Release()
			if _, err := conn.Exec(ctx, `LISTEN meeting`); err != nil {
				return err
			}
			for {
				n, err := conn.Conn().WaitForNotification(ctx)
				if err != nil {
					conn.Conn().Close(context.WithoutCancel(ctx))
					return err
				}
				s.hub.publish(n.Payload)
			}
		}()
		if ctx.Err() == nil {
			slog.Warn("listen", "err", err)
			time.Sleep(time.Second)
		}
	}
}

// events streams the state of a meeting: status, progress, live transcript.
func (s *Server) events(w http.ResponseWriter, r *http.Request, u *User) error {
	id := r.PathValue("id")
	if _, err := s.meeting(r.Context(), u, id); err != nil {
		return err
	}
	c, stop := s.hub.subscribe(id)
	defer stop()
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		m, err := s.meeting(r.Context(), u, id)
		if err != nil {
			fmt.Fprint(w, "event: deleted\ndata: {}\n\n")
			return ignore(rc.Flush())
		}
		fmt.Fprintf(w, "event: meeting\ndata: %s\n\n", jsonOf(m.view()))
		if m.Status == "recording" || m.Status == "processing" {
			segs, err := s.live(r.Context(), m)
			if err == nil {
				fmt.Fprintf(w, "event: transcript\ndata: %s\n\n", jsonOf(map[string]any{"segments": segs}))
			}
		}
		if rc.Flush() != nil || m.Status == "ready" || m.Status == "failed" {
			return nil
		}
	wait:
		for {
			select {
			case <-r.Context().Done():
				return nil
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
				if rc.Flush() != nil {
					return nil
				}
			case <-c:
				break wait
			}
		}
	}
}

func ignore(error) error { return nil }
