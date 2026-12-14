// Package app wires the client together: config, credentials, spool,
// recorder, uploader and API client. The desktop UI (Wails) and the CLI both
// build on it, so they behave the same way.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"time"

	"botless/client/internal/api"
	"botless/client/internal/audio"
	"botless/client/internal/auth"
	"botless/client/internal/config"
	"botless/client/internal/keystore"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"
	"botless/client/internal/uploader"
)

// Version of the client, sent in the User-Agent.
const Version = "0.1.0"

// Core is the headless client.
type Core struct {
	Config   config.Config
	Dir      string
	Auth     *auth.Manager
	API      *api.Client
	Spool    *spool.Spool
	Recorder *recorder.Recorder
	Uploader *uploader.Uploader
	Log      *slog.Logger
}

// Options customizes New.
type Options struct {
	Dir       string                       // data directory; default config.Dir()
	Store     keystore.Store               // default: OS credential store, file fallback
	NewSource func() (audio.Source, error) // default audio.NewDefaultSource
	Clock     audio.Clock
	Log       *slog.Logger
	// OnMeeting is called when a spooled meeting changes state.
	OnMeeting func(spool.Meeting)
	OnLevels  func(recorder.Levels)
}

// New builds the client. Call Run to start the background uploader.
func New(opts Options) (*Core, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	dir := opts.Dir
	if dir == "" {
		d, err := config.Dir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	store := opts.Store
	if store == nil {
		if keystore.Usable() {
			store = keystore.OS{}
		} else {
			log.Warn("OS credential store unavailable: secrets are kept in files (development only)")
			store = &keystore.File{Dir: filepath.Join(dir, "secrets")}
		}
	}
	sp, err := spool.Open(filepath.Join(dir, "spool"), store)
	if err != nil {
		return nil, fmt.Errorf("open spool: %w", err)
	}
	httpClient := &http.Client{Timeout: 60 * time.Second}
	am := &auth.Manager{BaseURL: cfg.BackendURL, ClientID: cfg.OAuthClientID, Store: store, HTTP: httpClient}
	client := &api.Client{
		BaseURL:   cfg.BackendURL,
		HTTP:      httpClient,
		Tokens:    am,
		UserAgent: fmt.Sprintf("BotlessDesktop/%s (%s; %s)", Version, runtime.GOOS, runtime.GOARCH),
	}
	up := &uploader.Uploader{Spool: sp, Backend: client, Log: log, OnUpdate: opts.OnMeeting}
	newSource := opts.NewSource
	if newSource == nil {
		newSource = audio.NewDefaultSource
	}
	rec := &recorder.Recorder{
		Spool: sp, NewSource: newSource, Clock: opts.Clock, ChunkLength: cfg.ChunkLength(),
		OnChunk: up.Kick, OnLevels: opts.OnLevels, Log: log,
	}
	c := &Core{Config: cfg, Dir: dir, Auth: am, API: client, Spool: sp, Recorder: rec, Uploader: up, Log: log}
	c.recoverSpool()
	return c, nil
}

// Run starts the background uploader and blocks until ctx is cancelled.
// Meetings left in the spool by a previous run resume automatically.
func (c *Core) Run(ctx context.Context) {
	c.Uploader.Run(ctx)
}

// recoverSpool closes meetings that were still "recording" when the previous
// run ended (crash, forced quit), keeping what was saved. It runs in New,
// before any new recording can start.
func (c *Core) recoverSpool() {
	meetings, err := c.Spool.Meetings()
	if err != nil {
		return
	}
	for _, m := range meetings {
		switch m.State {
		case spool.StateRecording:
			c.recoverInterrupted(m)
		case spool.StateReady:
			_ = c.Spool.DeleteMeeting(m.ClientID) // left over if we quit right after it became ready
		}
	}
}

func (c *Core) recoverInterrupted(m spool.Meeting) {
	if len(m.LastSeq) == 0 {
		// Nothing was saved before the interruption.
		_ = c.Spool.DeleteMeeting(m.ClientID)
		return
	}
	c.Log.Warn("closing a meeting interrupted by a crash or a forced quit", "meeting", m.ClientID)
	_, _ = c.Spool.Update(m.ClientID, func(x *spool.Meeting) error {
		for _, t := range audio.Tracks {
			if _, ok := x.LastSeq[t]; !ok {
				x.LastSeq[t] = -1
			}
		}
		x.State = spool.StateFinalizing
		x.EndedAt = time.Now().UTC()
		return nil
	})
}
