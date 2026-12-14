// Botless desktop client: records meetings from the computer's own audio,
// without a bot joining the call, and shows the summary the backend returns.
package main

import (
	"embed"
	"log"
	"log/slog"
	"os"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"botless/client/internal/app"
	"botless/client/internal/audio"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	svc := &RecorderService{log: logger, notify: notifications.New()}
	opts := app.Options{Log: logger, OnMeeting: svc.onMeeting, OnLevels: svc.onLevels}
	if os.Getenv("BOTLESS_SYNTHETIC_AUDIO") == "1" {
		// Development only: generated tones instead of the audio devices.
		logger.Warn("using synthetic audio (BOTLESS_SYNTHETIC_AUDIO=1)")
		opts.NewSource = func() (audio.Source, error) { return &audio.Synthetic{SystemGaps: true}, nil }
	}
	core, err := app.New(opts)
	if err != nil {
		log.Fatal(err)
	}
	svc.core = core

	wapp := application.New(application.Options{
		Name:        "Botless",
		Description: "Note delle riunioni senza bot",
		Logger:      logger,
		Services: []application.Service{
			application.NewService(svc),
			application.NewService(svc.notify),
		},
		Assets: application.AssetOptions{Handler: application.BundledAssetFileServer(assets)},
		Mac: application.MacOptions{
			// Keeps running in the menu bar when the window is closed.
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "eu.botless.desktop",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { svc.showWindow() },
		},
	})
	svc.app = wapp

	win := wapp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "main",
		Title:     "Botless",
		Width:     440,
		Height:    720,
		MinWidth:  380,
		MinHeight: 520,
		URL:       "/",
	})
	// Closing the window hides it: recording and uploads go on in the background.
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		win.Hide()
		e.Cancel()
	})
	svc.window = win

	tray := wapp.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(icons.SystrayMacTemplate)
	} else {
		tray.SetIcon(icons.SystrayLight)
	}
	tray.SetTooltip("Botless")
	svc.setupTray(tray)

	if err := wapp.Run(); err != nil {
		log.Fatal(err)
	}
}
