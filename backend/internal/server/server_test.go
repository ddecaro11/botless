package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/pipeline"
	"github.com/ddecaro11/botless/backend/internal/safehttp"
	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/wav"
)

// fakeSTT "hears" one word per second of non-silent audio, named after the
// value of the samples, so tests can tell which audio was heard.
type fakeSTT struct{}

func (fakeSTT) Name() string { return "fake" }
func (fakeSTT) Transcribe(_ context.Context, pcm []int16, _ stt.Options) ([]stt.Segment, error) {
	var out []stt.Segment
	for i := 0; i+wav.Rate <= len(pcm); i += wav.Rate {
		if v := pcm[i+wav.Rate/2]; v != 0 {
			w := fmt.Sprintf("parola%d budget riunione cliente", v)
			at := wav.Ms(i)
			out = append(out, stt.Segment{StartMs: at, EndMs: at + 1000, Text: w, Words: []stt.Word{{StartMs: at, EndMs: at + 1000, Text: " " + w}}, Language: "it"})
		}
	}
	return out, nil
}

type fakeVoices struct{}

func (fakeVoices) Diarize(_ context.Context, pcm []int16, _ int) ([]stt.Turn, error) {
	if ms := wav.Ms(len(pcm)); ms > 60000 { // long ones have two people
		return []stt.Turn{{StartMs: 0, EndMs: ms / 2, Speaker: 0}, {StartMs: ms / 2, EndMs: ms, Speaker: 1}}, nil
	}
	return []stt.Turn{{StartMs: 0, EndMs: wav.Ms(len(pcm)), Speaker: 0}}, nil
}
func (fakeVoices) Embed(pcm []int16) ([]float32, error) {
	return []float32{float32(pcm[len(pcm)/2]), 1}, nil
}

type outbox struct {
	mu   sync.Mutex
	last map[string]string
}

func (o *outbox) Send(to, subject, body string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.last == nil {
		o.last = map[string]string{}
	}
	o.last[to] = subject + "\n" + body
	return nil
}

type env struct {
	t    *testing.T
	s    *Server
	srv  *httptest.Server
	mail *outbox
}

func setup(t *testing.T) *env {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	t.Parallel()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := store.NewID("test")
	if _, err := c.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	u.Path = "/" + name
	db, err := store.Open(ctx, u.String(), bytes.Repeat([]byte{7}, 32), store.Dir(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	p := &pipeline.Pipeline{DB: db, STT: fakeSTT{}, Diarizer: fakeVoices{}, Voice: fakeVoices{}}
	e := &env{t: t, mail: &outbox{}}
	e.srv = httptest.NewUnstartedServer(nil)
	e.srv.Start()
	e.s = New(Config{PublicURL: e.srv.URL, Dev: true}, db, p, e.mail)
	e.srv.Config.Handler = e.s
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { p.Run(run, 2, 2); close(done) }()
	go e.s.Listen(run)
	t.Cleanup(func() {
		stop()
		<-done
		e.srv.CloseClientConnections()
		e.srv.Close()
		db.Close()
		_, _ = c.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = c.Close(ctx)
	})
	return e
}

type client struct {
	e     *env
	email string
	token string
	web   *http.Client
	rt    string
}

// codeRE finds the login code in the email.
var codeRE = regexp.MustCompile(`\d{6}`)

// login goes through the pages like a person, then through OAuth like the app.
func (e *env) login(email string) *client {
	e.t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &client{e: e, email: email, web: &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(r.URL.String(), "http://127.0.0.1:1/") {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
	c.form("/login", url.Values{"email": {email}})
	c.form("/login/code", url.Values{"email": {email}, "code": {codeRE.FindString(e.mail.last[email])}})
	code, verifier := c.authorize()
	resp := c.exchange(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {"http://127.0.0.1:1/callback"}})
	c.token, c.rt = resp["access_token"], resp["refresh_token"]
	if c.token == "" {
		e.t.Fatalf("no token: %v", resp)
	}
	return c
}

func (c *client) form(path string, v url.Values) string {
	c.e.t.Helper()
	r, err := c.web.PostForm(c.e.srv.URL+path, v)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func (c *client) authorize() (code, verifier string) {
	c.e.t.Helper()
	verifier = strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {"botless-desktop"}, "redirect_uri": {"http://127.0.0.1:1/callback"}, "state": {"xyz"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	r, err := c.web.Get(c.e.srv.URL + "/oauth/authorize?" + q.Encode())
	if err != nil {
		c.e.t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	m := regexp.MustCompile(`name="token" value="([^"]+)"`).FindSubmatch(b)
	if m == nil {
		c.e.t.Fatalf("no consent page: %s", b)
	}
	action := regexp.MustCompile(`action="([^"]+)"`).FindStringSubmatch(string(b))
	if action == nil {
		c.e.t.Fatal("no form in the consent page")
	}
	r, err = c.web.PostForm(c.e.srv.URL+html.UnescapeString(action[1]), url.Values{"token": {string(m[1])}})
	if err != nil {
		c.e.t.Fatal(err)
	}
	r.Body.Close()
	loc, _ := url.Parse(r.Header.Get("Location"))
	if loc.Query().Get("state") != "xyz" {
		c.e.t.Fatalf("redirect %v", loc)
	}
	return loc.Query().Get("code"), verifier
}

func (c *client) exchange(v url.Values) map[string]string {
	v.Set("client_id", "botless-desktop")
	r, err := http.PostForm(c.e.srv.URL+"/oauth/token", v)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer r.Body.Close()
	var raw map[string]any
	_ = json.NewDecoder(r.Body).Decode(&raw)
	out := map[string]string{}
	for k, x := range raw {
		out[k] = fmt.Sprint(x)
	}
	return out
}

type obj = map[string]any

// do calls the API and fails the test unless the status is the expected one.
func (c *client) do(want int, method, path string, body any, headers ...string) obj {
	c.e.t.Helper()
	var rd io.Reader
	if b, ok := body.([]byte); ok {
		rd = bytes.NewReader(b)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.e.srv.URL+path, rd)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != want {
		c.e.t.Fatalf("%s %s: %d, want %d: %s", method, path, r.StatusCode, want, b)
	}
	var out obj
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = obj{"_": string(b)}
	}
	return out
}

func code(o obj) string {
	e, _ := o["error"].(obj)
	s, _ := e["code"].(string)
	return s
}

func newMeeting(id string, people ...obj) obj {
	return obj{"client_meeting_id": id, "title": "Riunione del 01/01", "started_at": "2026-12-01T10:00:00Z", "platform": "zoom", "detection": "auto", "language_hint": "auto", "template": "general",
		"participants": people, "audio": obj{"codec": "pcm_s16le", "container": "wav", "sample_rate": 16000, "channels": 1, "tracks": []string{"mic", "system"}}}
}

func pcm(seconds int, v int16) []byte {
	p := make([]int16, seconds*wav.Rate)
	for i := range p {
		p[i] = v
	}
	return wav.Encode(p)
}

func (c *client) chunk(want int, id, track string, seq int, startMs int64, b []byte) obj {
	c.e.t.Helper()
	h := sha256.Sum256(b)
	return c.do(want, "PUT", fmt.Sprintf("/v1/meetings/%s/tracks/%s/chunks/%d", id, track, seq), b, "Content-Type", "audio/wav",
		"X-Chunk-Start-Ms", fmt.Sprint(startMs), "X-Chunk-Duration-Ms", fmt.Sprint(max(0, int64(len(b)-44)/32)), "X-Content-SHA256", hex.EncodeToString(h[:]))
}

func (c *client) wait(id, status string) obj {
	c.e.t.Helper()
	for range 200 {
		if m := c.do(200, "GET", "/v1/meetings/"+id, nil); m["status"] == status {
			return m
		} else if m["status"] == "failed" {
			c.e.t.Fatalf("failed: %v", m)
		}
		time.Sleep(50 * time.Millisecond)
	}
	c.e.t.Fatalf("meeting never became %s", status)
	return nil
}

// record makes a finished meeting: 10 s of the user, 10 s of somebody else.
func (c *client) record(clientID string, voice int16, people ...obj) string {
	c.e.t.Helper()
	id := c.do(201, "POST", "/v1/meetings", newMeeting(clientID, people...))["id"].(string)
	c.chunk(201, id, "mic", 0, 0, pcm(10, 1))
	c.chunk(201, id, "system", 0, 0, wav.Encode(make([]int16, 10*wav.Rate)))
	c.chunk(201, id, "system", 1, 10000, pcm(10, voice))
	c.do(202, "POST", "/v1/meetings/"+id+"/finalize", obj{"ended_at": "2026-12-01T10:00:20Z", "duration_ms": 20000, "last_seq": obj{"mic": 0, "system": 1}})
	c.wait(id, "ready")
	return id
}

func TestContract(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	if me := a.do(200, "GET", "/v1/me", nil); me["email"] != "anna@example.com" || me["plan"] != "free" {
		t.Fatal(me)
	}
	m := a.do(201, "POST", "/v1/meetings", newMeeting("c1", obj{"name": "Bruno Neri", "email": "bruno@example.com"}))
	id := m["id"].(string)
	if again := a.do(200, "POST", "/v1/meetings", newMeeting("c1")); again["id"] != id {
		t.Fatal("not idempotent")
	}
	if c := code(a.do(422, "POST", "/v1/meetings", obj{"client_meeting_id": "x", "title": "x", "started_at": "2026-12-01T10:00:00Z", "platform": "zoom"})); c != "unsupported_audio_format" {
		t.Error(c)
	}
	first := pcm(10, 5)
	a.chunk(201, id, "mic", 0, 0, first)
	if r := a.chunk(200, id, "mic", 0, 0, first); r["duplicate"] != true {
		t.Error(r)
	}
	if c := code(a.chunk(409, id, "mic", 0, 0, pcm(10, 6))); c != "chunk_conflict" {
		t.Error(c)
	}
	if c := code(a.do(400, "PUT", "/v1/meetings/"+id+"/tracks/mic/chunks/1", first, "X-Chunk-Start-Ms", "0", "X-Chunk-Duration-Ms", "1", "X-Content-SHA256", strings.Repeat("0", 64))); c != "checksum_mismatch" {
		t.Error(c)
	}
	if c := code(a.chunk(415, id, "mic", 1, 0, []byte("not audio"))); c != "unsupported_audio_format" {
		t.Error(c)
	}
	if c := code(a.do(413, "PUT", "/v1/meetings/"+id+"/tracks/mic/chunks/1", make([]byte, maxChunkBytes+1), "X-Chunk-Start-Ms", "0", "X-Chunk-Duration-Ms", "1", "X-Content-SHA256", strings.Repeat("0", 64))); c != "chunk_too_large" {
		t.Error(c)
	}
	// Out of order, and with a pause: 40 s are missing on both tracks.
	a.chunk(201, id, "system", 1, 50000, pcm(10, 8))
	fin := obj{"ended_at": "2026-12-01T10:01:00Z", "duration_ms": 60000, "last_seq": obj{"mic": 0, "system": 1}, "notes": []obj{{"offset_ms": 1000, "text": "Nota importante"}}}
	r := a.do(409, "POST", "/v1/meetings/"+id+"/finalize", fin)
	if code(r) != "missing_chunks" || fmt.Sprint(r["error"].(obj)["details"]) != "map[missing:map[system:[0]]]" {
		t.Error(r)
	}
	if c := code(a.do(409, "GET", "/v1/meetings/"+id+"/summary", nil)); c != "not_ready" {
		t.Error(c)
	}
	a.chunk(201, id, "system", 0, 0, pcm(10, 7))
	a.do(202, "POST", "/v1/meetings/"+id+"/finalize", fin)
	a.do(200, "POST", "/v1/meetings/"+id+"/finalize", fin)
	if c := code(a.chunk(409, id, "mic", 1, 60000, pcm(1, 1))); c != "meeting_not_recording" {
		t.Error(c)
	}
	a.chunk(200, id, "mic", 0, 0, first) // a repeated chunk is still fine
	if done := a.wait(id, "ready"); done["language"] != "it" {
		t.Error(done)
	}
	tr := a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)
	s := fmt.Sprint(tr)
	if !strings.Contains(s, "parola8") || !strings.Contains(s, "start_ms:50000") || !strings.Contains(s, "Bruno Neri") {
		t.Error(s)
	}
	if sum := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/summary", nil)); !strings.Contains(sum, "Nota importante") {
		t.Error(sum)
	}
	// The audio is gone once it has been transcribed.
	var left int
	_ = e.s.DB.QueryRow(context.Background(), `SELECT count(*) FROM chunks WHERE blob_key <> ''`).Scan(&left)
	if left != 0 {
		t.Errorf("%d recordings left", left)
	}
	// Nobody else sees it, in any way.
	b := e.login("bruno@example.com")
	for _, p := range []string{"", "/summary", "/transcript", "/live", "/events"} {
		b.do(404, "GET", "/v1/meetings/"+id+p, nil)
	}
	b.do(404, "DELETE", "/v1/meetings/"+id, nil)
	b.do(404, "PATCH", "/v1/meetings/"+id, obj{"title": "x"})
	b.do(404, "POST", "/v1/meetings/"+id+"/redact", obj{"from_ms": 0, "to_ms": 10})
	b.do(404, "DELETE", "/v1/meetings/"+id+"/tracks/mic/chunks?from_ms=0", nil)
	b.chunk(404, id, "mic", 9, 0, first)
	a.do(204, "DELETE", "/v1/meetings/"+id, nil)
	a.do(404, "DELETE", "/v1/meetings/"+id, nil)
}

func TestPagination(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	for i := range 5 {
		a.do(201, "POST", "/v1/meetings", newMeeting(fmt.Sprint(i))) // all start at the same time
	}
	seen, cursor := map[string]bool{}, ""
	for range 5 {
		r := a.do(200, "GET", "/v1/meetings?limit=2&cursor="+cursor, nil)
		for _, m := range r["items"].([]any) {
			seen[m.(obj)["id"].(string)] = true
		}
		if cursor, _ = r["next_cursor"].(string); cursor == "" {
			break
		}
	}
	if len(seen) != 5 {
		t.Fatalf("saw %d of 5", len(seen))
	}
}

func TestTokens(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	next := a.exchange(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.rt}})
	if next["access_token"] == "" || next["refresh_token"] == a.rt {
		t.Fatal(next)
	}
	// The answer may get lost: asking again right away works.
	if again := a.exchange(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.rt}}); again["access_token"] == "" {
		t.Fatal(again)
	}
	// Much later it means the token was stolen: everything is closed.
	_, _ = e.s.DB.Exec(context.Background(), `UPDATE tokens SET last_used_at = now() - interval '1 hour' WHERE used`)
	if r := a.exchange(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.rt}}); r["error"] != "invalid_grant" {
		t.Fatal(r)
	}
	a.token = next["access_token"]
	a.do(401, "GET", "/v1/me", nil)

	b := e.login("bruno@example.com")
	code, _ := b.authorize()
	good := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {"wrong"}, "redirect_uri": {"http://127.0.0.1:1/callback"}}
	if r := b.exchange(good); r["error"] != "invalid_grant" {
		t.Fatal(r)
	}
	good.Set("code_verifier", strings.Repeat("v", 50))
	if r := b.exchange(good); r["error"] != "invalid_grant" {
		t.Fatal("a code worked twice")
	}
	r, _ := http.PostForm(e.srv.URL+"/oauth/revoke", url.Values{"token": {b.rt}})
	r.Body.Close()
	b.do(401, "GET", "/v1/me", nil)
}

func TestSignInIsProtected(t *testing.T) {
	e := setup(t)
	jar, _ := cookiejar.New(nil)
	c := &client{e: e, web: &http.Client{Jar: jar}}
	c.form("/login", url.Values{"email": {"vittima@example.com"}})
	right := codeRE.FindString(e.mail.last["vittima@example.com"])
	wrong := "000000"
	if right == wrong {
		wrong = "111111"
	}
	for range 5 {
		c.form("/login/code", url.Values{"email": {"vittima@example.com"}, "code": {wrong}})
	}
	if b := c.form("/login/code", url.Values{"email": {"vittima@example.com"}, "code": {right}}); !strings.Contains(b, "errato o scaduto") {
		t.Error("the code survived five wrong attempts")
	}
	for in, want := range map[string]string{"/x?a=1": "/x?a=1", "//evil.com": "/", "https://evil.com": "/", `/\evil.com`: "/", "": "/"} {
		if got := next(in); got != want {
			t.Errorf("next(%q) = %q", in, got)
		}
	}
	for in, want := range map[string]bool{"http://127.0.0.1:99/callback": true, "http://[::1]:1/callback": true, "http://127.0.0.1.evil.com/callback": false, "https://evil.com/callback": false, "http://127.0.0.1/other": false, "http://a@127.0.0.1/callback": false} {
		if loopback(in) != want {
			t.Errorf("loopback(%q) != %v", in, want)
		}
	}
	// The web cookie alone is not enough to change data.
	a := e.login("anna@example.com")
	req, _ := http.NewRequest("PATCH", e.srv.URL+"/v1/me", strings.NewReader(`{"name":"x"}`))
	r, _ := a.web.Do(req)
	r.Body.Close()
	if r.StatusCode != 401 {
		t.Errorf("cross-site request accepted: %d", r.StatusCode)
	}
	req, _ = http.NewRequest("PATCH", e.srv.URL+"/v1/me", strings.NewReader(`{"name":"Anna"}`))
	req.Header.Set("X-Botless", "1")
	r, _ = a.web.Do(req)
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Errorf("web app refused: %d", r.StatusCode)
	}
}

func TestForget(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	id := a.do(201, "POST", "/v1/meetings", newMeeting("c1"))["id"].(string)
	a.chunk(201, id, "mic", 0, 0, pcm(20, 11))
	time.Sleep(700 * time.Millisecond) // already transcribed, at least in part
	a.do(204, "POST", "/v1/meetings/"+id+"/redact", obj{"from_ms": 5000, "to_ms": 25000})
	b := append(make([]int16, 0), make([]int16, 10*wav.Rate)...)
	for i := range b {
		b[i] = 12
		if i >= 5*wav.Rate {
			b[i] = 13
		}
	}
	a.chunk(201, id, "mic", 1, 20000, wav.Encode(b)) // arrives later, half inside
	a.do(202, "POST", "/v1/meetings/"+id+"/finalize", obj{"ended_at": "2026-12-01T10:01:00Z", "duration_ms": 30000, "last_seq": obj{"mic": 1, "system": -1}})
	a.wait(id, "ready")
	s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil))
	if strings.Contains(s, "parola12") || !strings.Contains(s, "parola11") || !strings.Contains(s, "parola13") || strings.Count(s, "parola11") > 5 {
		t.Error(s)
	}
	// After the fact: the transcript shrinks and the summary is written again.
	a.do(204, "POST", "/v1/meetings/"+id+"/redact", obj{"from_ms": 0, "to_ms": 24000})
	a.wait(id, "ready")
	for _, p := range []string{"/transcript", "/summary"} {
		if s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+p, nil)); strings.Contains(s, "parola11") {
			t.Error(p, s)
		}
	}
}

func TestVoicesAcrossMeetings(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	guests := []obj{{"name": "Bruno Neri", "email": "bruno@example.com"}, {"name": "Carla Blu", "email": "carla@example.com"}}
	first := a.record("c0", 900, guests...)
	a.do(200, "PUT", "/v1/meetings/"+first+"/speakers/speaker_1", obj{"name": "Bruno Neri", "email": "bruno@example.com"})
	var n int
	_ = e.s.DB.QueryRow(context.Background(), `SELECT count(*) FROM voiceprints`).Scan(&n)
	if n != 0 {
		t.Fatal("voice stored without consent")
	}
	a.do(200, "PATCH", "/v1/me", obj{"settings": obj{"voiceprints": true}})
	id := a.record("c1", 900, guests...)
	if s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)); strings.Contains(s, "Bruno") {
		t.Fatal("named an unknown voice")
	}
	a.do(200, "PUT", "/v1/meetings/"+id+"/speakers/speaker_1", obj{"name": "Bruno Neri", "email": "bruno@example.com"})
	id = a.record("c2", 905, guests...)
	if s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)); !strings.Contains(s, "Bruno Neri") {
		t.Error("known voice not recognized", s)
	}
	// Turning it off erases the voices.
	a.do(200, "PATCH", "/v1/me", obj{"settings": obj{"voiceprints": false}})
	_ = e.s.DB.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM voiceprints) + (SELECT count(*) FROM meetings WHERE voices <> '{}')`).Scan(&n)
	if n != 0 {
		t.Error("voices kept after withdrawal")
	}
}

func TestLiveEvents(t *testing.T) {
	e := setup(t)
	a := e.login("anna@example.com")
	m := newMeeting("c1")
	m["live"] = true
	r := a.do(201, "POST", "/v1/meetings", m)
	id := r["id"].(string)
	if fmt.Sprint(r["upload"].(obj)["chunk_seconds"]) != "10" {
		t.Error(r)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/meetings/"+id+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make(chan string, 1)
	go func() {
		var all []byte
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			all = append(all, buf[:n]...)
			if err != nil || strings.Contains(string(all), "parola3") {
				got <- string(all)
				return
			}
		}
	}()
	a.chunk(201, id, "mic", 0, 0, pcm(10, 3))
	select {
	case s := <-got:
		if !strings.Contains(s, "parola3") || !strings.Contains(s, `"status":"recording"`) {
			t.Error(s)
		}
	case <-time.After(10 * time.Second):
		t.Error("no live transcript")
	}
}

func init() { safehttp.AllowPrivate = true }
