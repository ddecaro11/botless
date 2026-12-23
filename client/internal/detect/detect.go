// Package detect notices when a call starts or ends so the app can offer to
// record it, and stop by itself when the call is over.
//
// The main signal is "which apps are capturing the microphone right now",
// read from the operating system (Core Audio process objects on macOS 14+,
// WASAPI capture sessions on Windows, PulseAudio on Linux). Where the system
// announces changes (Core Audio listeners, pactl subscribe) we react to them;
// a slower poll stays as a safety net. Our own process is excluded, so
// detection keeps working while we record. A known
// conferencing app holding the microphone is a call: Zoom, Teams, Slack,
// Webex and the like. A browser holding the microphone is a call on the web
// (Google Meet, Teams or Zoom in the browser, ...): the window title, when
// the OS lets us read it, tells which service it is.
//
// A second, weaker signal is kept from the first version: Zoom starts a
// CptHost process only during a meeting, which works even without the
// microphone API.
package detect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// MicUser is an app that is capturing the microphone right now.
type MicUser struct {
	PID      int    // 0 when the OS does not say
	Name     string // executable name, lower case, without .exe
	BundleID string // macOS bundle identifier
	Path     string // executable path (Windows desktop apps) or package family name (Windows Store apps)
}

// Window is a visible top-level window.
type Window struct {
	PID   int
	Owner string // app or process name of the window's owner
	Title string
}

// App describes a program that can hold a call.
type App struct {
	Name     string   // shown to the user
	Platform string   // contract value: zoom | google_meet | teams | webex | slack | other
	Browser  bool     // a web browser: the service is told by the window title
	Names    []string // process or window-owner names, lower case, without .exe
	Prefixes []string // bundle id (macOS) or package family (Windows) prefixes, lower case
}

// KnownApps lists the apps we recognize. Helpers count too: browsers and
// Electron apps capture audio in helper processes (com.google.Chrome.helper,
// com.microsoft.teams2.helper), which the prefixes cover.
var KnownApps = []App{
	{Name: "Zoom", Platform: "zoom", Names: []string{"zoom.us", "zoom", "cpthost"}, Prefixes: []string{"us.zoom."}},
	{Name: "Microsoft Teams", Platform: "teams", Names: []string{"ms-teams", "msteams", "teams", "microsoft teams"},
		Prefixes: []string{"com.microsoft.teams", "msteams_", "microsoftteams_"}},
	{Name: "Slack", Platform: "slack", Names: []string{"slack"}, Prefixes: []string{"com.tinyspeck.slackmacgap", "91750d7e.slack_"}},
	{Name: "Webex", Platform: "webex", Names: []string{"webex", "ciscowebexstart", "atmgr", "webexmta"},
		Prefixes: []string{"com.webex.", "cisco-systems.spark", "com.cisco.webex"}},
	{Name: "FaceTime", Platform: "other", Prefixes: []string{"com.apple.facetime"}},
	{Name: "Discord", Platform: "other", Names: []string{"discord"}, Prefixes: []string{"com.hnc.discord"}},
	{Name: "WhatsApp", Platform: "other", Names: []string{"whatsapp"}, Prefixes: []string{"net.whatsapp.", "5319275a.whatsappdesktop_"}},
	{Name: "Skype", Platform: "other", Names: []string{"skype"}, Prefixes: []string{"com.skype.", "microsoft.skypeapp_"}},
	{Name: "GoTo Meeting", Platform: "other", Names: []string{"g2mcomm", "goto"}, Prefixes: []string{"com.logmein.", "com.goto."}},

	{Name: "Google Chrome", Browser: true, Names: []string{"google chrome", "chrome", "google chrome helper"}, Prefixes: []string{"com.google.chrome"}},
	{Name: "Microsoft Edge", Browser: true, Names: []string{"microsoft edge", "msedge"}, Prefixes: []string{"com.microsoft.edgemac"}},
	{Name: "Safari", Browser: true, Names: []string{"safari"}, Prefixes: []string{"com.apple.safari", "com.apple.webkit.gpu"}},
	{Name: "Firefox", Browser: true, Names: []string{"firefox"}, Prefixes: []string{"org.mozilla.firefox", "org.mozilla.plugincontainer"}},
	{Name: "Arc", Browser: true, Names: []string{"arc"}, Prefixes: []string{"company.thebrowser."}},
	{Name: "Brave", Browser: true, Names: []string{"brave browser", "brave"}, Prefixes: []string{"com.brave.browser"}},
	{Name: "Opera", Browser: true, Names: []string{"opera"}, Prefixes: []string{"com.operasoftware."}},
	{Name: "Vivaldi", Browser: true, Names: []string{"vivaldi"}, Prefixes: []string{"com.vivaldi."}},
}

// titleRules tell which service a browser window shows. Matched on the lower
// case title; the first match wins.
var titleRules = []struct {
	platform string
	needles  []string
}{
	{"google_meet", []string{"meet - ", "meet – ", "google meet", "meet.google.com"}},
	{"teams", []string{"microsoft teams", "teams.microsoft.com", "teams.live.com"}},
	{"zoom", []string{"zoom meeting", "zoom workplace", "zoom riunione", "app.zoom.us"}},
	{"webex", []string{"webex"}},
	{"slack", []string{"slack"}},
}

// Event is a change in call state.
type Event struct {
	Started  bool   // true when a call started, false when it ended
	Platform string // contract value; "other" when unknown
	App      string // app holding the call, e.g. "Google Chrome"
	Browser  bool
}

// Detector watches the system and emits Events.
type Detector struct {
	// Interval between polls. Default: 3 s, or 10 s when the system announces
	// microphone changes and polling is only a safety net.
	Interval time.Duration
	// StartDelay is how long an app must hold the microphone before it counts
	// as a call: a permission check or a mic test lasts less.
	StartDelay time.Duration // default 2 s
	// EndGrace is how long a call must be gone before it counts as ended.
	// Some apps release the microphone for a moment (mute, device switch):
	// a short grace would stop a recording in the middle of the meeting.
	EndGrace time.Duration // default 15 s

	Apps          []App                                        // default KnownApps
	MicUsers      func(ctx context.Context) ([]MicUser, error) // default: this OS's implementation
	WindowTitles  func(ctx context.Context) ([]Window, error)  // default: this OS's implementation; may return nothing
	ListProcesses func(ctx context.Context) ([]string, error)  // default: gopsutil
	IsSelf        func(MicUser) bool                           // default: same PID or same executable as this process
	// Changes returns a channel that signals "microphone usage changed", or
	// nil when the system does not announce it. Default: this OS's.
	Changes func(ctx context.Context) <-chan struct{}
}

type call struct {
	platform, app string
	browser       bool
}

// Run emits events on out until ctx is cancelled.
func (d *Detector) Run(ctx context.Context, out chan<- Event) {
	changes := d.Changes
	if changes == nil {
		changes = platformChanges
	}
	changed := changes(ctx)
	interval := d.Interval
	if interval <= 0 {
		interval = 3 * time.Second
		if changed != nil {
			interval = 10 * time.Second
		}
	}
	startDelay := d.StartDelay
	if startDelay <= 0 {
		startDelay = 2 * time.Second
	}
	grace := d.EndGrace
	if grace <= 0 {
		grace = 15 * time.Second
	}

	var current, candidate *call
	var since, missing time.Time // when the candidate appeared; when the current call disappeared
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		c := d.poll(ctx)
		now := time.Now()
		wait := interval
		switch {
		case current == nil && c == nil:
			candidate = nil
		case current == nil:
			if candidate == nil || candidate.app != c.app {
				candidate, since = c, now
			}
			if held := now.Sub(since); held >= startDelay {
				current, candidate, missing = c, nil, time.Time{}
				send(ctx, out, Event{Started: true, Platform: c.platform, App: c.app, Browser: c.browser})
			} else {
				wait = min(wait, startDelay-held)
			}
		case c != nil:
			missing = time.Time{} // the same call, or a new one right after: keep going
		default:
			if missing.IsZero() {
				missing = now
			}
			if gone := now.Sub(missing); gone >= grace {
				send(ctx, out, Event{Started: false, Platform: current.platform, App: current.app, Browser: current.browser})
				current = nil
			} else {
				wait = min(wait, grace-gone)
			}
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case _, ok := <-changed:
			if !ok { // the listener died: go back to plain polling
				changed = nil
				if d.Interval <= 0 {
					interval = 3 * time.Second
				}
			}
		}
	}
}

func (d *Detector) poll(ctx context.Context) *call {
	apps := d.Apps
	if apps == nil {
		apps = KnownApps
	}
	micUsers := d.MicUsers
	if micUsers == nil {
		micUsers = platformMicUsers
	}
	isSelf := d.IsSelf
	if isSelf == nil {
		isSelf = defaultIsSelf()
	}

	var browser *App
	if users, err := micUsers(ctx); err == nil {
		for _, u := range users {
			if isSelf(u) {
				continue
			}
			app := identify(apps, u)
			if app == nil {
				continue // something else using the mic (dictation, a voice memo): not a call
			}
			if !app.Browser {
				return &call{platform: app.Platform, app: app.Name}
			}
			if browser == nil {
				browser = app
			}
		}
	}
	if browser != nil {
		return &call{platform: d.browserPlatform(ctx, apps), app: browser.Name, browser: true}
	}

	// Fallback without the microphone API: Zoom's in-meeting process.
	list := d.ListProcesses
	if list == nil {
		list = processNames
	}
	if names, err := list(ctx); err == nil {
		for _, n := range names {
			switch normalize(n) {
			case "cpthost", "aomhost":
				return &call{platform: "zoom", app: "Zoom"}
			}
		}
	}
	return nil
}

// browserPlatform reads the titles of browser windows to tell the service.
func (d *Detector) browserPlatform(ctx context.Context, apps []App) string {
	titles := d.WindowTitles
	if titles == nil {
		titles = platformWindowTitles
	}
	windows, err := titles(ctx)
	if err != nil {
		return "other"
	}
	for _, rule := range titleRules {
		for _, w := range windows {
			if app := identify(apps, MicUser{Name: normalize(w.Owner)}); app == nil || !app.Browser {
				continue
			}
			title := strings.ToLower(w.Title)
			for _, n := range rule.needles {
				if strings.Contains(title, n) {
					return rule.platform
				}
			}
		}
	}
	return "other"
}

func identify(apps []App, u MicUser) *App {
	name := normalize(u.Name)
	if name == "" && strings.ContainsAny(u.Path, `\/`) {
		// A Windows desktop app: the executable path names it.
		name = normalize(filepath.Base(strings.ReplaceAll(u.Path, `\`, "/")))
	}
	bundle := strings.ToLower(u.BundleID)
	pkg := strings.ToLower(u.Path) // a Windows Store package family, matched by prefix
	for i := range apps {
		a := &apps[i]
		for _, n := range a.Names {
			if name != "" && name == n {
				return a
			}
		}
		for _, p := range a.Prefixes {
			if (bundle != "" && strings.HasPrefix(bundle, p)) || (pkg != "" && strings.HasPrefix(pkg, p)) {
				return a
			}
		}
	}
	return nil
}

func defaultIsSelf() func(MicUser) bool {
	pid := os.Getpid()
	exe, _ := os.Executable()
	exe = strings.ToLower(exe)
	return func(u MicUser) bool {
		return (u.PID != 0 && u.PID == pid) || (exe != "" && strings.ToLower(u.Path) == exe)
	}
}

func send(ctx context.Context, out chan<- Event, e Event) {
	select {
	case out <- e:
	case <-ctx.Done():
	}
}

func normalize(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".exe")
}

func processNames(ctx context.Context) ([]string, error) {
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(procs))
	for _, p := range procs {
		if n, err := p.NameWithContext(ctx); err == nil {
			names = append(names, n)
		}
	}
	return names, nil
}

// processName returns the executable name of a PID, without .exe.
func processName(ctx context.Context, pid int) string {
	p, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return ""
	}
	n, _ := p.NameWithContext(ctx)
	return normalize(n)
}
