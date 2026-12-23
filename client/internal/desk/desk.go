// Package desk is the desktop client without its window: it decides when to
// record and where to process, watches calls and calendar, and serves the
// interface over HTTP. The Wails application and the tests plug a Shell into it.
package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"botless/client/internal/api"
	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/auth"
	"botless/client/internal/autostop"
	"botless/client/internal/config"
	"botless/client/internal/detect"
	"botless/client/internal/ondevice"
	"botless/client/internal/policy"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
)

// Events for the interface.
const (
	EventState   = "state"   // State
	EventLevels  = "levels"  // recorder.Levels
	EventReady   = "ready"   // {id, title}
	EventLive    = "live"    // {}: new words were heard
	EventModels  = "models"  // progress of a download
	EventLibrary = "library" // {}: a list changed
	EventOpen    = "open"    // {path}: show this page
	EventDictate = "dictate" // {state: recording|working|done|error, text}
)

// Notification shown by the system. Action is the label of its button.
type Notification struct {
	Title, Body, Action string
	OnAction            func()
}

// Shell is what the desktop offers.
type Shell interface {
	Emit(event string, data any)
	Notify(Notification)
	OpenURL(string) error
	Copy(string) bool
	PickFile(title string, extensions []string) (string, error)
	PickFolder(title string) (string, error)
	Show()
	SetAutoStart(bool) error
	// BindKey sets the global shortcut; f nil removes it.
	BindKey(key string, f func()) error
}

// Desk is the controller.
type Desk struct {
	update *Update // guarded by mu
	Core   *app.Core
	Shell  Shell
	Log    *slog.Logger

	mu          sync.Mutex
	autoStarted bool          // the current recording started from a detected call
	detected    *DetectedCall // a call detected but not yet recorded
	inCall      bool          // the detector currently sees a call
	cancelStop  func()        // cancels the pending automatic stop
	agenda      []Event
	reminded    map[string]bool
	downloads   map[string]*download
	chats       map[string]*localChat
	dictation   *dictation
	library     *library
	ctx         context.Context
}

// DetectedCall is a call the detector found.
type DetectedCall struct {
	Platform string `json:"platform"` // contract value; "other" when unknown
	App      string `json:"app"`      // e.g. "Google Chrome", "Microsoft Teams"
	Browser  bool   `json:"browser"`
}

// Pending is a meeting still on this computer: uploading, waiting for the
// summary, or failed.
type Pending struct {
	ClientID  string    `json:"client_id"`
	ServerID  string    `json:"server_id,omitempty"`
	Title     string    `json:"title"`
	State     string    `json:"state"`
	StartedAt time.Time `json:"started_at"`
	Local     bool      `json:"local"`
	Percent   int       `json:"percent"`
	Error     string    `json:"error,omitempty"`
}

// State is everything the interface needs to draw itself.
type State struct {
	SignedIn  bool            `json:"signed_in"`
	User      *api.Me         `json:"user,omitempty"`
	Policy    policy.Policy   `json:"policy"`
	Config    config.Config   `json:"config"`
	Recorder  recorder.Status `json:"recorder"`
	Pending   []Pending       `json:"pending"`
	Detected  *DetectedCall   `json:"detected_call,omitempty"`
	Next      *Event          `json:"next_event,omitempty"`
	Local     bool            `json:"local"`     // where the next meeting is processed
	Ready     bool            `json:"asr_ready"` // speech models installed
	Dictating bool            `json:"dictating"`
	Backend   string          `json:"backend_url"`
	Version   string          `json:"version"`
	Outdated  bool            `json:"outdated"` // below the minimum the company allows
	Update    *Update         `json:"update,omitempty"`
}

// New prepares the controller. OnMeeting, OnLevels and OnHeard have to be
// called by the core, which is created first.
func New(core *app.Core, shell Shell, log *slog.Logger) *Desk {
	d := &Desk{Core: core, Shell: shell, Log: log, reminded: map[string]bool{}, downloads: map[string]*download{}, chats: map[string]*localChat{}, ctx: context.Background()}
	d.library = &library{core: core, log: log}
	return d
}

// Run starts the background work.
func (d *Desk) Run(ctx context.Context) {
	d.mu.Lock()
	d.ctx = ctx
	d.mu.Unlock()
	go d.Core.Run(ctx)
	go d.watchCalls(ctx)
	go d.tick(ctx)
	go d.watchCalendar(ctx)
	go d.watchUpdates(ctx)
	d.applyShortcut()
	if d.Core.Auth.SignedIn() {
		if err := d.Core.Refresh(ctx); err != nil {
			d.Log.Warn("could not load the profile", "err", err)
		}
	}
	d.EmitState()
}

func (d *Desk) context() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ctx
}

// State returns the current state.
func (d *Desk) State() State {
	p := d.Core.Policy()
	st := State{
		SignedIn: d.Core.Auth.SignedIn(), User: d.Core.Personal().User, Policy: p, Config: d.Core.Config(), Recorder: d.Core.Recorder.Status(), Pending: []Pending{},
		Local: d.Core.Local(), Ready: d.Core.Engine.Ready(), Backend: d.Core.API.BaseURL, Version: app.Version, Outdated: policy.Older(app.Version, p.MinimumVersion),
	}
	d.mu.Lock()
	st.Detected, st.Dictating = d.detected, d.dictation != nil
	if !p.DisableUpdates {
		st.Update = d.update
	}
	now := time.Now()
	for i := range d.agenda {
		if e := d.agenda[i]; e.End.After(now) && e.Start.Before(now.Add(12*time.Hour)) {
			st.Next = &e
			break
		}
	}
	d.mu.Unlock()
	list, err := d.Core.Spool.Meetings()
	if err != nil {
		return st
	}
	for _, m := range list {
		if m.State == spool.StateRecording || m.State == spool.StateReady {
			continue // shown elsewhere: the recording card, or the library
		}
		st.Pending = append(st.Pending, Pending{m.ClientID, m.ServerID, m.Title, string(m.State), m.StartedAt, m.Local, m.Percent, m.Error})
	}
	return st
}

// EmitState redraws the interface.
func (d *Desk) EmitState() { d.Shell.Emit(EventState, d.State()) }

// ---- recording ----

// Start describes a recording to start.
type Start struct {
	Title        string                `json:"title"`
	Platform     string                `json:"platform"`
	Template     string                `json:"template"`
	Language     string                `json:"language"`
	EventID      string                `json:"event_id"`
	Participants []meeting.Participant `json:"participants"`
	// Notified: the user said that the participants know.
	Notified bool `json:"notified"`
}

// Problem is an error with a code the interface knows.
type Problem struct {
	Code, Message string
}

func (p *Problem) Error() string { return p.Message }

// StartRecording begins recording.
func (d *Desk) StartRecording(in Start) error {
	p, cfg := d.Core.Policy(), d.Core.Config()
	detection := "manual"
	d.mu.Lock()
	if in.Platform == "" && d.detected != nil {
		in.Platform, detection = d.detected.Platform, "auto"
	} else if in.Platform != "in_person" && d.inCall {
		detection = "auto" // started by hand during a call the detector sees: still stop with it
	}
	d.mu.Unlock()
	if in.Platform == "" {
		in.Platform = "other"
	}
	if e := d.event(in); e != nil {
		if in.Title == "" {
			in.Title = e.Title
		}
		if in.Participants == nil {
			in.Participants = e.Participants
		}
		in.EventID = e.ID
		if in.Platform == "other" && e.Platform != "" {
			in.Platform = e.Platform
		}
	}
	local := d.Core.Local()
	switch {
	case policy.Older(app.Version, p.MinimumVersion):
		return &Problem{"outdated", "La tua azienda richiede una versione più recente di Botless: aggiornalo per registrare."}
	case p.BlockExternal && d.Core.External(in.Participants):
		return &Problem{"policy_violation", "La tua azienda non consente di registrare riunioni con persone esterne."}
	case !local && !d.Core.Auth.SignedIn():
		return &Problem{"signed_out", "Accedi per elaborare le riunioni nel cloud, o scegli l'elaborazione sul computer."}
	case p.RequireNotice && !in.Notified:
		return &Problem{"notice_required", "La tua azienda chiede di avvisare i partecipanti prima di registrare."}
	}
	me := d.Core.Personal().User
	if in.Language == "" {
		if in.Language = cfg.LanguageHint; me != nil && me.Settings.DefaultLanguage != "" {
			in.Language = me.Settings.DefaultLanguage
		}
	}
	if in.Template == "" {
		if in.Template = cfg.Template; me != nil && me.Settings.DefaultTemplate != "" {
			in.Template = me.Settings.DefaultTemplate
		}
	}
	m, err := d.Core.Recorder.Start(recorder.StartOptions{Title: strings.TrimSpace(in.Title), Platform: in.Platform, Detection: detection, LanguageHint: in.Language, Template: in.Template,
		CalendarEventID: in.EventID, Participants: in.Participants, Local: local})
	if err != nil {
		return err
	}
	d.Core.Audit.Write("recording.start", m.ClientID, map[bool]string{true: "device", false: "cloud"}[local])
	d.mu.Lock()
	d.autoStarted = detection == "auto"
	d.detected = nil
	d.mu.Unlock()
	if cfg.PostNotice && in.Platform != "in_person" && !in.Notified {
		go d.postNotice(in.Platform, in.Title, m.ClientID)
	}
	d.EmitState()
	return nil
}

// event finds the calendar entry of a recording that starts now.
func (d *Desk) event(in Start) *Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for i := range d.agenda {
		e := d.agenda[i]
		if in.EventID != "" {
			if e.ID == in.EventID {
				return &e
			}
			continue
		}
		if in.Title == "" && in.Platform != "in_person" && now.After(e.Start.Add(-10*time.Minute)) && now.Before(e.End) && (e.Platform == "" || in.Platform == "other" || e.Platform == in.Platform) {
			return &e
		}
	}
	return nil
}

// StopRecording ends the recording.
func (d *Desk) StopRecording() error {
	defer d.EmitState()
	m, err := d.Core.Recorder.Stop()
	d.mu.Lock()
	d.autoStarted = false
	d.mu.Unlock()
	if err == nil {
		d.Core.Audit.Write("recording.stop", m.ClientID, "")
		d.Core.Processor.Kick()
	}
	return err
}

// Discard ends the recording and deletes it everywhere.
func (d *Desk) Discard(ctx context.Context) error {
	defer d.EmitState()
	m, err := d.Core.Recorder.Discard()
	if err != nil {
		return err
	}
	d.Core.Audit.Write("recording.discard", m.ClientID, "")
	if m.ServerID != "" {
		return d.Core.API.DeleteMeeting(ctx, m.ServerID)
	}
	return nil
}

// Retry processes a failed meeting again.
func (d *Desk) Retry(ctx context.Context, clientID string) error {
	m, err := d.Core.Spool.Update(clientID, func(m *spool.Meeting) error {
		if m.State != spool.StateFailed {
			return &Problem{"not_ready", "La riunione è già in elaborazione."}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !m.Local && m.ServerID != "" {
		if err := d.Core.API.Do(ctx, "POST", "/v1/meetings/"+m.ServerID+"/retry", nil, nil); err != nil {
			return err
		}
	}
	next := spool.StateFinalizing
	if !m.Local && m.ServerID != "" {
		next = spool.StateProcessing
	}
	_, err = d.Core.Spool.Update(clientID, func(m *spool.Meeting) error { m.State, m.Error = next, ""; return nil })
	d.Core.Processor.Kick()
	d.Core.Uploader.Kick()
	d.EmitState()
	return err
}

// ---- hooks of the core ----

// OnMeeting follows the processing of a meeting.
func (d *Desk) OnMeeting(m spool.Meeting) {
	d.EmitState()
	switch m.State {
	case spool.StateReady:
		d.Shell.Emit(EventReady, map[string]string{"id": m.ServerID, "title": m.Title})
		d.Shell.Emit(EventLibrary, map[string]string{})
		id := m.ServerID
		d.Shell.Notify(Notification{Title: "Riassunto pronto", Body: m.Title, Action: "Apri", OnAction: func() { d.open("/m/" + id) }})
		go func() {
			d.mirror(d.context(), id)
			if m.Local {
				d.Core.SyncPending(d.context())
			}
		}()
	case spool.StateFailed:
		d.Shell.Notify(Notification{Title: "Riunione non elaborata", Body: m.Title + ": " + m.Error})
	}
}

// OnLevels moves the meters.
func (d *Desk) OnLevels(l recorder.Levels) { d.Shell.Emit(EventLevels, l) }

// OnHeard refreshes the live transcript.
func (d *Desk) OnHeard(string) { d.Shell.Emit(EventLive, map[string]string{}) }

func (d *Desk) open(path string) {
	d.Shell.Show()
	d.Shell.Emit(EventOpen, map[string]string{"path": path})
}

// ---- calls ----

func (d *Desk) watchCalls(ctx context.Context) {
	events := make(chan detect.Event, 4)
	go (&detect.Detector{}).Run(ctx, events)
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-events:
			d.OnCall(e)
		}
	}
}

// OnCall reacts to a call that starts or ends.
func (d *Desk) OnCall(e detect.Event) {
	if !d.Core.Config().AutoDetectCalls || d.Core.Policy().DisableDetect {
		return
	}
	recording := d.Core.Recorder.Status().State != recorder.StateIdle
	d.mu.Lock()
	auto := d.autoStarted
	d.inCall = e.Started
	if e.Started && !recording {
		d.detected = &DetectedCall{Platform: e.Platform, App: e.App, Browser: e.Browser}
	}
	if !e.Started {
		d.detected = nil
	}
	if d.cancelStop != nil {
		d.cancelStop() // the call came back (or ended again): start over
		d.cancelStop = nil
	}
	d.mu.Unlock()

	switch {
	case e.Started && !recording:
		if d.Core.Config().AutoRecord {
			if err := d.StartRecording(Start{}); err == nil {
				d.Shell.Notify(Notification{Title: callTitle(e), Body: "Botless sta registrando.", Action: "Interrompi", OnAction: func() { _ = d.StopRecording() }})
				return
			}
		}
		d.Shell.Notify(Notification{Title: callTitle(e), Body: "Vuoi registrare questa riunione?", Action: "Registra", OnAction: func() { d.startFromNotification(Start{}) }})
	case !e.Started && recording && auto:
		d.stopWhenQuiet()
	case !e.Started && recording:
		// A recording started by hand (an in-person meeting, for example) is
		// never stopped by us: just ask.
		d.Shell.Notify(Notification{Title: "La call sembra terminata", Body: "Se la riunione è finita, interrompi la registrazione.", Action: "Interrompi", OnAction: func() { _ = d.StopRecording() }})
	}
	d.EmitState()
}

func (d *Desk) startFromNotification(in Start) {
	if err := d.StartRecording(in); err != nil {
		d.Shell.Show()
		d.Shell.Emit(EventOpen, map[string]string{"path": "/", "error": Friendly(err).Message, "code": Friendly(err).Code})
	}
}

// stopWhenQuiet ends the recording of a call that is over (PRD, journey step
// 5), once the other participants are silent too.
func (d *Desk) stopWhenQuiet() {
	id := d.Core.Recorder.Status().MeetingID
	ctx, cancel := context.WithCancel(d.context())
	d.mu.Lock()
	d.cancelStop = cancel
	d.mu.Unlock()
	go func() {
		defer cancel()
		if !(autostop.Stopper{QuietFor: d.Core.Recorder.SystemQuietFor}).Wait(ctx) {
			return
		}
		if d.Core.Recorder.Status().MeetingID != id {
			return // stopped by hand meanwhile
		}
		if err := d.StopRecording(); err != nil {
			d.Log.Error("auto stop", "err", err)
			return
		}
		d.Shell.Notify(Notification{Title: "Registrazione terminata", Body: "La call è finita: il riassunto arriva tra poco."})
	}()
}

func callTitle(e detect.Event) string {
	names := map[string]string{"zoom": "Zoom", "google_meet": "Google Meet", "teams": "Microsoft Teams", "webex": "Webex", "slack": "Slack"}
	if n, ok := names[e.Platform]; ok {
		return "Call " + n + " rilevata"
	}
	if e.App != "" {
		return "Call rilevata in " + e.App
	}
	return "Call rilevata"
}

// tick refreshes the clock on screen while recording.
func (d *Desk) tick(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if d.Core.Recorder.Status().State != recorder.StateIdle {
				d.EmitState()
			}
		}
	}
}

// ---- calendar ----

// Event of the calendar, as in GET /v1/calendar/events.
type Event struct {
	ID           string                `json:"id"`
	Provider     string                `json:"provider"`
	Title        string                `json:"title"`
	Start        time.Time             `json:"start"`
	End          time.Time             `json:"end"`
	Participants []meeting.Participant `json:"participants"`
	JoinURL      string                `json:"join_url,omitempty"`
	Platform     string                `json:"platform,omitempty"`
}

func (d *Desk) watchCalendar(ctx context.Context) {
	fetched := time.Time{}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		if time.Since(fetched) > 3*time.Minute && d.Core.Auth.SignedIn() {
			fetched = time.Now()
			d.LoadCalendar(ctx)
		}
		d.Remind(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// LoadCalendar reads the next day of the calendar.
func (d *Desk) LoadCalendar(ctx context.Context) {
	var out struct {
		Items []Event `json:"items"`
	}
	from := time.Now().Add(-4 * time.Hour).UTC()
	path := "/v1/calendar/events?from=" + from.Format(time.RFC3339) + "&to=" + from.Add(40*time.Hour).Format(time.RFC3339)
	if err := d.Core.API.Do(ctx, "GET", path, nil, &out); err != nil {
		d.Log.Debug("calendar", "err", err)
		return
	}
	slices.SortFunc(out.Items, func(a, b Event) int { return a.Start.Compare(b.Start) })
	d.mu.Lock()
	d.agenda = out.Items
	d.mu.Unlock()
}

// Remind notifies the meetings that start within a minute.
func (d *Desk) Remind(now time.Time) {
	if !d.Core.Config().Reminders {
		return
	}
	d.mu.Lock()
	var due []Event
	for _, e := range d.agenda {
		key := e.ID + e.Start.String()
		if left := e.Start.Sub(now); left <= time.Minute && left > -2*time.Minute && !d.reminded[key] {
			d.reminded[key] = true
			due = append(due, e)
		}
	}
	d.mu.Unlock()
	if d.Core.Recorder.Status().State != recorder.StateIdle {
		return
	}
	for _, e := range due {
		n := Notification{Title: e.Title, Body: "Inizia alle " + e.Start.Local().Format("15:04"), Action: "Registra"}
		if e.JoinURL != "" {
			n.Action = "Partecipa e registra"
		}
		n.OnAction = func() { d.Join(e) }
		d.Shell.Notify(n)
	}
}

// Join opens the link of a meeting and records it.
func (d *Desk) Join(e Event) {
	if e.JoinURL != "" {
		if err := d.Shell.OpenURL(e.JoinURL); err != nil {
			d.Log.Warn("open the link", "err", err)
		}
	}
	d.startFromNotification(Start{EventID: e.ID, Platform: e.Platform})
}

// ---- errors ----

// Friendly turns an error into something to show.
func Friendly(err error) *Problem {
	var p *Problem
	var e *api.Error
	switch {
	case errors.As(err, &p):
		return p
	case errors.As(err, &e):
		return &Problem{e.Body.Code, e.Body.Message}
	case errors.Is(err, recorder.ErrBusy):
		return &Problem{"busy", "C'è già una registrazione in corso."}
	case errors.Is(err, recorder.ErrNoneActive):
		return &Problem{"idle", "Nessuna registrazione in corso."}
	case errors.Is(err, audio.ErrDevice):
		return &Problem{"audio_device", "Non riesco ad accedere all'audio: controlla che Botless abbia il permesso per microfono e audio di sistema nelle impostazioni di privacy del computer."}
	case errors.Is(err, auth.ErrNotSignedIn):
		return &Problem{"unauthorized", "Accedi per usare questa funzione."}
	case errors.Is(err, ondevice.ErrNotInstalled):
		return &Problem{"models_missing", "Scarica prima i modelli dalle impostazioni."}
	case errors.Is(err, llm.ErrRefused):
		return &Problem{"llm_error", "Il modello non ha voluto rispondere."}
	case errors.Is(err, context.DeadlineExceeded):
		return &Problem{"unavailable", "Ci sta mettendo troppo: riprova."}
	}
	return &Problem{"internal", fmt.Sprintf("Qualcosa non ha funzionato: %v", err)}
}
