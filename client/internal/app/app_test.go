package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"botless/client/internal/audio"
	"botless/client/internal/config"
	"botless/client/internal/keystore"
	"botless/client/internal/mockbackend"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"
)

var logOut io.Writer = io.Discard

type harness struct {
	t     *testing.T
	dir   string
	store keystore.Store
	url   string
	clock audio.Clock
	src   *audio.Synthetic
	core  *Core
	upd   chan spool.Meeting
}

func newHarness(t *testing.T, mock mockbackend.Options) *harness {
	srv := httptest.NewServer(mockbackend.New(mock))
	t.Cleanup(srv.Close)
	h := &harness{t: t, dir: t.TempDir(), store: &keystore.Memory{}, url: srv.URL}
	cfg := config.Default()
	cfg.BackendURL = srv.URL
	cfg.ChunkSeconds = 5
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(h.dir, cfg); err != nil {
		t.Fatal(err)
	}
	return h
}

// start builds a Core on the harness directory, as a fresh app launch would.
func (h *harness) start(ctx context.Context) {
	h.clock = audio.NewScaledClock(50)
	h.upd = make(chan spool.Meeting, 64)
	core, err := New(Options{
		Dir: h.dir, Store: h.store, Clock: h.clock,
		Log: slog.New(slog.NewTextHandler(logOut, nil)),
		NewSource: func() (audio.Source, error) {
			h.src = &audio.Synthetic{Clock: h.clock, SystemGaps: true}
			return h.src, nil
		},
		OnMeeting: func(m spool.Meeting) { h.upd <- m },
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.core = core
	go core.Run(ctx)
}

func (h *harness) login(ctx context.Context) {
	err := h.core.Auth.Login(ctx, func(u string) error {
		resp, err := http.Get(u)
		if err == nil {
			resp.Body.Close()
		}
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) waitAudio(d time.Duration) {
	for time.Duration(h.core.Recorder.Status().ElapsedMs)*time.Millisecond < d {
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) waitState(want spool.State) spool.Meeting {
	timeout := time.After(20 * time.Second)
	for {
		select {
		case m := <-h.upd:
			if m.State == want {
				return m
			}
			if m.State == spool.StateFailed {
				h.t.Fatalf("meeting failed: %s", m.Error)
			}
		case <-timeout:
			h.t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func TestRecordUploadSummarize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness(t, mockbackend.Options{
		ProcessingDelay: 200 * time.Millisecond, FailEveryNthChunk: 3, TokenTTL: 30 * time.Second,
	})
	h.start(ctx)
	h.login(ctx)

	if _, err := h.core.Recorder.Start(recorder.StartOptions{Title: "Test"}); err != nil {
		t.Fatal(err)
	}
	h.waitAudio(12 * time.Second)
	if err := h.core.Recorder.Pause(); err != nil {
		t.Fatal(err)
	}
	h.waitAudio(20 * time.Second)
	_ = h.core.Recorder.Resume()
	_ = h.core.Recorder.AddNote("decisione importante")
	h.waitAudio(26 * time.Second)
	stopped, err := h.core.Recorder.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if stopped.LastSeq[audio.TrackMic] < 3 || stopped.LastSeq[audio.TrackSystem] < 3 {
		t.Fatalf("too few chunks: %v", stopped.LastSeq)
	}

	m := h.waitState(spool.StateReady)
	sum, err := h.core.API.GetSummary(ctx, m.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, kp := range sum.KeyPoints {
		found = found || kp.Text == "Nota dell'utente: decisione importante"
	}
	if !found {
		t.Fatal("note did not reach the backend")
	}
	tr, err := h.core.API.GetTranscript(ctx, m.ServerID)
	if err != nil || len(tr.Segments) == 0 {
		t.Fatalf("transcript: %v, %d segments", err, len(tr.Segments))
	}
	// No segment falls inside the pause (12 s to 20 s of audio time, with
	// chunk-sized slack because the mock makes one segment per chunk).
	for _, s := range tr.Segments {
		if s.StartMs >= 13000 && s.StartMs < 19500 {
			t.Errorf("segment inside the pause: %d-%d", s.StartMs, s.EndMs)
		}
	}
	// The local copy is cleaned up once the summary is on the backend.
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(h.dir, "spool", m.ClientID)); !os.IsNotExist(err) {
		t.Error("spool not cleaned up after ready")
	}
}

func TestRecoverAfterCrash(t *testing.T) {
	h := newHarness(t, mockbackend.Options{ProcessingDelay: 100 * time.Millisecond})
	ctx1, crash := context.WithCancel(context.Background())
	h.start(ctx1)
	h.login(ctx1)
	if _, err := h.core.Recorder.Start(recorder.StartOptions{Title: "Crash"}); err != nil {
		t.Fatal(err)
	}
	h.waitAudio(17 * time.Second)
	// Simulate a crash: the capture dies and the process goes away without Stop.
	_ = h.src.Stop()
	crash()
	time.Sleep(50 * time.Millisecond)

	// Next launch on the same data directory.
	ctx2, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.start(ctx2)
	h.core.Uploader.Kick()
	m := h.waitState(spool.StateReady)
	if m.LastSeq[audio.TrackMic] < 2 {
		t.Fatalf("recovered meeting lost chunks: %v", m.LastSeq)
	}
}
