// Package app wires the client together: config, credentials, spool,
// recorder, uploader, API client and the processing on the device. The
// desktop UI (Wails) and the CLI both build on it, so they behave the same way.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"botless/client/internal/api"
	"botless/client/internal/archive"
	"botless/client/internal/audio"
	"botless/client/internal/audit"
	"botless/client/internal/auth"
	"botless/client/internal/config"
	"botless/client/internal/keystore"
	"botless/client/internal/ondevice"
	"botless/client/internal/policy"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"
	"botless/client/internal/uploader"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
)

// Version of the client, sent in the User-Agent. Releases set it at build time.
var Version = "0.2.0"

// Core is the headless client.
type Core struct {
	Dir       string
	Auth      *auth.Manager
	API       *api.Client
	Spool     *spool.Spool
	Recorder  *recorder.Recorder
	Uploader  *uploader.Uploader
	Archive   *archive.Archive
	Models    *ondevice.Store
	Engine    *ondevice.Engine
	Processor *ondevice.Processor
	Audit     *audit.Log
	Log       *slog.Logger

	keys keystore.Store

	mu       sync.Mutex
	config   config.Config
	personal Personal
	managed  policy.Policy
}

// Personal is what we remember about the user between launches, encrypted.
type Personal struct {
	ondevice.Personal
	// User is the last profile the backend sent, so that rules and settings
	// hold without a connection too.
	User *api.Me `json:"user,omitempty"`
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
	OnHeard   func(clientID string)
	// Speech and LLM replace the models on the device (tests).
	Speech func() (ondevice.Speech, error)
	LLM    func() (llm.Client, error)
	// Managed replaces the rules of the device management (tests).
	Managed *policy.Policy
}

// New builds the client. Call Run to start the background work.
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
	c := &Core{Dir: dir, Log: log, config: cfg, Audit: &audit.Log{Dir: filepath.Join(dir, "audit")}}
	if opts.Managed != nil {
		c.managed = *opts.Managed
	} else {
		c.managed = policy.Managed()
	}
	if c.managed.BackendURL != "" {
		c.config.BackendURL = c.managed.BackendURL
	}
	c.keys = opts.Store
	if c.keys == nil {
		if keystore.Usable() {
			c.keys = keystore.OS{}
		} else {
			log.Warn("OS credential store unavailable: secrets are kept in files (development only)")
			c.keys = &keystore.File{Dir: filepath.Join(dir, "secrets")}
		}
	}
	if c.Spool, err = spool.Open(filepath.Join(dir, "spool"), c.keys); err != nil {
		return nil, fmt.Errorf("open spool: %w", err)
	}
	if c.Archive, err = archive.Open(filepath.Join(dir, "archive"), c.Spool); err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	c.loadPersonal()

	httpClient := &http.Client{Timeout: 60 * time.Second}
	c.Auth = &auth.Manager{BaseURL: c.config.BackendURL, ClientID: cfg.OAuthClientID, Store: c.keys, HTTP: httpClient}
	c.API = &api.Client{
		BaseURL:   c.config.BackendURL,
		HTTP:      httpClient,
		Tokens:    c.Auth,
		UserAgent: fmt.Sprintf("BotlessDesktop/%s (%s; %s)", Version, runtime.GOOS, runtime.GOARCH),
	}
	onMeeting := func(m spool.Meeting) {
		switch m.State {
		case spool.StateReady:
			c.Audit.Write("meeting.ready", m.ClientID, where(m.Local))
		case spool.StateFailed:
			c.Audit.Write("meeting.failed", m.ClientID, where(m.Local))
		}
		if opts.OnMeeting != nil {
			opts.OnMeeting(m)
		}
	}
	c.Uploader = &uploader.Uploader{Spool: c.Spool, Backend: c.API, Log: log, OnUpdate: onMeeting}

	catalog, err := ondevice.BuiltIn()
	if err != nil {
		return nil, err
	}
	c.Models = &ondevice.Store{Dir: filepath.Join(dir, "models"), HTTP: &http.Client{}}
	c.Engine = &ondevice.Engine{Store: c.Models, Catalog: catalog, HW: ondevice.Detect(), Choose: c.choice}
	c.Processor = &ondevice.Processor{
		Spool: c.Spool, Archive: c.Archive, Speech: opts.Speech, LLM: opts.LLM, Log: log, OnUpdate: onMeeting, OnHeard: opts.OnHeard,
		Personal: func() ondevice.Personal { return c.Personal().Personal }, Sync: c.syncs,
	}
	if c.Processor.Speech == nil {
		c.Processor.Speech = c.Engine.Speech
	}
	if c.Processor.LLM == nil {
		c.Processor.LLM = c.Engine.LLM
	}

	newSource := opts.NewSource
	if newSource == nil {
		newSource = audio.NewDefaultSource
	}
	c.Recorder = &recorder.Recorder{
		Spool: c.Spool, Clock: opts.Clock, ChunkLength: cfg.ChunkLength(), OnLevels: opts.OnLevels, Log: log,
		NewSource: func() (audio.Source, error) {
			s, err := newSource()
			if err == nil && c.Config().CancelEcho {
				s = audio.CancelEcho(s)
			}
			return s, err
		},
		OnChunk: func() { c.Uploader.Kick(); c.Processor.Kick() },
	}
	c.recoverSpool()
	return c, nil
}

func where(local bool) string {
	if local {
		return "device"
	}
	return "cloud"
}

// Run starts the background work and blocks until ctx is cancelled.
// Meetings left in the spool by a previous run resume automatically.
func (c *Core) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, f := range []func(context.Context){c.Uploader.Run, c.Processor.Run, c.syncLoop} {
		wg.Go(func() { f(ctx) })
	}
	wg.Wait()
	c.Engine.Close()
}

// ---- settings ----

// Config returns the settings.
func (c *Core) Config() config.Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config
}

// SetConfig changes the settings.
func (c *Core) SetConfig(f func(*config.Config)) error {
	c.mu.Lock()
	x := c.config
	f(&x)
	x.BackendURL, x.OAuthClientID = c.config.BackendURL, c.config.OAuthClientID
	err := config.Save(c.Dir, x)
	if err == nil {
		c.config = x
	}
	c.mu.Unlock()
	c.Processor.Kick() // other models may be available now
	return err
}

const customKey = "custom-llm-key"

// SetCustomKey stores the key of the user's own model server.
func (c *Core) SetCustomKey(v string) error { return c.keys.Set(customKey, v) }

func (c *Core) choice() ondevice.Choice {
	cfg, p := c.Config(), c.Policy()
	ch := ondevice.Choice{ASR: cfg.ASRModel, LLM: cfg.LLM, CustomURL: cfg.CustomURL, CustomModel: cfg.CustomModel}
	if ch.LLM == "custom" {
		if p.DisableCustom || !p.AllowsModel("custom") && !p.AllowsModel(ch.CustomModel) {
			ch.LLM = ""
		} else {
			ch.CustomKey, _ = c.keys.Get(customKey)
		}
	}
	if len(p.Models) > 0 && ch.LLM != "custom" && ch.LLM != "none" && !p.AllowsModel(ch.LLM) {
		// The first allowed model on this computer, or none.
		ch.LLM = "none"
		for _, m := range c.Engine.Catalog.Here(ondevice.KindLLM) {
			if p.AllowsModel(m.ID) && c.Models.Installed(m) {
				ch.LLM = m.ID
			}
		}
		if ch.LLM == "none" && p.AllowsModel("apple") {
			ch.LLM = "apple"
		}
	}
	return ch
}

// Policy returns the rules in force: the company's device management and the
// team's settings, whichever is stricter.
func (c *Core) Policy() policy.Policy {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.personal.User == nil {
		return c.managed
	}
	return policy.Merge(c.managed, c.personal.User.Policy)
}

// Local decides where the next meeting is processed.
func (c *Core) Local() bool {
	switch c.Policy().Processing {
	case "local":
		return true
	case "cloud":
		return false
	}
	cfg := c.Config()
	switch cfg.Processing {
	case "local":
		return true
	case "cloud":
		return false
	}
	// Without an account there is no other place.
	return !c.Auth.SignedIn() || c.Engine.HW.Strong() && c.Engine.Ready()
}

func (c *Core) syncs() bool {
	return c.Config().SyncText && !c.Policy().DisableSync && c.Auth.SignedIn()
}

// ---- what we know of the user ----

func (c *Core) personalFile() string { return filepath.Join(c.Dir, "personal.bin") }

func (c *Core) loadPersonal() {
	b, err := os.ReadFile(c.personalFile())
	if err == nil {
		if b, err = c.Spool.Open(b, "personal"); err == nil {
			err = json.Unmarshal(b, &c.personal)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		c.Log.Warn("personal data unreadable", "err", err)
	}
}

// Personal returns what we know of the user.
func (c *Core) Personal() Personal {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.personal
	p.Me = meeting.Participant{Name: c.config.Name, Email: c.config.Email}
	p.SummaryLanguage, p.KeepVoices = c.config.SummaryLang, c.config.LocalVoices
	if u := p.User; u != nil {
		p.Me = meeting.Participant{Name: u.Name, Email: u.Email}
		p.SummaryLanguage, p.KeepVoices = u.Settings.SummaryLanguage, u.Settings.Voiceprints && !u.Policy.DisableVoices
	}
	if c.managed.DisableVoices {
		p.KeepVoices = false
	}
	if !p.KeepVoices {
		p.Voices = nil
	}
	p.Dictionary, p.Templates = slices.Clone(p.Dictionary), slices.Clone(p.Templates)
	return p
}

// SetPersonal changes what we know of the user.
func (c *Core) SetPersonal(f func(*Personal)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	x := c.personal
	x.Dictionary, x.Templates, x.Voices = slices.Clone(x.Dictionary), slices.Clone(x.Templates), slices.Clone(x.Voices)
	f(&x)
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	if b, err = c.Spool.Seal(b, "personal"); err != nil {
		return err
	}
	file := c.personalFile()
	if err := os.WriteFile(file+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		return err
	}
	c.personal = x
	return nil
}

// Refresh asks the backend for the profile, the dictionary and the templates.
func (c *Core) Refresh(ctx context.Context) error {
	me, err := c.API.Me(ctx)
	if err != nil {
		return err
	}
	var words struct {
		Items []struct {
			Word     string   `json:"word"`
			Replaces []string `json:"replaces"`
		} `json:"items"`
	}
	var templates struct {
		Items []json.RawMessage `json:"items"`
	}
	werr := c.API.Do(ctx, http.MethodGet, "/v1/dictionary", nil, &words)
	terr := c.API.Do(ctx, http.MethodGet, "/v1/templates", nil, &templates)
	return c.SetPersonal(func(p *Personal) {
		if p.User != nil && p.User.ID != me.ID {
			p.Voices = nil // somebody else signed in
		}
		p.User = me
		if werr == nil {
			p.Dictionary = nil
			for _, w := range words.Items {
				p.Dictionary = append(p.Dictionary, entry(w.Word, w.Replaces))
			}
		}
		if terr == nil {
			p.Templates = nil
			for _, t := range templates.Items {
				if x, ok := customTemplate(t); ok {
					p.Templates = append(p.Templates, x)
				}
			}
		}
	})
}

// SignOut forgets the account. The rules of the team go with it; those of the
// device management stay.
func (c *Core) SignOut(ctx context.Context) error {
	err := c.Auth.Logout(ctx)
	if perr := c.SetPersonal(func(p *Personal) { p.User = nil }); err == nil {
		err = perr
	}
	return err
}

// ---- local meetings: copy in the account, retention ----

func (c *Core) syncLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		c.SyncPending(ctx)
		c.expire()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SyncPending sends the text of the local meetings that changed.
func (c *Core) SyncPending(ctx context.Context) {
	if !c.syncs() {
		return
	}
	for _, r := range c.Archive.List() {
		if r.Pending && ctx.Err() == nil {
			if _, err := c.Sync(ctx, r.ID); err != nil {
				c.Log.Warn("sync", "meeting", r.ClientID, "err", err)
				var e *api.Error
				if !asAPI(err, &e) || e.Retryable() {
					return // no connection: later
				}
				_, _ = c.Archive.Update(r.ID, func(x *archive.Record) error { x.Pending = false; return nil })
			}
		}
	}
}

// Sync sends the text of a local meeting to the account. The audio stays here.
func (c *Core) Sync(ctx context.Context, id string) (archive.Record, error) {
	r, err := c.Archive.Get(id)
	if err != nil {
		return r, err
	}
	in := map[string]any{"title": r.Title, "started_at": r.StartedAt, "ended_at": r.EndedAt, "duration_ms": r.DurationMs, "platform": r.Platform, "template": r.Template,
		"participants": r.Participants, "notes": r.Notes, "summary": r.Summary, "transcript": r.Transcript}
	var m api.Meeting
	if err := c.API.Do(ctx, http.MethodPut, "/v1/local_meetings/"+r.ClientID, in, &m); err != nil {
		return r, err
	}
	c.Audit.Write("meeting.synced", r.ClientID, "text")
	return c.Archive.Update(id, func(x *archive.Record) error {
		x.RemoteID, x.Pending = m.ID, false
		return nil
	})
}

// expire applies the retention the company asks for.
func (c *Core) expire() {
	days := c.Policy().RetentionDays
	if days <= 0 {
		return
	}
	limit := time.Now().AddDate(0, 0, -days)
	for _, r := range c.Archive.List() {
		if r.StartedAt.Before(limit) && c.Archive.Delete(r.ID) == nil {
			c.Audit.Write("meeting.expired", r.ClientID, "")
		}
	}
}

// ---- recovery ----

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

// External says whether somebody outside the company takes part.
func (c *Core) External(people []meeting.Participant) bool {
	var emails []string
	for _, p := range people {
		emails = append(emails, strings.TrimSpace(p.Email))
	}
	return c.Policy().External(c.Personal().Me.Email, emails)
}
