// Botless desktop client: records meetings from the computer's own audio,
// without a bot joining the call, and turns them into notes on this computer
// or on the backend.
package main

import (
	"log"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/desk"
	"botless/client/internal/localapi"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/webui"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	sh := &shell{log: logger, notify: notifications.New()}
	var d *desk.Desk
	opts := app.Options{Log: logger,
		OnMeeting: func(m spool.Meeting) { d.OnMeeting(m) },
		OnLevels:  func(l recorder.Levels) { d.OnLevels(l) },
		OnHeard:   func(id string) { d.OnHeard(id) },
	}
	if os.Getenv("BOTLESS_SYNTHETIC_AUDIO") == "1" {
		// Development only: generated tones instead of the audio devices.
		logger.Warn("using synthetic audio (BOTLESS_SYNTHETIC_AUDIO=1)")
		opts.NewSource = func() (audio.Source, error) { return &audio.Synthetic{SystemGaps: true}, nil }
	}
	core, err := app.New(opts)
	if err != nil {
		log.Fatal(err)
	}
	d = desk.New(core, sh, logger)
	sh.desk = d
	sh.local = &localapi.Server{Handler: d.Handler()} // for the command line tool

	local, pages := d.Handler(), application.BundledAssetFileServer(webui.Files)
	wapp := application.New(application.Options{
		Name:        "Botless",
		Description: "Note delle riunioni senza bot",
		Logger:      slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Services:    []application.Service{application.NewService(sh.notify), application.NewService(sh)},
		Assets: application.AssetOptions{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/local/") {
				local.ServeHTTP(w, r)
				return
			}
			pages.ServeHTTP(w, r)
		})},
		Mac: application.MacOptions{
			// Keeps running in the menu bar when the window is closed.
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "eu.botless.desktop",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { sh.Show() },
		},
	})
	sh.app = wapp

	win := wapp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "main",
		Title:     "Botless",
		Width:     1120,
		Height:    760,
		MinWidth:  400,
		MinHeight: 520,
		URL:       "/",
		Hidden:    slices.Contains(os.Args[1:], "--hidden"), // opened with the computer
	})
	// Closing the window hides it: recording and processing go on.
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		win.Hide()
		e.Cancel()
	})
	sh.window = win

	tray := wapp.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(icons.SystrayMacTemplate)
	} else {
		tray.SetIcon(icons.SystrayLight)
	}
	tray.SetTooltip("Botless")
	sh.setupTray(tray)

	if err := wapp.Run(); err != nil {
		log.Fatal(err)
	}
}
