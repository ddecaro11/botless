package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/wav"
)

// fakeLLM calls the tools it is told to, then answers with what they said.
type fakeLLM struct {
	mu    sync.Mutex
	calls []string // "tool {json}"
	last  []llm.Message
	reply string
}

func (f *fakeLLM) Name() string { return "fake" }
func (f *fakeLLM) Window() int  { return 100000 }
func (f *fakeLLM) Complete(_ context.Context, r llm.Request) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reply == "" {
		return "", llm.ErrRefused
	}
	return f.reply, nil
}
func (f *fakeLLM) Chat(ctx context.Context, _ string, h []llm.Message, tools []llm.Tool, on func(string)) (string, error) {
	f.last = h
	out := ""
	for _, c := range f.calls {
		name, in, _ := strings.Cut(c, " ")
		for _, t := range tools {
			if t.Name == name {
				r, err := t.Run(ctx, json.RawMessage(in))
				if err != nil {
					r = "ERR " + err.Error()
				}
				out += r + "\n"
			}
		}
	}
	on(out)
	return out, nil
}

func (c *client) list(path string) []any {
	c.e.t.Helper()
	l, _ := c.do(200, "GET", path, nil)["items"].([]any)
	return l
}

// eventually waits for background jobs.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 200 {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("never happened: " + what)
}

func TestSearchAndAgent(t *testing.T) {
	e := setup(t)
	f := &fakeLLM{}
	e.s.DefaultLLM = f
	a, b := e.login("anna@example.com"), e.login("bruno@example.com")
	id := a.record("c1", 700, obj{"name": "Carla Blu", "email": "carla@example.com"})
	note := a.do(201, "POST", "/v1/notes", obj{"title": "Trattativa", "body": "Il cliente chiede uno sconto del dieci per cento."})["id"].(string)
	eventually(t, "indexing", func() bool {
		return len(a.list("/v1/search?q=parola700")) > 0 && len(a.list("/v1/search?q=sconti+dei+clienti")) > 0
	})
	if l := b.list("/v1/search?q=parola700+sconto"); len(l) != 0 {
		t.Fatal("search leaks", l)
	}
	if l := a.list("/v1/search?q=parola700&participant=carla&from=2026-12-01&to=2026-12-01"); len(l) == 0 {
		t.Error("filters lose the meeting")
	}
	if l := a.list("/v1/search?q=parola700&to=2026-11-01"); len(l) != 0 {
		t.Error("date filter ignored")
	}

	f.calls = []string{`search {"query":"parola700","from":"","to":"","participant":""}`, `get_transcript {"meeting_id":"` + id + `","from_minute":0,"to_minute":5}`,
		`create_note {"title":"Da fare","body":"testo","meeting_id":""}`, `update_note {"note_id":"` + note + `","title":"x","body":"y"}`}
	out := a.do(200, "POST", "/v1/chats", obj{"text": "Di cosa abbiamo parlato?", "meeting_id": id})["_"].(string)
	if !strings.Contains(out, "event: text") || !strings.Contains(out, "event: done") || !strings.Contains(out, "parola700") {
		t.Fatal(out)
	}
	var done struct {
		Chat    string `json:"chat_id"`
		Message ChatMessage
	}
	_ = json.Unmarshal([]byte(out[strings.LastIndex(out, "data: ")+6:]), &done)
	if len(done.Message.Actions) != 2 || len(done.Message.Sources) == 0 {
		t.Fatal(out)
	}
	if n := len(a.list("/v1/notes")); n != 1 {
		t.Fatal("the agent wrote without asking")
	}
	act := func(i int) string { return "/v1/chats/" + done.Chat + "/actions/" + done.Message.Actions[i].ID }
	b.do(404, "POST", act(0), obj{"approve": true})
	if r := a.do(200, "POST", act(0), obj{"approve": true}); r["status"] != "done" {
		t.Fatal(r)
	}
	a.do(409, "POST", act(0), obj{"approve": true})
	a.do(200, "POST", act(1), obj{"approve": false})
	if n := len(a.list("/v1/notes")); n != 2 {
		t.Fatal("notes:", n)
	}
	if a.do(200, "GET", "/v1/notes/"+note, nil)["title"] != "Trattativa" {
		t.Error("a rejected change was applied")
	}
	f.calls = nil
	a.do(200, "POST", "/v1/chats/"+done.Chat, obj{"text": "E poi?"})
	if len(f.last) != 3 || !strings.Contains(f.last[1].Text, "Status: done") || !strings.Contains(f.last[1].Text, "Status: rejected") {
		t.Error("history", f.last)
	}
	b.do(404, "GET", "/v1/chats/"+done.Chat, nil)
	f.calls = []string{`get_meeting {"meeting_id":"` + id + `"}`, `get_note {"note_id":"` + note + `"}`, `search {"query":"sconto","from":"","to":"","participant":""}`}
	if out := b.do(200, "POST", "/v1/chats", obj{"text": "x"})["_"].(string); strings.Contains(out, "sconto del dieci") || strings.Contains(out, "parola") {
		t.Fatal("agent leaks", out)
	}
	f.reply = "Testo breve"
	if r := a.do(200, "POST", "/v1/meetings/"+id+"/actions", obj{"action": "tldr"}); r["text"] != "Testo breve" {
		t.Error(r)
	}

	// The same tools over MCP.
	call := func(c *client, want int, body string) string {
		return fmt.Sprint(c.do(want, "POST", "/mcp", []byte(body)))
	}
	if s := call(a, 200, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`); !strings.Contains(s, "2025-03-26") {
		t.Error(s)
	}
	ro := *a
	ro.token = a.do(201, "POST", "/v1/api_keys", obj{"name": "claude"})["key"].(string)
	if s := call(&ro, 200, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); !strings.Contains(s, "search") || strings.Contains(s, "create_note") {
		t.Error("read-only key", s)
	}
	if s := call(&ro, 200, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_note","arguments":{"title":"x","body":"y","meeting_id":""}}}`); !strings.Contains(s, "Unknown tool") {
		t.Error(s)
	}
	if s := call(&ro, 200, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_meeting","arguments":{"meeting_id":"`+id+`"}}}`); !strings.Contains(s, "parola") {
		t.Error(s)
	}
	ro.do(403, "POST", "/v1/notes", obj{"title": "x"})
	ro.token = "bk_wrong"
	call(&ro, 401, `{}`)
}

func TestSharing(t *testing.T) {
	e := setup(t)
	a, b, c := e.login("anna@acme.it"), e.login("bruno@example.com"), e.login("carla@acme.it")
	id := a.record("c1", 7)
	get := func(address string, web *http.Client) (int, string) {
		r, err := web.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		x, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(x)
	}
	link := a.do(201, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "link"})
	if s, body := get(link["url"].(string), http.DefaultClient); s != 200 || !strings.Contains(body, "Riunione del 01/01") || strings.Contains(body, "<summary>Trascrizione") {
		t.Fatal(s, body)
	}
	if s, body := get(link["url"].(string)+".md", http.DefaultClient); s != 200 || !strings.HasPrefix(body, "# ") {
		t.Fatal(s, body)
	}
	a.do(204, "DELETE", "/v1/meetings/"+id+"/shares/"+link["id"].(string), nil)
	if s, _ := get(link["url"].(string), http.DefaultClient); s != 404 {
		t.Fatal("revoked link works")
	}
	b.do(404, "GET", "/v1/meetings/"+id, nil)
	b.do(404, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "link"})
	inv := a.do(201, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "invite", "target": "bruno@example.com", "role": "viewer"})
	if !strings.Contains(e.mail.last["bruno@example.com"], inv["url"].(string)) {
		t.Error("no email")
	}
	if m := b.do(200, "GET", "/v1/meetings/"+id, nil); m["can_edit"] != false || m["notes"] != nil {
		t.Error(m)
	}
	b.do(200, "GET", "/v1/meetings/"+id+"/summary", nil)
	b.do(403, "GET", "/v1/meetings/"+id+"/transcript", nil)
	b.do(403, "PATCH", "/v1/meetings/"+id, obj{"title": "x"})
	b.do(403, "DELETE", "/v1/meetings/"+id, nil)
	b.do(403, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "link"})
	if s, _ := get(inv["url"].(string), c.web); s != 403 {
		t.Error("invitation opened by somebody else", s)
	}
	if s, _ := get(inv["url"].(string), b.web); s != 200 {
		t.Error("invited person refused", s)
	}
	eventually(t, "indexing", func() bool { return len(a.list("/v1/search?q=parola7")) > 0 })
	for _, h := range b.list("/v1/search?q=parola7") {
		if h.(obj)["kind"] == "transcript" {
			t.Error("search shows a transcript that was not shared")
		}
	}
	a.do(422, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "domain", "target": "example.com"})
	a.do(201, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "domain", "target": "acme.it", "role": "editor", "include_transcript": true})
	c.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)
	c.do(200, "PATCH", "/v1/meetings/"+id, obj{"title": "Nuovo titolo"})
	c.do(403, "DELETE", "/v1/meetings/"+id, nil)
}

func TestTeam(t *testing.T) {
	e := setup(t)
	a, b, c := e.login("anna@acme.it"), e.login("bruno@acme.it"), e.login("carla@example.com")
	a.do(404, "GET", "/v1/workspace", nil)
	a.do(201, "POST", "/v1/workspace", obj{"name": "Acme"})
	b.do(404, "GET", "/v1/workspace/members", nil)
	a.do(204, "POST", "/v1/workspace/invitations", obj{"email": "bruno@acme.it"})
	b = e.login("bruno@acme.it")
	members := a.list("/v1/workspace/members")
	if len(members) != 2 {
		t.Fatal(members)
	}
	owner, member := members[0].(obj)["id"].(string), members[1].(obj)["id"].(string)
	b.do(403, "PATCH", "/v1/workspace", obj{"name": "x"})
	b.do(403, "PATCH", "/v1/workspace/members/"+member, obj{"role": "owner"})
	b.do(403, "GET", "/v1/workspace/audit", nil)
	if code(a.do(409, "DELETE", "/v1/workspace/members/"+owner, nil)) != "last_owner" {
		t.Error("last owner left")
	}
	a.do(204, "PATCH", "/v1/workspace/members/"+member, obj{"role": "admin"})
	b.do(403, "PATCH", "/v1/workspace/members/"+owner, obj{"role": "member"}) // an admin cannot demote an owner

	// Shared folders.
	id := a.record("c1", 7)
	b.do(404, "GET", "/v1/meetings/"+id, nil)
	folder := a.do(201, "POST", "/v1/folders", obj{"name": "Clienti", "shared": true})["id"].(string)
	b.do(404, "PATCH", "/v1/meetings/"+id, obj{"folder_id": folder})
	a.do(200, "PATCH", "/v1/meetings/"+id, obj{"folder_id": folder})
	b.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)
	b.do(403, "PATCH", "/v1/meetings/"+id, obj{"title": "x"})
	c.do(404, "GET", "/v1/meetings/"+id, nil)
	if n := len(b.list("/v1/meetings?folder_id=" + folder)); n != 1 {
		t.Error("folder list", n)
	}
	if n := len(b.list("/v1/meetings")); n != 0 {
		t.Error("own list shows others' meetings")
	}
	c.do(404, "PATCH", "/v1/meetings/"+c.record("c9", 9), obj{"folder_id": folder})

	// Policy.
	a.do(204, "PATCH", "/v1/workspace", obj{"policy": obj{"processing": "local", "public_links": false, "block_external": true}})
	if code(b.do(403, "POST", "/v1/meetings", newMeeting("p1"))) != "policy_violation" {
		t.Error("cloud allowed")
	}
	if code(a.do(403, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "link"})) != "policy_violation" {
		t.Error("public link allowed")
	}
	if code(a.do(403, "POST", "/v1/meetings/"+id+"/shares", obj{"kind": "invite", "target": "x@example.com"})) != "policy_violation" {
		t.Error("external share allowed")
	}
	a.do(204, "PATCH", "/v1/workspace", obj{"policy": obj{"block_external": true}})
	b.do(403, "POST", "/v1/meetings", newMeeting("p2", obj{"email": "x@example.com"}))
	b.do(201, "POST", "/v1/meetings", newMeeting("p3", obj{"email": "x@acme.it"}))
	e.s.DefaultLLM = &fakeLLM{}
	a.do(204, "PATCH", "/v1/workspace", obj{"policy": obj{"models": []string{"other"}}})
	a.do(501, "POST", "/v1/chats", obj{"text": "x"})
	a.do(422, "PUT", "/v1/workspace/llm", obj{"provider": "vertex", "project": "p"})
	a.do(422, "PUT", "/v1/workspace/llm", obj{"provider": "bedrock"})
	a.do(204, "PATCH", "/v1/workspace", obj{"policy": obj{}})

	// Leaving takes private things back.
	bf := b.do(201, "POST", "/v1/folders", obj{"name": "Di Bruno", "shared": true})["id"].(string)
	a.do(204, "DELETE", "/v1/workspace/members/"+member, nil)
	b.do(404, "GET", "/v1/meetings/"+id, nil)
	for _, f := range a.list("/v1/folders") {
		if f.(obj)["id"] == bf {
			t.Error("folder of who left is still shared")
		}
	}
	if s := fmt.Sprint(a.list("/v1/workspace/audit")); !strings.Contains(s, "workspace.policy") {
		t.Error(s)
	}

	// SCIM.
	e.s.txt = func(string) []string { return nil }
	d := a.do(200, "PUT", "/v1/workspace/domains/acme.it", nil)
	scim := &client{e: e, token: a.do(201, "POST", "/v1/workspace/scim_token", nil)["token"].(string)}
	scim.do(400, "POST", "/scim/v2/Users", obj{"userName": "dario@acme.it"})
	e.s.txt = func(string) []string { return []string{"altro", d["txt_record"].(string)} }
	if a.do(200, "PUT", "/v1/workspace/domains/acme.it", nil)["verified"] != true {
		t.Fatal("domain not verified")
	}
	c.do(201, "POST", "/v1/workspace", obj{"name": "Altri"})
	c.do(409, "PUT", "/v1/workspace/domains/acme.it", nil)
	u := scim.do(201, "POST", "/scim/v2/Users", obj{"userName": "dario@acme.it", "name": obj{"givenName": "Dario", "familyName": "Verdi"}, "externalId": "42"})
	scim.do(409, "POST", "/scim/v2/Users", obj{"userName": "dario@acme.it"})
	scim.do(400, "POST", "/scim/v2/Users", obj{"userName": "x@example.com"})
	if r := scim.do(200, "GET", "/scim/v2/Users?filter="+url.QueryEscape(`userName eq "Dario@acme.it"`), nil); r["totalResults"] != 1.0 {
		t.Error(r)
	}
	x := e.login("dario@acme.it")
	x.do(200, "GET", "/v1/workspace", nil)
	scim.do(200, "PATCH", "/scim/v2/Users/"+u["id"].(string), obj{"Operations": []obj{{"op": "Replace", "path": "active", "value": "False"}}})
	x.do(401, "GET", "/v1/me", nil)
	scim.do(409, "DELETE", "/scim/v2/Users/"+owner, nil)
	scim.token = "wrong"
	scim.do(401, "GET", "/scim/v2/Users", nil)
}

func TestCompanySignIn(t *testing.T) {
	e := setup(t)
	a := e.login("anna@acme.it")
	ws := a.do(201, "POST", "/v1/workspace", obj{"name": "Acme"})["id"].(string)
	d := a.do(200, "PUT", "/v1/workspace/domains/acme.it", nil)
	e.s.txt = func(string) []string { return []string{d["txt_record"].(string)} }
	a.do(200, "PUT", "/v1/workspace/domains/acme.it", nil)

	// OpenID Connect.
	email, nonce := "bruno@acme.it", ""
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(obj{"authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token"})
		case "/auth":
			nonce = r.FormValue("nonce")
			http.Redirect(w, r, r.FormValue("redirect_uri")+"?code=c&state="+url.QueryEscape(r.FormValue("state")), 302)
		case "/token":
			b, _ := json.Marshal(obj{"iss": idp.URL, "aud": "cid", "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce, "email": email, "name": "Bruno Neri"})
			_ = json.NewEncoder(w).Encode(obj{"id_token": "x." + base64.RawURLEncoding.EncodeToString(b) + ".x"})
		}
	}))
	defer idp.Close()
	a.do(204, "PUT", "/v1/workspace/sso", obj{"type": "oidc", "issuer": idp.URL, "client_id": "cid", "client_secret": "s"})
	enter := func(who string) *client {
		jar, _ := cookiejar.New(nil)
		c := &client{e: e, web: &http.Client{Jar: jar}}
		c.form("/login", url.Values{"email": {who}, "next": {"/healthz"}})
		return c
	}
	me := func(c *client) string {
		r, _ := c.web.Get(e.srv.URL + "/v1/me")
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return string(b)
	}
	if s := me(enter("bruno@acme.it")); !strings.Contains(s, "bruno@acme.it") || !strings.Contains(s, "Acme") {
		t.Fatal(s)
	}
	email = "vittima@example.com" // a company cannot vouch for other domains
	if s := me(enter("bruno@acme.it")); strings.Contains(s, "vittima") {
		t.Fatal(s)
	}

	// SAML.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "idp"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	cert, _ := x509.ParseCertificate(der)
	who := "carla@acme.it"
	var sp *httptest.Server
	p := &saml.IdentityProvider{Key: key, Certificate: cert}
	p.SessionProvider = sessions(func() *saml.Session {
		return &saml.Session{ID: "1", CreateTime: time.Now(), ExpireTime: time.Now().Add(time.Hour), Index: "1", NameID: who, UserEmail: who, UserCommonName: "Carla Blu"}
	})
	p.ServiceProviderProvider = lookup(func() *saml.EntityDescriptor {
		r, err := http.Get(e.srv.URL + "/login/saml/" + ws + "/metadata")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var d saml.EntityDescriptor
		if err := xml.NewDecoder(r.Body).Decode(&d); err != nil {
			t.Fatal(err)
		}
		return &d
	})
	sp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.ServeSSO(w, r) }))
	defer sp.Close()
	mu, _ := url.Parse(sp.URL + "/metadata")
	su, _ := url.Parse(sp.URL + "/sso")
	p.MetadataURL, p.SSOURL = *mu, *su
	meta, _ := xml.Marshal(p.Metadata())
	a.do(204, "PUT", "/v1/workspace/sso", obj{"type": "saml", "metadata": string(meta)})
	field := regexp.MustCompile(`name="(SAMLResponse|RelayState)" value="([^"]*)"`)
	start := func(tamper func(string) string) *client {
		jar, _ := cookiejar.New(nil)
		c := &client{e: e, web: &http.Client{Jar: jar}}
		form := url.Values{}
		for _, m := range field.FindAllStringSubmatch(c.form("/login", url.Values{"email": {"carla@acme.it"}, "next": {"/healthz"}}), -1) {
			form.Set(m[1], strings.ReplaceAll(m[2], "&#43;", "+"))
		}
		if form.Get("SAMLResponse") == "" {
			t.Fatal("the identity provider did not answer")
		}
		form.Set("SAMLResponse", tamper(form.Get("SAMLResponse")))
		c.form("/login/saml/"+ws+"/acs", form)
		return c
	}
	same := func(s string) string { return s }
	if s := me(start(same)); !strings.Contains(s, "carla@acme.it") || !strings.Contains(s, "Acme") {
		t.Fatal(s)
	}
	if s := me(start(func(s string) string {
		b, _ := base64.StdEncoding.DecodeString(s)
		return base64.StdEncoding.EncodeToString(bytes.ReplaceAll(b, []byte("carla@acme.it"), []byte("annax@acme.it")))
	})); strings.Contains(s, "@") {
		t.Fatal("forged assertion accepted", s)
	}
	who = "vittima@example.com"
	if s := me(start(same)); strings.Contains(s, "vittima") {
		t.Fatal(s)
	}
}

type sessions func() *saml.Session

func (f sessions) GetSession(http.ResponseWriter, *http.Request, *saml.IdpAuthnRequest) *saml.Session {
	return f()
}

type lookup func() *saml.EntityDescriptor

func (f lookup) GetServiceProvider(*http.Request, string) (*saml.EntityDescriptor, error) {
	return f(), nil
}

// fakeWeb answers for the third-party services.
type fakeWeb struct {
	mu     sync.Mutex
	seen   []string // "METHOD host/path body"
	status map[string]int
	answer map[string]string // by host/path
}

func (f *fakeWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := []byte{}
	if r.Body != nil {
		b, _ = io.ReadAll(r.Body)
	}
	k := r.URL.Host + r.URL.Path
	f.seen = append(f.seen, r.Method+" "+k+" "+r.Header.Get("Authorization")+" "+string(b))
	st := f.status[k]
	if st == 0 {
		st = 200
	}
	a, ok := f.answer[r.Method+" "+k]
	if !ok {
		if a, ok = f.answer[k]; !ok {
			return nil, errors.New("unexpected request to " + r.Method + " " + k)
		}
	}
	return &http.Response{StatusCode: st, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(a)), Request: r}, nil
}

func (f *fakeWeb) count(part string) (n int, last string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.seen {
		if strings.Contains(s, part) {
			n, last = n+1, s
		}
	}
	return
}

func TestIntegrations(t *testing.T) {
	e := setup(t)
	e.s.DefaultLLM = &fakeLLM{reply: `{"title":"Budget","overview":"Si è parlato di budget.","key_points":[],"decisions":[],"action_items":[{"text":"Mandare il contratto","owner":"","due_date":"2026-12-10","lines":[1]},{"text":"Chiamare Bruno","owner":"","due_date":"","lines":[1]}],"sections":[],"follow_up_email":{"subject":"Seguito","body":"Ciao"},"speakers":[],"language":"it"}`}
	f := &fakeWeb{status: map[string]int{}, answer: map[string]string{
		"api.linear.app/graphql":    `{"data":{"teams":{"nodes":[{"id":"T1","name":"Prodotto"}]},"issueCreate":{"issue":{"url":"https://linear.app/i/1"}}}}`,
		"api.github.com/user/repos": `[{"full_name":"a/b"}]`, "api.github.com/repos/a/b/issues": `{"html_url":"https://github.com/a/b/issues/1"}`,
		"acme.atlassian.net/rest/api/3/project/search": `{"values":[{"key":"PRJ","name":"Progetto"}]}`, "acme.atlassian.net/rest/api/3/issue/createmeta/PRJ/issuetypes": `{"issueTypes":[{"id":"9","name":"Epic"},{"id":"3","name":"Attività"},{"id":"5","name":"Sub","subtask":true}]}`,
		"acme.atlassian.net/rest/api/3/issue": `{"key":"PRJ-1"}`, "api.notion.com/v1/search": `{"results":[{"id":"P1","object":"page","properties":{"title":{"type":"title","title":[{"plain_text":"Riunioni"}]}}}]}`,
		"api.notion.com/v1/pages": `{"id":"N1","url":"https://notion.so/N1"}`, "slack.com/api/conversations.list": `{"ok":true,"channels":[{"id":"C1","name":"generale"}]}`, "slack.com/api/chat.postMessage": `{"ok":true}`,
		"api.hubapi.com/crm/v3/objects/contacts": `{}`, "api.hubapi.com/crm/v3/objects/contacts/search": `{"results":[{"id":"77"}]}`, "api.hubapi.com/crm/v3/objects/notes": `{"id":"1"}`, "api.hubapi.com/crm/v3/objects/tasks": `{"id":"2"}`,
		"app.asana.com/api/1.0/workspaces": `{"data":[{"gid":"W","name":"Acme"}]}`, "app.asana.com/api/1.0/projects": `{"data":[{"gid":"A1","name":"Lancio"}]}`, "app.asana.com/api/1.0/tasks": `{"data":{"permalink_url":"https://app.asana.com/0/1"}}`,
		"oauth2.googleapis.com/token": `{"access_token":"G1","refresh_token":"R1","expires_in":1}`, "gmail.googleapis.com/gmail/v1/users/me/drafts": `{"message":{"id":"D1"}}`,
		"GET www.googleapis.com/calendar/v3/calendars/primary/events":  `{"items":[{"id":"E1","summary":"Demo","start":{"dateTime":"2026-12-24T10:00:00+01:00"},"end":{"dateTime":"2026-12-24T11:00:00+01:00"},"hangoutLink":"https://meet.google.com/abc-defg-hij","attendees":[{"email":"bruno@example.com","displayName":"Bruno"},{"email":"sala@x","resource":true}]},{"id":"E2","summary":"Ferie","start":{"date":"2026-12-24"},"end":{"date":"2026-12-25"}}]}`,
		"POST www.googleapis.com/calendar/v3/calendars/primary/events": `{"htmlLink":"https://calendar/e"}`,
	}}
	e.s.HTTP = &http.Client{Transport: f}
	e.s.Apps = map[string]App{"google": {"gid", "gsecret"}}
	a := e.login("anna@example.com")
	id := a.record("c1", 7, obj{"name": "Bruno", "email": "bruno@example.com"})
	exp := func(want int, provider string) obj {
		return a.do(want, "POST", "/v1/meetings/"+id+"/exports", obj{"provider": provider})
	}
	exp(409, "linear")
	connect := func(p string, in obj, target string) {
		t.Helper()
		a.do(204, "PUT", "/v1/connections/"+p, in)
		if target == "" {
			return
		}
		if exp(409, p); len(a.list("/v1/connections/"+p+"/targets")) != 1 {
			t.Error("targets of " + p)
		}
		a.do(200, "PATCH", "/v1/connections/"+p, obj{"target": obj{"id": target, "name": "x"}, "tasks": true})
	}
	connect("linear", obj{"token": "L"}, "T1")
	connect("github", obj{"token": "G"}, "a/b")
	connect("asana", obj{"token": "A"}, "A1")
	connect("notion", obj{"token": "N"}, "page:P1")
	connect("slack", obj{"token": "S"}, "C1")
	a.do(422, "PUT", "/v1/connections/jira", obj{"token": "J", "site": "evil.com/x", "email": "a@b.it"})
	connect("jira", obj{"token": "J", "site": "https://acme.atlassian.net/", "email": "a@b.it"}, "PRJ")
	connect("hubspot", obj{"token": "H"}, "")
	a.do(200, "PATCH", "/v1/connections/hubspot", obj{"tasks": true})
	for _, p := range []string{"linear", "github", "asana", "jira", "notion", "slack", "hubspot"} {
		exp(200, p)
		exp(200, p) // again: nothing is duplicated
	}
	for part, want := range map[string]int{"issueCreate": 2, "POST api.github.com/repos/a/b/issues": 2, "asana.com/api/1.0/tasks": 2, "POST acme.atlassian.net/rest/api/3/issue ": 2, "notion.com/v1/pages": 1, "chat.postMessage": 1, "objects/notes": 1, "objects/tasks": 2} {
		if n, last := f.count(part); n != want {
			t.Errorf("%s: %d calls, want %d; %s", part, n, want, last)
		}
	}
	if _, s := f.count("acme.atlassian.net/rest/api/3/issue "); !strings.Contains(s, `"id":"3"`) || !strings.Contains(s, "Basic ") {
		t.Error(s)
	}
	if n, _ := f.count("Authorization: Bearer L"); n != 0 {
		t.Error("linear keys go without Bearer")
	}

	// OAuth, with a token that expires at once.
	oauth := func(p string) {
		t.Helper()
		noFollow := *a.web
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		r, _ := noFollow.Get(e.srv.URL + "/connect/" + p)
		r.Body.Close()
		to, _ := url.Parse(r.Header.Get("Location"))
		if to.Host != "accounts.google.com" {
			t.Fatal(to)
		}
		if r, _ := noFollow.Get(e.srv.URL + "/connect/callback?code=x&state=wrong"); r.StatusCode != 400 {
			t.Fatal("state not checked")
		}
		r, _ = noFollow.Get(e.srv.URL + "/connect/callback?code=x&state=" + url.QueryEscape(to.Query().Get("state")))
		if r.StatusCode != 200 {
			t.Fatal(r.Status)
		}
	}
	oauth("google")
	oauth("gmail")
	ev := a.list("/v1/calendar/events?from=2026-12-24&to=2026-12-24")
	if len(ev) != 1 || ev[0].(obj)["platform"] != "google_meet" || len(ev[0].(obj)["participants"].([]any)) != 1 {
		t.Error(ev)
	}
	if n, _ := f.count("grant_type=refresh_token"); n == 0 {
		t.Error("expired token not renewed")
	}
	exp(200, "gmail")
	if _, s := f.count("/drafts"); !strings.Contains(s, "raw") {
		t.Error(s)
	}
	f.mu.Lock()
	f.status["api.linear.app/graphql"] = 401
	f.mu.Unlock()
	if r := a.do(409, "GET", "/v1/connections/linear/targets", nil); code(r) != "not_connected" {
		t.Error(r)
	}
	for _, c := range a.list("/v1/connections") {
		if c := c.(obj); c["provider"] == "linear" && c["status"] != "expired" {
			t.Error(c)
		}
	}

	// Automatic export and webhooks after a meeting.
	got := make(chan *http.Request, 5)
	var body []byte
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		got <- r
	}))
	defer hook.Close()
	secret := a.do(201, "POST", "/v1/webhooks", obj{"url": hook.URL})["secret"].(string)
	a.do(200, "PATCH", "/v1/connections/slack", obj{"auto": true})
	a.record("c2", 8)
	select {
	case r := <-got:
		sig := r.Header.Get("X-Botless-Signature")
		ts, v, _ := strings.Cut(strings.TrimPrefix(sig, "t="), ",v1=")
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte(ts + "." + string(body)))
		if hex.EncodeToString(m.Sum(nil)) != v || !strings.Contains(string(body), `"meeting.ready"`) || !strings.Contains(string(body), "Si è parlato di budget") {
			t.Error(sig, string(body))
		}
	case <-time.After(15 * time.Second):
		t.Error("webhook not delivered")
	}
	eventually(t, "automatic export", func() bool { n, _ := f.count("chat.postMessage"); return n == 2 })
}

func TestLibrary(t *testing.T) {
	e := setup(t)
	a, b := e.login("anna@example.com"), e.login("bruno@example.com")
	tpl := a.do(201, "POST", "/v1/templates", obj{"name": "Kickoff", "instructions": "Breve", "sections": []obj{{"title": "Rischi", "prompt": "rischi"}}})["id"].(string)
	b.do(404, "PUT", "/v1/templates/"+tpl, obj{"name": "x"})
	a.do(422, "POST", "/v1/templates", obj{"name": ""})
	if n := len(a.list("/v1/templates")); n != 6 {
		t.Error("templates", n)
	}
	a.do(200, "PUT", "/v1/dictionary/Botless", obj{"replaces": []string{"parola7"}})
	id := a.record("c1", 7, obj{"name": "Bruno", "email": "bruno@example.com"})
	if s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)); !strings.Contains(s, "Botless") || strings.Contains(s, "parola7") {
		t.Error("dictionary not applied", s)
	}
	second := a.record("c2", 9, obj{"name": "Bruno", "email": "Bruno@example.com"})
	if r := a.do(200, "GET", "/v1/meetings/"+second+"/context", nil); len(r["meetings"].([]any)) != 1 {
		t.Error(r)
	}
	if p := a.list("/v1/people"); len(p) != 1 || p[0].(obj)["meetings"] != 2.0 {
		t.Error(p)
	}
	a.do(200, "GET", "/v1/people/bruno@example.com", nil)
	b.do(404, "GET", "/v1/people/bruno@example.com", nil)

	// A meeting processed on the device: only text.
	local := obj{"title": "Locale", "started_at": "2026-12-02T10:00:00Z", "ended_at": "2026-12-02T10:30:00Z", "duration_ms": 1800000, "platform": "zoom",
		"summary":    obj{"title": "Locale", "overview": "Tutto sul dispositivo", "action_items": []obj{{"text": "Rivedere", "refs": []obj{}}}},
		"transcript": obj{"language": "it", "segments": []obj{{"speaker": obj{"label": "me", "track": "mic"}, "start_ms": 0, "end_ms": 1000, "text": "segreto"}}}}
	l := a.do(200, "PUT", "/v1/local_meetings/dev-1", local)
	if l["source"] != "local" || a.do(200, "PUT", "/v1/local_meetings/dev-1", local)["id"] != l["id"] {
		t.Error(l)
	}
	a.do(409, "PUT", "/v1/local_meetings/c1", local)
	if n := len(a.list("/v1/tasks")); n != 1 {
		t.Error("tasks", n)
	}
	a.do(204, "PATCH", "/v1/meetings/"+l["id"].(string)+"/action_items/0", obj{"done": true})
	a.do(404, "PATCH", "/v1/meetings/"+l["id"].(string)+"/action_items/7", obj{"done": true})
	if n := len(a.list("/v1/tasks")); n != 0 {
		t.Error("done task still listed")
	}

	// Notes from Granola.
	csv := "\xef\xbb\xbfid,title,created_at,notes,summary\n1,Kickoff,2026-01-02,\"riga 1\nriga 2\",Bene\n2,Altro,,Testo,\n"
	for range 2 {
		if r := a.do(200, "POST", "/v1/imports/notes?source=granola", []byte(csv)); r["imported"] != 2.0 {
			t.Error(r)
		}
	}
	if n := a.list("/v1/notes"); len(n) != 2 || !strings.Contains(fmt.Sprint(n), "riga 1\nriga 2") {
		t.Error(n)
	}
	a.do(422, "POST", "/v1/imports/notes", []byte("a,b\n1,2\n"))
	r := a.do(200, "POST", "/v1/dictation", pcm(2, 5))
	if !strings.Contains(r["text"].(string), "parola5") {
		t.Error(r)
	}
}

func TestImportMedia(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg missing")
	}
	e := setup(t)
	a := e.login("anna@example.com")
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "out.m4a")
	p := make([]int16, 70*wav.Rate)
	for i := range p {
		p[i] = int16(4000 * (i / 20 % 2))
	}
	if err := os.WriteFile(in, wav.Encode(p), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("ffmpeg", "-v", "error", "-i", in, out).CombinedOutput(); err != nil {
		t.Fatal(string(b))
	}
	media, _ := os.ReadFile(out)
	id := a.do(202, "POST", "/v1/imports?title=Podcast", media, "Content-Type", "audio/mp4")["id"].(string)
	m := a.wait(id, "ready")
	if d := m["duration_ms"].(float64); d < 69000 || d > 71000 {
		t.Error(m)
	}
	if s := fmt.Sprint(a.do(200, "GET", "/v1/meetings/"+id+"/transcript", nil)); !strings.Contains(s, "speaker_1") || !strings.Contains(s, "speaker_2") || strings.Contains(s, "label:me") {
		t.Error(s[:200])
	}
	secret := filepath.Join(dir, "in.wav")
	for _, evil := range []string{"#EXTM3U\n#EXTINF:1,\nfile://" + secret + "\n", "ffconcat version 1.0\nfile '" + secret + "'\n", "testo"} {
		a.do(422, "POST", "/v1/imports", []byte(evil), "Content-Type", "application/octet-stream")
	}
	if n := len(a.list("/v1/meetings")); n != 1 {
		t.Error("failed imports leave meetings:", n)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.m4a" {
			_, _ = w.Write(media)
			return
		}
		w.WriteHeader(404)
	}))
	defer site.Close()
	id = a.do(202, "POST", "/v1/imports", obj{"url": site.URL + "/a.m4a"}, "Content-Type", "application/json")["id"].(string)
	a.wait(id, "ready")
	id = a.do(202, "POST", "/v1/imports", obj{"url": site.URL + "/b"}, "Content-Type", "application/json")["id"].(string)
	eventually(t, "failure", func() bool { return a.do(200, "GET", "/v1/meetings/"+id, nil)["status"] == "failed" })
}
