package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"botless/client/internal/desk"
	"botless/client/internal/localapi"
	"botless/client/internal/recorder"
)

// shell gives the controller what only the desktop has: windows,
// notifications, dialogs, shortcuts and the icon in the menu bar.
type shell struct {
	app    *application.App
	window *application.WebviewWindow
	notify *notifications.NotificationService
	log    *slog.Logger
	desk   *desk.Desk
	local  *localapi.Server

	mu         sync.Mutex
	actions    map[string]func()
	categories map[string]bool
	key        string

	tray                 *application.SystemTray
	menu                 *application.Menu
	status, start, pause *application.MenuItem
}

// ServiceStartup runs when the app starts.
func (s *shell) ServiceStartup(ctx context.Context, _ application.ServiceOptions) error {
	s.notify.OnNotificationResponse(func(r notifications.NotificationResult) {
		if r.Error != nil {
			return
		}
		s.mu.Lock()
		f := s.actions[r.Response.ID]
		delete(s.actions, r.Response.ID)
		s.mu.Unlock()
		switch {
		case r.Response.ActionIdentifier == "dismiss":
		case f != nil:
			go f()
		default:
			s.Show()
		}
	})
	go func() {
		if _, err := s.notify.RequestNotificationAuthorization(); err != nil {
			s.log.Warn("notifications unavailable", "err", err)
		}
	}()
	go s.desk.Run(ctx)
	go func() {
		if err := s.local.Run(ctx, s.desk.Core.Dir, nil); err != nil {
			s.log.Warn("command line tool not available", "err", err)
		}
	}()
	return nil
}

// Emit implements desk.Shell.
//
//wails:ignore
func (s *shell) Emit(event string, data any) {
	if s.app == nil {
		return
	}
	s.app.Event.Emit(event, data)
	if st, ok := data.(desk.State); ok {
		s.updateTray(st)
	}
}

// Notify implements desk.Shell.
//
//wails:ignore
func (s *shell) Notify(n desk.Notification) {
	id := fmt.Sprintf("botless-%d", time.Now().UnixNano())
	o := notifications.NotificationOptions{ID: id, Title: n.Title, Body: n.Body}
	if n.OnAction != nil {
		s.mu.Lock()
		if s.actions == nil {
			s.actions, s.categories = map[string]func(){}, map[string]bool{}
		}
		if len(s.actions) > 200 {
			clear(s.actions)
		}
		s.actions[id] = n.OnAction
		o.CategoryID = "botless." + strings.ReplaceAll(strings.ToLower(n.Action), " ", "-")
		known := s.categories[o.CategoryID]
		s.categories[o.CategoryID] = true
		s.mu.Unlock()
		if !known {
			err := s.notify.RegisterNotificationCategory(notifications.NotificationCategory{ID: o.CategoryID,
				Actions: []notifications.NotificationAction{{ID: "do", Title: n.Action}, {ID: "dismiss", Title: "Non ora"}}})
			if err != nil {
				s.log.Warn("notification category", "err", err)
			}
		}
		if err := s.notify.SendNotificationWithActions(o); err == nil {
			return
		}
		o.CategoryID = ""
	}
	if err := s.notify.SendNotification(o); err != nil {
		s.log.Warn("notification", "err", err)
	}
}

// OpenURL implements desk.Shell.
//
//wails:ignore
func (s *shell) OpenURL(u string) error { return s.app.Browser.OpenURL(u) }

// Copy implements desk.Shell.
//
//wails:ignore
func (s *shell) Copy(text string) bool { return s.app.Clipboard.SetText(text) }

// PickFile implements desk.Shell.
//
//wails:ignore
func (s *shell) PickFile(title string, extensions []string) (string, error) {
	return s.app.Dialog.OpenFile().SetTitle(title).CanChooseFiles(true).AttachToWindow(s.window).
		AddFilter("File", "*."+strings.Join(extensions, ";*.")).PromptForSingleSelection()
}

// PickFolder implements desk.Shell.
//
//wails:ignore
func (s *shell) PickFolder(title string) (string, error) {
	return s.app.Dialog.OpenFile().SetTitle(title).CanChooseFiles(false).CanChooseDirectories(true).
		CanCreateDirectories(true).AttachToWindow(s.window).PromptForSingleSelection()
}

// SetAutoStart implements desk.Shell.
//
//wails:ignore
func (s *shell) SetAutoStart(on bool) error {
	if on {
		return s.app.Autostart.EnableWithOptions(application.AutostartOptions{Arguments: []string{"--hidden"}})
	}
	return s.app.Autostart.Disable()
}

// BindKey implements desk.Shell.
//
//wails:ignore
func (s *shell) BindKey(key string, f func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != "" {
		_ = s.app.GlobalShortcut.Unregister(s.key)
		s.key = ""
	}
	if f == nil {
		return nil
	}
	if err := s.app.GlobalShortcut.Register(key, func() { go f() }); err != nil {
		return err
	}
	s.key = key
	return nil
}

// Show implements desk.Shell.
//
//wails:ignore
func (s *shell) Show() {
	if s.window != nil {
		s.window.Show()
		s.window.Focus()
	}
}

// ---- icon in the menu bar ----

func (s *shell) setupTray(tray *application.SystemTray) {
	menu := s.app.NewMenu()
	s.status = menu.Add("Pronto").SetEnabled(false)
	menu.AddSeparator()
	report := func(err error) {
		if err != nil {
			s.Show()
			s.Notify(desk.Notification{Title: "Botless", Body: desk.Friendly(err).Message})
		}
	}
	s.start = menu.Add("Avvia registrazione").OnClick(func(*application.Context) {
		if s.desk.Core.Recorder.Status().State == recorder.StateIdle {
			report(s.desk.StartRecording(desk.Start{}))
		} else {
			report(s.desk.StopRecording())
		}
	})
	s.pause = menu.Add("Pausa").SetEnabled(false).OnClick(func(*application.Context) {
		if s.desk.Core.Recorder.Status().State == recorder.StatePaused {
			report(s.desk.Core.Recorder.Resume())
		} else {
			report(s.desk.Core.Recorder.Pause())
		}
		s.desk.EmitState()
	})
	menu.Add("Apri Botless").OnClick(func(*application.Context) { s.Show() })
	menu.AddSeparator()
	menu.Add("Esci").OnClick(func(*application.Context) {
		if s.desk.Core.Recorder.Status().State != recorder.StateIdle {
			_ = s.desk.StopRecording() // keep what was recorded; it goes on at next launch
		}
		s.app.Quit()
	})
	tray.SetMenu(menu)
	s.mu.Lock()
	s.tray, s.menu = tray, menu
	s.mu.Unlock()
}

func (s *shell) updateTray(st desk.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tray == nil {
		return
	}
	el := time.Duration(st.Recorder.ElapsedMs) * time.Millisecond
	clock := fmt.Sprintf("%02d:%02d", int(el.Minutes()), int(el.Seconds())%60)
	switch st.Recorder.State {
	case recorder.StateRecording:
		s.status.SetLabel("Registrazione · " + clock)
		s.start.SetLabel("Interrompi registrazione")
		s.pause.SetLabel("Pausa").SetEnabled(true)
		s.tray.SetLabel("● " + clock) // macOS shows it next to the icon
	case recorder.StatePaused:
		s.status.SetLabel("In pausa · " + clock)
		s.start.SetLabel("Interrompi registrazione")
		s.pause.SetLabel("Riprendi").SetEnabled(true)
		s.tray.SetLabel("‖ " + clock)
	default:
		s.status.SetLabel("Pronto")
		s.start.SetLabel("Avvia registrazione")
		s.pause.SetLabel("Pausa").SetEnabled(false)
		s.tray.SetLabel("")
	}
	s.menu.Update()
}
