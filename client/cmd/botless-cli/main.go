// Command botless-cli drives the client without the desktop UI: sign in,
// record (from the real devices or from a synthetic source), upload, and
// print the summary. It is the quickest way to test the client against a
// backend, real or mock.
//
//	go run ./cmd/mockbackend &
//	go run ./cmd/botless-cli -synthetic -speed 20 -duration 2m
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/auth"
	"botless/client/internal/keystore"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/wav"
)

func main() {
	dir := flag.String("dir", filepath.Join(os.TempDir(), "botless-cli"), "data directory")
	synthetic := flag.Bool("synthetic", false, "use generated tones instead of the audio devices")
	play := flag.String("play", "", "with -synthetic: folder with mic.wav and system.wav to play instead of tones")
	speed := flag.Float64("speed", 1, "with -synthetic: how many times faster than real time")
	duration := flag.Duration("duration", time.Minute, "recording length (audio time); Ctrl-C stops earlier")
	title := flag.String("title", "Prova da CLI", "meeting title")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ready := make(chan spool.Meeting, 4)
	opts := app.Options{
		Dir:   *dir,
		Store: &keystore.File{Dir: filepath.Join(*dir, "secrets")},
		Log:   log,
		OnMeeting: func(m spool.Meeting) {
			log.Info("meeting update", "state", m.State, "server_id", m.ServerID)
			if m.State == spool.StateReady || m.State == spool.StateFailed {
				ready <- m
			}
		},
	}
	var clock audio.Clock
	if *synthetic {
		clock = audio.NewScaledClock(*speed)
		opts.Clock = clock
		opts.NewSource = func() (audio.Source, error) {
			src := &audio.Synthetic{Clock: clock, SystemGaps: true}
			if *play != "" {
				src.Play = map[audio.Track][]int16{}
				for _, tr := range audio.Tracks {
					b, err := os.ReadFile(filepath.Join(*play, string(tr)+".wav"))
					if err != nil {
						return nil, err
					}
					if src.Play[tr], err = wav.Decode(b); err != nil {
						return nil, err
					}
				}
			}
			return src, nil
		}
	}
	core, err := app.New(opts)
	if err != nil {
		fatal(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if !core.Auth.SignedIn() {
		// A CLI has no browser to hand: follow the authorize redirect ourselves.
		// This only works with the mock backend, which signs in without a form.
		err := core.Auth.Login(ctx, func(u string) error {
			fmt.Fprintln(os.Stderr, "sign-in URL:", u)
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			return resp.Body.Close()
		})
		if err != nil {
			fatal(fmt.Errorf("sign in: %w", err))
		}
	}
	me, err := core.API.Me(ctx)
	if err != nil {
		fatal(err)
	}
	log.Info("signed in", "user", me.Email, "plan", me.Plan)

	runCtx, stopRun := context.WithCancel(context.Background())
	go core.Run(runCtx)
	defer stopRun()

	m, err := core.Recorder.Start(recorder.StartOptions{Title: *title, Platform: "other", Detection: "manual"})
	if err != nil {
		fatal(err)
	}
	log.Info("recording", "meeting", m.ClientID, "duration", *duration)

	deadline := time.NewTicker(50 * time.Millisecond)
	noted := false
	for done := false; !done; {
		select {
		case <-ctx.Done():
			done = true
		case <-deadline.C:
			el := time.Duration(core.Recorder.Status().ElapsedMs) * time.Millisecond
			if !noted && el > *duration/2 {
				noted = true
				_ = core.Recorder.AddNote("Nota di prova a metà riunione")
			}
			done = el >= *duration
		}
	}
	m, err = core.Recorder.Stop()
	if err != nil {
		fatal(err)
	}
	log.Info("stopped; waiting for the summary", "duration_ms", m.DurationMs, "last_seq", m.LastSeq)

	select {
	case m = <-ready:
	case <-time.After(5 * time.Minute):
		fatal(errors.New("timed out waiting for the summary"))
	}
	if m.State == spool.StateFailed {
		fatal(errors.New("processing failed: " + m.Error))
	}
	sum, err := core.API.GetSummary(context.Background(), m.ServerID)
	if err != nil {
		fatal(err)
	}
	out, _ := json.MarshalIndent(sum, "", "  ")
	fmt.Println(string(out))
}

func fatal(err error) {
	if errors.Is(err, auth.ErrNotSignedIn) {
		err = errors.New("not signed in")
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
