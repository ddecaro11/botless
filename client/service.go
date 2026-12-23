package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"botless/client/internal/api"
	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/auth"
	"botless/client/internal/autostop"
	"botless/client/internal/detect"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"
)

// Events sent to the frontend.
const (
	EventState        = "state"         // AppState
	EventLevels       = "levels"        // recorder.Levels
	EventCallDetected = "call-detected" // {platform}
	EventMeetingReady = "meeting-ready" // {server_id, title}
)

// RecorderService is the API the frontend calls (Call.ByName("main.RecorderService.<Method>")).
type RecorderService struct {
	core   *app.Core
	app    *application.App
	window *application.WebviewWindow
	notify *notifications.NotificationService
	log    *slog.Logger

	mu           sync.Mutex
	me           *api.Me
	autoStarted  bool          // the current recording started from a detected call
	detectedCall *DetectedCall // a call detected but not yet recorded
	inCall       bool          // the detector currently sees a call
	cancelStop   func()        // cancels the pending automatic stop

	tray      *application.SystemTray
	trayMenu  *application.Menu
	trayState *application.MenuItem
	trayStart *application.MenuItem
}

// AppState is everything the UI needs to draw itself.
type AppState struct {
	SignedIn       bool             `json:"signed_in"`
	User           *api.Me          `json:"user,omitempty"`
	Recorder       recorder.Status  `json:"recorder"`
	Pending        []PendingMeeting `json:"pending"`
	DetectedCall   *DetectedCall    `json:"detected_call,omitempty"`
	ConsentMessage string           `json:"consent_message"`
	BackendURL     string           `json:"backend_url"`
}

// DetectedCall is a call the detector found.
type DetectedCall struct {
	Platform string `json:"platform"` // contract value; "other" when unknown
	App      string `json:"app"`      // e.g. "Google Chrome", "Microsoft Teams"
	Browser  bool   `json:"browser"`
}

// PendingMeeting is a meeting still on this computer (uploading, waiting for
// the summary, or failed).
type PendingMeeting struct {
	ClientID  string    `json:"client_id"`
	ServerID  string    `json:"server_id,omitempty"`
	Title     string    `json:"title"`
	State     string    `json:"state"`
	StartedAt time.Time `json:"started_at"`
	Error     string    `json:"error,omitempty"`
}

// ServiceStartup runs when the app starts.
func (s *RecorderService) ServiceStartup(ctx context.Context, _ application.ServiceOptions) error {
	go s.core.Run(ctx)
	if s.core.Config.AutoDetectCalls {
		go s.watchCalls(ctx)
	}
	go s.tick(ctx)
	go func() {
		if _, err := s.notify.RequestNotificationAuthorization(); err != nil {
			s.log.Warn("notifications unavailable", "err", err)
		}
		if s.core.Auth.SignedIn() {
			s.refreshMe(ctx)
		}
		s.emitState()
	}()
	return nil
}

// ---- methods called by the frontend ----

// State returns the current state.
func (s *RecorderService) State() AppState {
	st := AppState{
		SignedIn:       s.core.Auth.SignedIn(),
		Recorder:       s.core.Recorder.Status(),
		ConsentMessage: s.core.Config.ConsentMessage,
		BackendURL:     s.core.Config.BackendURL,
		Pending:        []PendingMeeting{},
	}
	s.mu.Lock()
	st.User, st.DetectedCall = s.me, s.detectedCall
	s.mu.Unlock()
	if meetings, err := s.core.Spool.Meetings(); err == nil {
		for _, m := range meetings {
			if m.State == spool.StateRecording || m.State == spool.StateReady {
				continue // shown elsewhere: the recording card, or the recent meetings
			}
			st.Pending = append(st.Pending, PendingMeeting{
				ClientID: m.ClientID, ServerID: m.ServerID, Title: m.Title,
				State: string(m.State), StartedAt: m.StartedAt, Error: m.Error,
			})
		}
	}
	return st
}

// SignIn opens the browser for sign-in and waits for it to complete.
func (s *RecorderService) SignIn(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := s.core.Auth.Login(ctx, s.app.Browser.OpenURL); err != nil {
		return err
	}
	s.refreshMe(ctx)
	s.core.Uploader.Kick() // meetings recorded while signed out can go now
	s.showWindow()
	s.emitState()
	return nil
}

// SignOut forgets the session.
func (s *RecorderService) SignOut(ctx context.Context) error {
	err := s.core.Auth.Logout(ctx)
	s.mu.Lock()
	s.me = nil
	s.mu.Unlock()
	s.emitState()
	return err
}

// StartRecording begins recording. platform is "" for a manual start.
func (s *RecorderService) StartRecording(title, platform string) error {
	detection := "manual"
	s.mu.Lock()
	if platform == "" && s.detectedCall != nil {
		platform, detection = s.detectedCall.Platform, "auto"
	} else if platform == "" && s.inCall {
		detection = "auto" // started by hand during a call the detector sees: still stop with it
	}
	if platform == "" {
		platform = "other"
	}
	s.mu.Unlock()
	lang, tmpl := s.core.Config.LanguageHint, s.core.Config.Template
	s.mu.Lock()
	if s.me != nil {
		if s.me.Settings.DefaultLanguage != "" {
			lang = s.me.Settings.DefaultLanguage
		}
		if s.me.Settings.DefaultTemplate != "" {
			tmpl = s.me.Settings.DefaultTemplate
		}
	}
	s.mu.Unlock()
	_, err := s.core.Recorder.Start(recorder.StartOptions{
		Title: title, Platform: platform, Detection: detection, LanguageHint: lang, Template: tmpl,
	})
	if err != nil {
		return friendly(err)
	}
	s.mu.Lock()
	s.autoStarted = detection == "auto"
	s.detectedCall = nil
	s.mu.Unlock()
	s.emitState()
	return nil
}

// PauseRecording pauses the current recording.
func (s *RecorderService) PauseRecording() error {
	defer s.emitState()
	return friendly(s.core.Recorder.Pause())
}

// ResumeRecording resumes after a pause.
func (s *RecorderService) ResumeRecording() error {
	defer s.emitState()
	return friendly(s.core.Recorder.Resume())
}

// StopRecording ends the recording; the summary arrives as a meeting-ready event.
func (s *RecorderService) StopRecording() error {
	defer s.emitState()
	_, err := s.core.Recorder.Stop()
	s.mu.Lock()
	s.autoStarted = false
	s.mu.Unlock()
	return friendly(err)
}

// DiscardRecording ends the recording and deletes it, locally and on the backend.
func (s *RecorderService) DiscardRecording(ctx context.Context) error {
	defer s.emitState()
	m, err := s.core.Recorder.Discard()
	if err != nil {
		return friendly(err)
	}
	if m.ServerID != "" {
		return s.core.API.DeleteMeeting(ctx, m.ServerID)
	}
	return nil
}

// AddNote attaches a note to the current moment of the recording.
func (s *RecorderService) AddNote(text string) error {
	return friendly(s.core.Recorder.AddNote(text))
}

// DismissDetectedCall hides the "call detected" prompt.
func (s *RecorderService) DismissDetectedCall() {
	s.mu.Lock()
	s.detectedCall = nil
	s.mu.Unlock()
	s.emitState()
}

// CopyConsentMessage puts the message for participants on the clipboard.
func (s *RecorderService) CopyConsentMessage() bool {
	return s.app.Clipboard.SetText(s.core.Config.ConsentMessage)
}

// CopyText puts any text (a follow-up email, a summary) on the clipboard.
func (s *RecorderService) CopyText(text string) bool {
	return s.app.Clipboard.SetText(text)
}

// ListMeetings returns the user's recent meetings from the backend.
func (s *RecorderService) ListMeetings(ctx context.Context) ([]api.Meeting, error) {
	list, err := s.core.API.ListMeetings(ctx, 30, "")
	if err != nil {
		return nil, friendly(err)
	}
	return list.Items, nil
}

// GetSummary returns the summary of a meeting.
func (s *RecorderService) GetSummary(ctx context.Context, meetingID string) (*api.Summary, error) {
	sum, err := s.core.API.GetSummary(ctx, meetingID)
	return sum, friendly(err)
}

// GetTranscript returns the transcript of a meeting.
func (s *RecorderService) GetTranscript(ctx context.Context, meetingID string) (*api.Transcript, error) {
	tr, err := s.core.API.GetTranscript(ctx, meetingID)
	return tr, friendly(err)
}

// DeleteMeeting deletes a meeting on the backend.
func (s *RecorderService) DeleteMeeting(ctx context.Context, meetingID string) error {
	return friendly(s.core.API.DeleteMeeting(ctx, meetingID))
}

// DismissPending removes a failed meeting from this computer.
func (s *RecorderService) DismissPending(clientID string) error {
	defer s.emitState()
	return s.core.Spool.DeleteMeeting(clientID)
}

// ---- background work ----

func (s *RecorderService) refreshMe(ctx context.Context) {
	me, err := s.core.API.Me(ctx)
	if err != nil {
		s.log.Warn("could not load the profile", "err", err)
		return
	}
	s.mu.Lock()
	s.me = me
	s.mu.Unlock()
}

func (s *RecorderService) onMeeting(m spool.Meeting) {
	s.emitState()
	switch m.State {
	case spool.StateReady:
		s.app.Event.Emit(EventMeetingReady, map[string]string{"server_id": m.ServerID, "title": m.Title})
		s.send("Riassunto pronto", m.Title)
	case spool.StateFailed:
		s.send("Riunione non elaborata", m.Title+": "+m.Error)
	}
}

func (s *RecorderService) onLevels(l recorder.Levels) {
	if s.app != nil {
		s.app.Event.Emit(EventLevels, l)
	}
}

func (s *RecorderService) watchCalls(ctx context.Context) {
	events := make(chan detect.Event, 4)
	go (&detect.Detector{}).Run(ctx, events)
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-events:
			s.onCall(e)
		}
	}
}

func (s *RecorderService) onCall(e detect.Event) {
	recording := s.core.Recorder.Status().State != recorder.StateIdle
	s.mu.Lock()
	auto := s.autoStarted
	s.inCall = e.Started
	if e.Started && !recording {
		s.detectedCall = &DetectedCall{Platform: e.Platform, App: e.App, Browser: e.Browser}
	}
	if !e.Started {
		s.detectedCall = nil
	}
	if s.cancelStop != nil {
		s.cancelStop() // the call came back (or ended again): start over
		s.cancelStop = nil
	}
	s.mu.Unlock()

	switch {
	case e.Started && !recording:
		s.app.Event.Emit(EventCallDetected, DetectedCall{Platform: e.Platform, App: e.App, Browser: e.Browser})
		s.send(callTitle(e), "Vuoi registrare questa riunione? Apri Botless per iniziare.")
		s.showWindow()
	case !e.Started && recording && auto:
		s.stopWhenQuiet()
	case !e.Started && recording:
		// A recording started by hand (an in-person meeting, for example) is
		// never stopped by us: just ask.
		s.send("La call sembra terminata", "Se la riunione è finita, interrompi la registrazione da Botless.")
	}
	s.emitState()
}

// stopWhenQuiet ends the recording of a call that is over (PRD, journey step
// 5), once the other participants are silent too.
func (s *RecorderService) stopWhenQuiet() {
	id := s.core.Recorder.Status().MeetingID
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancelStop = cancel
	s.mu.Unlock()
	go func() {
		defer cancel()
		if !(autostop.Stopper{QuietFor: s.core.Recorder.SystemQuietFor}).Wait(ctx) {
			return
		}
		if s.core.Recorder.Status().MeetingID != id {
			return // stopped by hand meanwhile
		}
		if err := s.StopRecording(); err != nil {
			s.log.Error("auto stop", "err", err)
			return
		}
		s.send("Registrazione terminata", "La call è finita: il riassunto arriva tra pochi secondi.")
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

// tick refreshes the UI and the tray once a second while recording.
func (s *RecorderService) tick(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.core.Recorder.Status().State != recorder.StateIdle {
				s.emitState()
			}
		}
	}
}

func (s *RecorderService) emitState() {
	if s.app == nil {
		return
	}
	st := s.State()
	s.app.Event.Emit(EventState, st)
	s.updateTray(st)
}

func (s *RecorderService) send(title, body string) {
	err := s.notify.SendNotification(notifications.NotificationOptions{
		ID: fmt.Sprintf("botless-%d", time.Now().UnixNano()), Title: title, Body: body,
	})
	if err != nil {
		s.log.Warn("notification", "err", err)
	}
}

func (s *RecorderService) showWindow() {
	if s.window != nil {
		s.window.Show()
		s.window.Focus()
	}
}

// ---- tray ----

func (s *RecorderService) setupTray(tray *application.SystemTray) {
	menu := s.app.NewMenu()
	s.trayState = menu.Add("Pronto").SetEnabled(false)
	menu.AddSeparator()
	s.trayStart = menu.Add("Avvia registrazione").OnClick(func(*application.Context) {
		if s.core.Recorder.Status().State == recorder.StateIdle {
			_ = s.StartRecording("", "")
		} else {
			_ = s.StopRecording()
		}
	})
	menu.Add("Apri Botless").OnClick(func(*application.Context) { s.showWindow() })
	menu.AddSeparator()
	menu.Add("Esci").OnClick(func(*application.Context) {
		if s.core.Recorder.Status().State != recorder.StateIdle {
			_ = s.StopRecording() // keep what was recorded; it uploads at next launch
		}
		s.app.Quit()
	})
	tray.SetMenu(menu)
	s.tray, s.trayMenu = tray, menu
}

func (s *RecorderService) updateTray(st AppState) {
	if s.tray == nil {
		return
	}
	switch st.Recorder.State {
	case recorder.StateRecording, recorder.StatePaused:
		el := time.Duration(st.Recorder.ElapsedMs) * time.Millisecond
		label := fmt.Sprintf("%02d:%02d", int(el.Minutes()), int(el.Seconds())%60)
		if st.Recorder.State == recorder.StatePaused {
			s.trayState.SetLabel("In pausa · " + label)
		} else {
			s.trayState.SetLabel("Registrazione · " + label)
		}
		s.trayStart.SetLabel("Interrompi registrazione")
		s.tray.SetLabel("● " + label) // macOS shows it next to the icon
	default:
		s.trayState.SetLabel("Pronto")
		s.trayStart.SetLabel("Avvia registrazione")
		s.tray.SetLabel("")
	}
	s.trayMenu.Update()
}

// friendly turns internal errors into messages the UI can show as they are.
func friendly(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, recorder.ErrBusy):
		return errors.New("c'è già una registrazione in corso")
	case errors.Is(err, recorder.ErrNoneActive):
		return errors.New("nessuna registrazione in corso")
	case errors.Is(err, audio.ErrDevice):
		return errors.New("non riesco ad accedere all'audio: controlla che Botless abbia il permesso " +
			"per microfono e audio di sistema nelle impostazioni di privacy del computer")
	case errors.Is(err, auth.ErrNotSignedIn):
		return errors.New("sessione scaduta: accedi di nuovo")
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) && apiErr.Body.Message != "" {
		return errors.New(apiErr.Body.Message)
	}
	return err
}
