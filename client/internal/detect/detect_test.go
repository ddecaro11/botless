package detect

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeOS is a scripted operating system.
type fakeOS struct {
	mu      sync.Mutex
	users   []MicUser
	windows []Window
	procs   []string
}

func (f *fakeOS) set(users []MicUser, windows []Window, procs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users, f.windows, f.procs = users, windows, procs
}

func (f *fakeOS) detector() *Detector {
	return &Detector{
		Interval:   5 * time.Millisecond,
		StartDelay: 10 * time.Millisecond,
		EndGrace:   40 * time.Millisecond,
		Changes:    func(context.Context) <-chan struct{} { return nil },
		MicUsers: func(context.Context) ([]MicUser, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]MicUser(nil), f.users...), nil
		},
		WindowTitles: func(context.Context) ([]Window, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]Window(nil), f.windows...), nil
		},
		ListProcesses: func(context.Context) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]string(nil), f.procs...), nil
		},
		IsSelf: func(u MicUser) bool { return u.PID == 4242 },
	}
}

func run(t *testing.T, f *fakeOS) (<-chan Event, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Event, 8)
	go f.detector().Run(ctx, out)
	return out, cancel
}

func expect(t *testing.T, out <-chan Event, want Event) {
	t.Helper()
	select {
	case got := <-out:
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("no event, want %+v", want)
	}
}

func expectNone(t *testing.T, out <-chan Event, d time.Duration) {
	t.Helper()
	select {
	case got := <-out:
		t.Fatalf("unexpected event %+v", got)
	case <-time.After(d):
	}
}

func TestDesktopApps(t *testing.T) {
	cases := []struct {
		name string
		user MicUser
		want Event
	}{
		{"teams mac (helper)", MicUser{PID: 10, BundleID: "com.microsoft.teams2.helper"}, Event{Started: true, Platform: "teams", App: "Microsoft Teams"}},
		{"teams windows store", MicUser{Path: "MSTeams_8wekyb3d8bbwe"}, Event{Started: true, Platform: "teams", App: "Microsoft Teams"}},
		{"slack mac", MicUser{PID: 11, BundleID: "com.tinyspeck.slackmacgap.helper"}, Event{Started: true, Platform: "slack", App: "Slack"}},
		{"slack windows", MicUser{Path: `C:\Users\g\AppData\Local\slack\app-4.41.105\slack.exe`}, Event{Started: true, Platform: "slack", App: "Slack"}},
		{"zoom mac", MicUser{PID: 12, BundleID: "us.zoom.xos"}, Event{Started: true, Platform: "zoom", App: "Zoom"}},
		{"webex windows", MicUser{Path: `C:\Program Files\Cisco Spark\CiscoCollabHost.exe`, Name: "webex"}, Event{Started: true, Platform: "webex", App: "Webex"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeOS{}
			f.set([]MicUser{tc.user}, nil)
			out, stop := run(t, f)
			defer stop()
			expect(t, out, tc.want)
			f.set(nil, nil)
			end := tc.want
			end.Started = false
			expect(t, out, end)
		})
	}
}

func TestBrowserCalls(t *testing.T) {
	chromeMac := MicUser{PID: 20, BundleID: "com.google.Chrome.helper"}
	chromeWin := MicUser{Path: `C:\Program Files\Google\Chrome\Application\chrome.exe`}
	cases := []struct {
		name    string
		user    MicUser
		windows []Window
		want    Event
	}{
		{"meet on windows", chromeWin, []Window{{Owner: "chrome", Title: "Meet - abc-defg-hij - Google Chrome"}},
			Event{Started: true, Platform: "google_meet", App: "Google Chrome", Browser: true}},
		{"teams web on edge", MicUser{Path: `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`},
			[]Window{{Owner: "msedge", Title: "Chat | Microsoft Teams - Microsoft Edge"}},
			Event{Started: true, Platform: "teams", App: "Microsoft Edge", Browser: true}},
		{"meet on mac with screen permission", chromeMac, []Window{{Owner: "Google Chrome", Title: "Meet – abc-defg-hij"}},
			Event{Started: true, Platform: "google_meet", App: "Google Chrome", Browser: true}},
		{"browser call, title unreadable", chromeMac, nil,
			Event{Started: true, Platform: "other", App: "Google Chrome", Browser: true}},
		{"safari", MicUser{PID: 21, BundleID: "com.apple.WebKit.GPU"}, nil,
			Event{Started: true, Platform: "other", App: "Safari", Browser: true}},
		{"title of a non-browser window is ignored", chromeWin, []Window{{Owner: "ms-teams", Title: "Microsoft Teams"}},
			Event{Started: true, Platform: "other", App: "Google Chrome", Browser: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeOS{}
			f.set([]MicUser{tc.user}, tc.windows)
			out, stop := run(t, f)
			defer stop()
			expect(t, out, tc.want)
		})
	}
}

func TestDesktopAppWinsOverBrowser(t *testing.T) {
	f := &fakeOS{}
	f.set([]MicUser{{PID: 20, BundleID: "com.google.Chrome.helper"}, {PID: 10, BundleID: "com.microsoft.teams2"}}, nil)
	out, stop := run(t, f)
	defer stop()
	expect(t, out, Event{Started: true, Platform: "teams", App: "Microsoft Teams"})
}

func TestSelfAndUnknownAppsAreIgnored(t *testing.T) {
	f := &fakeOS{}
	// Our own capture and a dictation app hold the microphone: no call.
	f.set([]MicUser{{PID: 4242, Name: "botless"}, {PID: 30, BundleID: "com.apple.VoiceMemos"}}, nil)
	out, stop := run(t, f)
	defer stop()
	expectNone(t, out, 60*time.Millisecond)
}

func TestShortGapDoesNotEndTheCall(t *testing.T) {
	f := &fakeOS{}
	teams := []MicUser{{Path: "MSTeams_8wekyb3d8bbwe"}}
	f.set(teams, nil)
	out, stop := run(t, f)
	defer stop()
	expect(t, out, Event{Started: true, Platform: "teams", App: "Microsoft Teams"})
	// The app releases the microphone for less than EndGrace (mute, device switch).
	f.set(nil, nil)
	time.Sleep(15 * time.Millisecond)
	f.set(teams, nil)
	expectNone(t, out, 80*time.Millisecond)
	f.set(nil, nil)
	expect(t, out, Event{Started: false, Platform: "teams", App: "Microsoft Teams"})
}

func TestZoomFallbackWithoutMicAPI(t *testing.T) {
	f := &fakeOS{}
	d := f.detector()
	d.MicUsers = func(context.Context) ([]MicUser, error) { return nil, context.DeadlineExceeded }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Event, 4)
	f.set(nil, nil, "zoom.us", "CptHost")
	go d.Run(ctx, out)
	expect(t, out, Event{Started: true, Platform: "zoom", App: "Zoom"})
}

func TestParsers(t *testing.T) {
	if got := consentStorePath("C:#Program Files#Google#Chrome#Application#chrome.exe"); got != `C:\Program Files\Google\Chrome\Application\chrome.exe` {
		t.Errorf("consentStorePath = %q", got)
	}
	users, err := parsePactl([]byte(`[{"index":7,"properties":{"application.name":"Google Chrome","application.process.id":"1234","application.process.binary":"chrome"}}]`))
	if err != nil || len(users) != 1 || users[0].PID != 1234 || users[0].Name != "chrome" {
		t.Fatalf("parsePactl = %+v, %v", users, err)
	}
}

// With system events the detector reacts at once, however slow the poll is.
func TestReactsToSystemEvents(t *testing.T) {
	f := &fakeOS{}
	changed := make(chan struct{}, 1)
	d := f.detector()
	d.Interval = time.Hour
	d.Changes = func(context.Context) <-chan struct{} { return changed }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Event, 8)
	go d.Run(ctx, out)
	zoom := []MicUser{{PID: 12, BundleID: "us.zoom.xos"}}
	expectNone(t, out, 30*time.Millisecond)
	f.set(zoom, nil)
	signal(changed)
	expect(t, out, Event{Started: true, Platform: "zoom", App: "Zoom"})
	f.set(nil, nil)
	signal(changed)
	expect(t, out, Event{Platform: "zoom", App: "Zoom"})
}

// A microphone test shorter than StartDelay is not a call.
func TestShortUseIsNotACall(t *testing.T) {
	f := &fakeOS{}
	d := f.detector()
	d.StartDelay = 80 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Event, 8)
	f.set([]MicUser{{PID: 12, BundleID: "us.zoom.xos"}}, nil)
	go d.Run(ctx, out)
	time.Sleep(20 * time.Millisecond)
	f.set(nil, nil)
	expectNone(t, out, 150*time.Millisecond)
}
