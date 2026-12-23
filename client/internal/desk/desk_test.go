package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/config"
	"botless/client/internal/keystore"
	"botless/client/internal/mockbackend"
	"botless/client/internal/ondevice"
	"botless/client/internal/policy"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/speech"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/wav"
)

type shell struct {
	mu     sync.Mutex
	notes  []Notification
	urls   []string
	copied string
	file   string
}

func (s *shell) Emit(string, any) {}
func (s *shell) Notify(n Notification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes = append(s.notes, n)
}
func (s *shell) OpenURL(u string) error {
	s.mu.Lock()
	s.urls = append(s.urls, u)
	s.mu.Unlock()
	if strings.Contains(u, "/oauth/authorize") {
		resp, err := http.Get(u)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	return nil
}
func (s *shell) Copy(t string) bool                        { s.mu.Lock(); s.copied = t; s.mu.Unlock(); return true }
func (s *shell) PickFile(string, []string) (string, error) { return s.file, nil }
func (s *shell) PickFolder(string) (string, error)         { return s.file, nil }
func (s *shell) Show()                                     {}
func (s *shell) SetAutoStart(bool) error                   { return nil }
func (s *shell) BindKey(string, func()) error              { return nil }

// fakeSpeech hears one sentence every ten seconds of sound.
type fakeSpeech struct{}

func (fakeSpeech) Name() string { return "fake" }
func (fakeSpeech) Transcribe(_ context.Context, pcm []int16, _ stt.Options) ([]stt.Segment, error) {
	var out []stt.Segment
	for i := 0; i < len(pcm); i += 5 * wav.Rate {
		loud, waves := 0, 0
		part := pcm[i:min(i+5*wav.Rate, len(pcm))]
		for k, s := range part {
			if k > 0 && (part[k-1] < 0) != (s < 0) {
				waves++
			}
			if s > 300 || s < -300 {
				loud++
			}
		}
		if loud > len(part)/4 {
			text := "Mandiamo il preventivo entro venerdì."
			if waves > 600*loud/wav.Rate { // the other track
				text = "Va bene, aspettiamo i prezzi nuovi."
			}
			out = append(out, stt.Segment{StartMs: wav.Ms(i), EndMs: wav.Ms(i + len(part)), Text: text})
		}
	}
	return out, nil
}
func (fakeSpeech) Diarize(_ context.Context, pcm []int16, _ int) ([]stt.Turn, error) {
	return []stt.Turn{{StartMs: 0, EndMs: wav.Ms(len(pcm)), Speaker: 0}}, nil
}
func (fakeSpeech) Embed([]int16) ([]float32, error) { return []float32{1, 0, 0}, nil }

type fakeLLM struct{}

func (fakeLLM) Name() string { return "fake" }
func (fakeLLM) Window() int  { return 8000 }
func (fakeLLM) Complete(_ context.Context, r llm.Request) (string, error) {
	if r.Schema != nil {
		return "", llm.ErrBadOutput // the summary falls back to the simple one
	}
	return "Testo", nil
}
func (fakeLLM) Chat(ctx context.Context, _ string, _ []llm.Message, tools []llm.Tool, on func(string)) (string, error) {
	out, err := tools[0].Run(ctx, json.RawMessage(`{"query":"preventivo"}`))
	if err != nil {
		return "", err
	}
	on("Risposta: " + out)
	return out, nil
}

type fixture struct {
	*Desk
	t     *testing.T
	shell *shell
	mock  *mockbackend.Server
	h     http.Handler
	clock audio.Clock
	ready chan spool.Meeting
}

func setup(t *testing.T, change func(*config.Config, *app.Options)) *fixture {
	f := &fixture{t: t, shell: &shell{}, mock: mockbackend.New(mockbackend.Options{ProcessingDelay: 50 * time.Millisecond}), ready: make(chan spool.Meeting, 8), clock: audio.NewScaledClock(20)}
	srv := httptest.NewServer(f.mock)
	t.Cleanup(srv.Close)
	cfg := config.Default()
	cfg.BackendURL, cfg.ChunkSeconds, cfg.Processing, cfg.AutoDetectCalls = srv.URL, 5, "local", false
	cfg.CancelEcho = false // tested on its own, and too slow for this clock with the race detector
	var d *Desk
	opts := app.Options{Dir: t.TempDir(), Store: &keystore.Memory{}, Clock: f.clock, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Managed: &policy.Policy{},
		NewSource: func() (audio.Source, error) { return &audio.Synthetic{Clock: f.clock}, nil },
		Speech:    func() (ondevice.Speech, error) { return fakeSpeech{}, nil },
		LLM:       func() (llm.Client, error) { return fakeLLM{}, nil },
		OnMeeting: func(m spool.Meeting) {
			d.OnMeeting(m)
			if m.State == spool.StateReady || m.State == spool.StateFailed {
				f.ready <- m
			}
		},
	}
	if change != nil {
		change(&cfg, &opts)
	}
	if err := config.Save(opts.Dir, cfg); err != nil {
		t.Fatal(err)
	}
	core, err := app.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	d = New(core, f.shell, opts.Log)
	f.Desk, f.h = d, d.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.ctx = ctx
	go func() { core.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

func (f *fixture) call(method, path string, in any, want int) map[string]any {
	f.t.Helper()
	b, _ := json.Marshal(in)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(b)))
	if w.Code != want {
		f.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	out := map[string]any{}
	if json.Unmarshal(w.Body.Bytes(), &out) != nil {
		out["text"] = w.Body.String()
	}
	return out
}

func (f *fixture) until(audioTime time.Duration) {
	for f.Core.Recorder.Status().ElapsedMs < audioTime.Milliseconds() {
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fixture) wait() spool.Meeting {
	f.t.Helper()
	select {
	case m := <-f.ready:
		if m.State != spool.StateReady {
			f.t.Fatalf("failed: %s", m.Error)
		}
		return m
	case <-time.After(20 * time.Second):
		f.t.Fatal("timeout")
	}
	return spool.Meeting{}
}

// A meeting processed here without an account, from the recording to the search.
func TestLocalMeeting(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.call("POST", "/local/recording", Start{Title: "Offerta Rossi", Participants: []meeting.Participant{{Name: "Anna Rossi", Email: "anna@rossi.it"}}}, 200)
	f.until(12 * time.Second)
	if n := len(f.call("GET", "/local/live", nil, 200)["segments"].([]any)); n == 0 {
		for i := 0; len(f.call("GET", "/local/live", nil, 200)["segments"].([]any)) == 0; i++ {
			if i == 100 {
				t.Fatal("no live transcript")
			}
			time.Sleep(30 * time.Millisecond) // the worker had no time yet
		}
	}
	f.call("POST", "/local/recording/note", map[string]string{"text": "Chiedere lo sconto"}, 200)
	f.call("POST", "/local/recording/stop", nil, 200)
	m := f.wait()
	if len(f.mock.Meetings()) != 0 {
		t.Error("a local meeting reached the backend")
	}
	base := "/v1/meetings/" + m.ServerID
	list := f.call("GET", "/v1/meetings", nil, 200)["items"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["title"] != "Offerta Rossi" {
		t.Fatalf("%v", list)
	}
	tr := f.call("GET", base+"/transcript", nil, 200)["segments"].([]any)
	who := map[string]bool{}
	for _, s := range tr {
		who[s.(map[string]any)["speaker"].(map[string]any)["label"].(string)] = true
	}
	if !who["me"] || !who["speaker_1"] {
		t.Errorf("speakers: %v %v", who, tr)
	}
	f.call("PUT", base+"/speakers/speaker_1", meeting.Participant{Name: "Anna Rossi", Email: "anna@rossi.it"}, 200)
	if md := f.call("GET", base+"/markdown?transcript=1", nil, 200)["text"].(string); !strings.Contains(md, "Anna Rossi") {
		t.Errorf("markdown: %s", md)
	}
	if n := len(f.call("GET", "/v1/search?q=preventivi", nil, 200)["items"].([]any)); n == 0 {
		t.Error("search finds nothing")
	}
	if a := f.call("POST", "/v1/chats", map[string]string{"text": "Quando mandiamo il preventivo?"}, 200)["text"].(string); !strings.Contains(a, "event: done") || !strings.Contains(a, "Offerta Rossi") {
		t.Errorf("chat: %s", a)
	}
	f.call("POST", base+"/shares", map[string]string{}, 409)
	f.call("PATCH", base, map[string]string{"title": "Rossi, offerta"}, 200)
	if got := f.call("GET", base+"/summary", nil, 200)["title"]; got != "Rossi, offerta" {
		t.Errorf("title: %v", got)
	}
	if n := len(f.call("GET", "/v1/people", nil, 200)["items"].([]any)); n != 1 {
		t.Errorf("people: %d", n)
	}
	f.call("DELETE", base, nil, 200)
	f.call("GET", base, nil, 401)
}

// What the user deletes disappears from the disk and from the text.
func TestForgetTheLastMinutes(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.call("POST", "/local/recording", Start{Title: "Prova"}, 200)
	f.until(12 * time.Second)
	f.call("POST", "/local/recording/note", map[string]string{"text": "segreto"}, 200)
	id := f.Core.Recorder.Status().MeetingID
	f.call("POST", "/local/recording/forget", map[string]float64{"minutes": 0.1}, 200)
	rm, err := f.Core.Spool.Meeting(id)
	if err != nil || len(rm.Forgotten) != 1 || rm.Forgotten[0].To-rm.Forgotten[0].From != 6000 || rm.Forgotten[0].To < 12000 {
		t.Fatalf("forgotten: %+v %v", rm.Forgotten, err)
	}
	gone := rm.Forgotten[0]
	refs, err := f.Core.Spool.PendingChunks(id)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, r := range refs {
		c, err := f.Core.Spool.ReadChunk(r)
		if err != nil {
			t.Fatal(err)
		}
		pcm, _ := wav.Decode(c.WAV)
		for i, s := range pcm {
			if ms := c.StartMs + wav.Ms(i); ms >= gone.From && ms < gone.To {
				checked++
				if s != 0 {
					t.Fatalf("sound at %d ms", ms)
				}
			}
		}
	}
	if checked < wav.Rate { // the last block may still be in memory
		t.Fatalf("only %d samples to check", checked)
	}
	f.call("POST", "/local/recording/stop", nil, 200)
	m := f.wait()
	rec, err := f.Core.Archive.Get(m.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Notes) != 0 {
		t.Errorf("notes: %v", rec.Notes)
	}
}

func TestForgetReachesTheBackend(t *testing.T) {
	t.Parallel()
	f := setup(t, func(c *config.Config, _ *app.Options) { c.Processing = "cloud" })
	f.call("POST", "/local/recording", Start{}, 401)
	f.call("POST", "/local/signin", nil, 200)
	f.call("POST", "/local/recording", Start{Title: "Nel cloud"}, 200)
	f.until(12 * time.Second)
	f.call("POST", "/local/recording/forget", map[string]float64{"minutes": 0.1}, 200)
	f.call("POST", "/local/recording/stop", nil, 200)
	f.wait()
	if r := f.mock.Redactions(); len(r) != 1 || r[0].To-r[0].From != 6000 {
		t.Errorf("redactions: %+v", r)
	}
	if n := len(f.call("GET", "/v1/meetings", nil, 200)["items"].([]any)); n != 1 {
		t.Errorf("%d meetings", n)
	}
}

func TestCompanyRules(t *testing.T) {
	t.Parallel()
	f := setup(t, func(c *config.Config, o *app.Options) {
		c.Processing = "cloud"
		c.Email = "io@acme.it"
		o.Managed = &policy.Policy{Processing: "local", RequireNotice: true, BlockExternal: true, DisableDictate: true}
	})
	if st := f.State(); !st.Local {
		t.Error("the rule about the place of processing is ignored")
	}
	outsider := []meeting.Participant{{Email: "x@altra.it"}}
	code := func(in any) any {
		return f.call("POST", "/local/recording", in, map[bool]int{true: 403, false: 409}[in.(Start).Notified])["error"].(map[string]any)["code"]
	}
	if c := code(Start{Participants: outsider, Notified: true}); c != "policy_violation" {
		t.Error(c)
	}
	if c := code(Start{Participants: []meeting.Participant{{Email: "y@acme.it"}}}); c != "notice_required" {
		t.Error(c)
	}
	f.call("POST", "/local/dictate", nil, 403)
	f.call("POST", "/local/recording", Start{Notified: true}, 200)
	f.call("POST", "/local/recording/discard", nil, 200)
	var log bytes.Buffer
	if err := f.Core.Audit.Copy(&log); err != nil || !strings.Contains(log.String(), "recording.discard") {
		t.Errorf("audit: %s %v", log.String(), err)
	}
}

func TestReminder(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	now := time.Now()
	f.agenda = []Event{{ID: "e1", Title: "Punto con Anna", Start: now.Add(50 * time.Second), End: now.Add(time.Hour), JoinURL: "https://zoom.us/j/1", Platform: "zoom", Participants: []meeting.Participant{{Email: "anna@rossi.it"}}}}
	f.Remind(now)
	f.Remind(now)
	if len(f.shell.notes) != 1 || f.shell.notes[0].Action != "Partecipa e registra" {
		t.Fatalf("%+v", f.shell.notes)
	}
	f.shell.notes[0].OnAction()
	st := f.Core.Recorder.Status()
	if st.State != recorder.StateRecording || st.Title != "Punto con Anna" || st.Platform != "zoom" || f.shell.urls[0] != "https://zoom.us/j/1" {
		t.Errorf("%+v %v", st, f.shell.urls)
	}
	_, _ = f.Core.Recorder.Discard()
}

func TestMarkdownFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := setup(t, func(c *config.Config, _ *app.Options) { c.MarkdownDir = dir })
	f.library.write("a", "Riunioni", "2026-01-02 Prezzi: A/B", "uno")
	f.library.write("b", "Riunioni", "2026-01-02 Prezzi: A/B", "due")
	f.library.write("a", "Riunioni", "2026-01-02 Listino", "tre")
	read := func(n string) string { b, _ := os.ReadFile(filepath.Join(dir, "Riunioni", n)); return string(b) }
	if read("2026-01-02 Listino.md") != "tre" || read("2026-01-02 Prezzi A B 2.md") != "due" || read("2026-01-02 Prezzi A B.md") != "" {
		t.Error("wrong files")
	}
	f.library.forget("b")
	if read("2026-01-02 Prezzi A B 2.md") != "" {
		t.Error("not deleted")
	}
}

// With the real models: BOTLESS_MODELS points to a folder with them.
func TestImportWithRealModels(t *testing.T) {
	models := os.Getenv("BOTLESS_MODELS")
	if models == "" {
		t.Skip("BOTLESS_MODELS not set")
	}
	eng, err := speech.New(speech.FromDir(models))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	f := setup(t, func(c *config.Config, o *app.Options) {
		o.Speech = func() (ondevice.Speech, error) { return eng, nil }
		o.LLM = func() (llm.Client, error) { return nil, nil }
	})
	pcm, err := decodeMedia(context.Background(), "../../../testdata/system.wav")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[audio.Track]int{audio.TrackSystem: -1}
	m := spool.Meeting{ClientID: "imp", Title: "Importata", Platform: "other", Detection: "import", LanguageHint: "auto", StartedAt: time.Now(), DurationMs: wav.Ms(len(pcm)), State: spool.StateRecording, Local: true, LastSeq: refs}
	if err := f.Core.Spool.SaveMeeting(m); err != nil {
		t.Fatal(err)
	}
	for i, seq := 0, 0; i < len(pcm); i, seq = i+15*wav.Rate, seq+1 {
		part := pcm[i:min(len(pcm), i+15*wav.Rate)]
		if err := f.Core.Spool.PutChunk("imp", chunk(seq, i, part)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Core.Spool.Update("imp", func(x *spool.Meeting) error { x.State = spool.StateFinalizing; return nil }); err != nil {
		t.Fatal(err)
	}
	f.Core.Processor.Kick()
	select {
	case m = <-f.ready:
	case <-time.After(2 * time.Minute):
		t.Fatal("timeout")
	}
	rec, err := f.Core.Archive.Get(m.ServerID)
	if err != nil {
		t.Fatal(m.Error, err)
	}
	who := map[string]int{}
	for _, s := range rec.Transcript.Segments {
		who[s.Speaker.Label]++
	}
	t.Logf("%s, %v\n%s", rec.Language, who, rec.Summary.Overview)
	if rec.Language != "it" || len(who) < 2 {
		t.Error("language or voices are wrong")
	}
}
