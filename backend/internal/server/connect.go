package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/store"
)

// App is what a provider gave to this installation of Botless.
type App struct{ ID, Secret string }

// service is a third-party product Botless can talk to.
type service struct {
	ID, Name    string
	auth, token string // OAuth endpoints
	scopes      string
	extra       url.Values
	pkce        bool
	basic       bool   // client credentials in the Authorization header
	app         string // which App; defaults to ID
	// manual lists the fields to connect without OAuth, with a token the user
	// creates in that product.
	manual []string
	Kind   string // calendar | document | tasks | crm | email
}

var services = []service{
	{ID: "google", Name: "Google Calendar", Kind: "calendar", auth: "https://accounts.google.com/o/oauth2/v2/auth", token: "https://oauth2.googleapis.com/token", pkce: true,
		scopes: "openid email https://www.googleapis.com/auth/calendar.events", extra: url.Values{"access_type": {"offline"}, "prompt": {"consent"}}},
	{ID: "microsoft", Name: "Outlook", Kind: "calendar", auth: "https://login.microsoftonline.com/common/oauth2/v2.0/authorize", token: "https://login.microsoftonline.com/common/oauth2/v2.0/token", pkce: true,
		scopes: "offline_access User.Read Calendars.ReadWrite"},
	{ID: "gmail", Name: "Gmail", Kind: "email", app: "google", auth: "https://accounts.google.com/o/oauth2/v2/auth", token: "https://oauth2.googleapis.com/token", pkce: true,
		scopes: "openid email https://www.googleapis.com/auth/gmail.compose", extra: url.Values{"access_type": {"offline"}, "prompt": {"consent"}}},
	{ID: "hubspot", Name: "HubSpot", Kind: "crm", auth: "https://app.hubspot.com/oauth/authorize", token: "https://api.hubapi.com/oauth/v1/token",
		scopes: "oauth crm.objects.contacts.read crm.objects.contacts.write", manual: []string{"token"}},
	{ID: "salesforce", Name: "Salesforce", Kind: "crm", auth: "https://login.salesforce.com/services/oauth2/authorize", token: "https://login.salesforce.com/services/oauth2/token", pkce: true, scopes: "api refresh_token"},
	{ID: "notion", Name: "Notion", Kind: "document", auth: "https://api.notion.com/v1/oauth/authorize", token: "https://api.notion.com/v1/oauth/token", basic: true, extra: url.Values{"owner": {"user"}}, manual: []string{"token"}},
	{ID: "slack", Name: "Slack", Kind: "document", auth: "https://slack.com/oauth/v2/authorize", token: "https://slack.com/api/oauth.v2.access", scopes: "chat:write,chat:write.public,channels:read,groups:read", manual: []string{"token"}},
	{ID: "jira", Name: "Jira", Kind: "tasks", auth: "https://auth.atlassian.com/authorize", token: "https://auth.atlassian.com/oauth/token",
		scopes: "read:jira-work write:jira-work offline_access", extra: url.Values{"audience": {"api.atlassian.com"}, "prompt": {"consent"}}, manual: []string{"site", "email", "token"}},
	{ID: "linear", Name: "Linear", Kind: "tasks", auth: "https://linear.app/oauth/authorize", token: "https://api.linear.app/oauth/token", scopes: "read,write", manual: []string{"token"}},
	{ID: "asana", Name: "Asana", Kind: "tasks", auth: "https://app.asana.com/-/oauth_authorize", token: "https://app.asana.com/-/oauth_token", manual: []string{"token"}},
	{ID: "github", Name: "GitHub", Kind: "tasks", auth: "https://github.com/login/oauth/authorize", token: "https://github.com/login/oauth/access_token", scopes: "repo", manual: []string{"token"}},
}

func findService(id string) *service {
	for i := range services {
		if services[i].ID == id {
			return &services[i]
		}
	}
	return nil
}

func providerName(id string) string {
	if p := findService(id); p != nil {
		return p.Name
	}
	return id
}

func (s *Server) app(p *service) App {
	if p.app != "" {
		return s.Apps[p.app]
	}
	return s.Apps[p.ID]
}

type creds struct {
	Access   string    `json:"access"`
	Refresh  string    `json:"refresh,omitempty"`
	Expiry   time.Time `json:"expiry,omitzero"`
	Manual   bool      `json:"manual,omitempty"`
	Site     string    `json:"site,omitempty"`  // Jira, by hand
	Email    string    `json:"email,omitempty"` // Jira, by hand
	Instance string    `json:"instance,omitempty"`
	Cloud    string    `json:"cloud,omitempty"` // Jira, OAuth
}

// Target is where exports go: a page, a channel, a project, a repository.
type Target struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type connSettings struct {
	Target *Target `json:"target,omitempty"`
	Auto   bool    `json:"auto"`  // export every meeting when ready
	Tasks  bool    `json:"tasks"` // CRM: also create the action items
}

type conn struct {
	s        *Server
	p        *service
	user     string
	c        creds
	settings connSettings
}

func sealLabel(user, provider string) string { return "connection:" + user + ":" + provider }

// open loads a connection, renewing its token when it is about to expire.
func (s *Server) open(ctx context.Context, user, provider string) (*conn, error) {
	p := findService(provider)
	if p == nil {
		return nil, errNotFound
	}
	k := &conn{s: s, p: p, user: user}
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		var sealed []byte
		var status string
		// The lock keeps two requests from using the same refresh token.
		err := tx.QueryRow(ctx, `SELECT secret, settings, status FROM connections WHERE user_id=$1 AND provider=$2 FOR UPDATE`, user, provider).Scan(&sealed, &k.settings, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{409, "not_connected", p.Name + " non è collegato: collegalo dalle impostazioni.", false, nil}
		}
		if err != nil {
			return err
		}
		b, err := s.DB.Unseal(sealed, sealLabel(user, provider))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &k.c); err != nil {
			return err
		}
		if k.c.Refresh == "" || k.c.Expiry.IsZero() || time.Until(k.c.Expiry) > time.Minute {
			return nil
		}
		next, err := s.tokenRequest(ctx, p, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {k.c.Refresh}})
		if err != nil {
			return err
		}
		if next.Refresh == "" {
			next.Refresh = k.c.Refresh
		}
		if next.Instance == "" {
			next.Instance = k.c.Instance
		}
		next.Cloud = k.c.Cloud
		k.c = *next
		_, err = tx.Exec(ctx, `UPDATE connections SET secret=$3 WHERE user_id=$1 AND provider=$2`, user, provider, s.DB.Seal(jsonOf(k.c), sealLabel(user, provider)))
		return err
	})
	if err != nil {
		var no *refused
		if errors.As(err, &no) {
			return nil, k.expired(ctx)
		}
		return nil, err
	}
	return k, nil
}

type refused struct{ msg string }

func (r *refused) Error() string { return "oauth: " + r.msg }

func (k *conn) expired(ctx context.Context) error {
	_, _ = k.s.DB.Exec(ctx, `UPDATE connections SET status='expired' WHERE user_id=$1 AND provider=$2`, k.user, k.p.ID)
	return &Error{409, "not_connected", "Il collegamento con " + k.p.Name + " è scaduto: ricollegalo dalle impostazioni.", false, nil}
}

func (s *Server) tokenRequest(ctx context.Context, p *service, form url.Values) (*creds, error) {
	app := s.app(p)
	if !p.basic {
		form.Set("client_id", app.ID)
		form.Set("client_secret", app.Secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.token, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.basic {
		req.SetBasicAuth(app.ID, app.Secret)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var t struct {
		Access   string `json:"access_token"`
		Refresh  string `json:"refresh_token"`
		Expires  int    `json:"expires_in"`
		Instance string `json:"instance_url"`
		Error    any    `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("oauth %s: %s", p.ID, resp.Status)
	}
	if t.Access == "" {
		return nil, &refused{fmt.Sprint(p.ID, ": ", t.Error)}
	}
	c := &creds{Access: t.Access, Refresh: t.Refresh, Instance: t.Instance}
	if t.Expires > 0 {
		c.Expiry = time.Now().Add(time.Duration(t.Expires) * time.Second)
	}
	return c, nil
}

// call makes a JSON request as the user. Retrying is left to the caller:
// most of these requests create something.
func (k *conn) call(ctx context.Context, method, address string, body, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(jsonOf(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, address, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Botless")
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	switch {
	case k.p.ID == "jira" && k.c.Manual:
		req.SetBasicAuth(k.c.Email, k.c.Access)
	case k.p.ID == "linear" && k.c.Manual:
		req.Header.Set("Authorization", k.c.Access)
	default:
		req.Header.Set("Authorization", "Bearer "+k.c.Access)
	}
	switch k.p.ID {
	case "notion":
		req.Header.Set("Notion-Version", "2022-06-28")
	case "microsoft":
		req.Header.Set("Prefer", `outlook.timezone="UTC"`)
	case "github":
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	resp, err := k.s.HTTP.Do(req)
	if err != nil {
		return &Error{503, "integration_error", k.p.Name + " non risponde.", true, nil}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	switch {
	case resp.StatusCode == 401:
		return k.expired(ctx)
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		return &Error{503, "integration_error", k.p.Name + " è temporaneamente non disponibile.", true, nil}
	case resp.StatusCode >= 300:
		slog.Warn("integration", "provider", k.p.ID, "status", resp.StatusCode, "path", req.URL.Path)
		msg := k.p.Name + " ha rifiutato la richiesta"
		if d := complaint(b); d != "" {
			msg += ": " + d
		}
		return &Error{422, "integration_error", msg + ".", false, nil}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// complaint finds the message inside an error of any of the services.
func complaint(b []byte) string {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		var l []map[string]any
		if json.Unmarshal(b, &l) != nil || len(l) == 0 {
			return ""
		}
		m = l[0]
	}
	for _, k := range []string{"message", "error_description", "errorMessages", "errors", "error"} {
		switch v := m[k].(type) {
		case string:
			return strings.TrimRight(v, ".")[:min(200, len(strings.TrimRight(v, ".")))]
		case []any:
			if len(v) > 0 {
				if e, ok := v[0].(map[string]any); ok {
					return fmt.Sprint(e["message"])
				}
				return fmt.Sprint(v[0])
			}
		case map[string]any:
			for f, x := range v {
				if f == "message" || k == "errors" {
					return fmt.Sprint(x)
				}
			}
		}
	}
	return ""
}

func (s *Server) connectRoutes() {
	s.api("GET /v1/connections", func(w http.ResponseWriter, r *http.Request, u *User) error {
		type row struct {
			Provider, Account, Status string
			Settings                  connSettings
		}
		rows, err := s.DB.Query(r.Context(), `SELECT provider, account, status, settings FROM connections WHERE user_id=$1`, u.ID)
		if err != nil {
			return err
		}
		have, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		out := []map[string]any{}
		for i := range services {
			p := &services[i]
			if !exportAllowed(u, p) {
				continue
			}
			v := map[string]any{"provider": p.ID, "name": p.Name, "kind": p.Kind, "status": "none", "oauth": s.app(p).ID != "", "manual_fields": p.manual, "connect_url": s.PublicURL + "/connect/" + p.ID}
			for _, h := range have {
				if h.Provider == p.ID {
					v["status"], v["account"], v["settings"] = h.Status, h.Account, h.Settings
				}
			}
			out = append(out, v)
		}
		reply(w, 200, map[string]any{"items": out})
		return nil
	})
	s.api("PUT /v1/connections/{provider}", s.connectManual)
	s.api("PATCH /v1/connections/{provider}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		k, err := s.open(r.Context(), u.ID, r.PathValue("provider"))
		if err != nil {
			return err
		}
		if err := decode(r, &k.settings); err != nil {
			return err
		}
		if _, err := s.DB.Exec(r.Context(), `UPDATE connections SET settings=$3 WHERE user_id=$1 AND provider=$2`, u.ID, k.p.ID, k.settings); err != nil {
			return err
		}
		reply(w, 200, k.settings)
		return nil
	})
	s.api("DELETE /v1/connections/{provider}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM connections WHERE provider=$1 AND user_id=$2`, r.PathValue("provider"), u.ID)
	})
	s.api("GET /v1/connections/{provider}/targets", func(w http.ResponseWriter, r *http.Request, u *User) error {
		k, err := s.open(r.Context(), u.ID, r.PathValue("provider"))
		if err != nil {
			return err
		}
		l, err := k.targets(r.Context())
		if err != nil {
			return err
		}
		if l == nil {
			l = []Target{}
		}
		reply(w, 200, map[string]any{"items": l})
		return nil
	})
	s.mux.HandleFunc("GET /connect/{provider}", s.connectStart)
	s.mux.HandleFunc("GET /connect/callback", s.connectCallback)
}

func exportAllowed(u *User, p *service) bool {
	return u.Policy.AllowedExports == nil || slices.Contains(u.Policy.AllowedExports, p.ID)
}

func (s *Server) saveConnection(ctx context.Context, u *User, p *service, c creds, account string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO connections (user_id, provider, secret, account) VALUES ($1,$2,$3,$4)
		ON CONFLICT (user_id, provider) DO UPDATE SET secret=$3, account=$4, status='ok'`, u.ID, p.ID, s.DB.Seal(jsonOf(c), sealLabel(u.ID, p.ID)), account)
	return err
}

var jiraSite = regexp.MustCompile(`^[a-z0-9-]+\.atlassian\.net$`)

func (s *Server) connectManual(w http.ResponseWriter, r *http.Request, u *User) error {
	p := findService(r.PathValue("provider"))
	if p == nil || len(p.manual) == 0 || !exportAllowed(u, p) {
		return errNotFound
	}
	var in struct{ Token, Site, Email string }
	if err := decode(r, &in); err != nil {
		return err
	}
	c := creds{Access: strings.TrimSpace(in.Token), Manual: true}
	if c.Access == "" || strings.ContainsAny(c.Access, "\r\n") {
		return invalid("Inserisci il token.")
	}
	if p.ID == "jira" {
		c.Site, c.Email = strings.ToLower(strings.TrimPrefix(strings.TrimRight(strings.TrimSpace(in.Site), "/"), "https://")), strings.TrimSpace(in.Email)
		if !jiraSite.MatchString(c.Site) || c.Email == "" {
			return invalid("Servono l'indirizzo del sito (azienda.atlassian.net) e l'email dell'account.")
		}
	}
	// Reading the targets proves that the token works before storing it.
	k := &conn{s: s, p: p, user: u.ID, c: c}
	if _, err := k.targets(r.Context()); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == "not_connected" {
			return invalid(p.Name + " non accetta questo token.")
		}
		return err
	}
	if err := s.saveConnection(r.Context(), u, p, c, in.Email); err != nil {
		return err
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "connection.create", p.ID, clientIP(r))
	w.WriteHeader(204)
	return nil
}

type connectState struct{ User, Provider, State, Verifier string }

func (s *Server) connectStart(w http.ResponseWriter, r *http.Request) {
	p := findService(r.PathValue("provider"))
	if p == nil || s.app(p).ID == "" {
		page(w, 404, "Collegamento non disponibile", messageTmpl, "Questo servizio non è configurato sul server.")
		return
	}
	u := s.webUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.Path), http.StatusSeeOther)
		return
	}
	if !exportAllowed(u, p) {
		page(w, 403, "Collegamento non permesso", messageTmpl, "La tua azienda non permette questo collegamento.")
		return
	}
	st := connectState{u.ID, p.ID, store.NewSecret("s"), store.NewSecret("v")}
	http.SetCookie(w, &http.Cookie{Name: "botless_connect", Value: base64.RawURLEncoding.EncodeToString(s.DB.Seal(jsonOf(st), "connect")), Path: "/connect", MaxAge: 600, HttpOnly: true, Secure: !s.Dev, SameSite: http.SameSiteLaxMode})
	q := url.Values{"response_type": {"code"}, "client_id": {s.app(p).ID}, "redirect_uri": {s.PublicURL + "/connect/callback"}, "state": {st.State}}
	if p.scopes != "" {
		q.Set("scope", p.scopes)
	}
	for k, v := range p.extra {
		q[k] = v
	}
	if p.pkce {
		sum := sha256.Sum256([]byte(st.Verifier))
		q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
		q.Set("code_challenge_method", "S256")
	}
	http.Redirect(w, r, p.auth+"?"+q.Encode(), http.StatusSeeOther)
}

func (s *Server) connectCallback(w http.ResponseWriter, r *http.Request) {
	no := func(msg string) { page(w, 400, "Collegamento non riuscito", messageTmpl, msg) }
	var st connectState
	c, err := r.Cookie("botless_connect")
	if err == nil {
		var b []byte
		if b, err = base64.RawURLEncoding.DecodeString(c.Value); err == nil {
			if b, err = s.DB.Unseal(b, "connect"); err == nil {
				err = json.Unmarshal(b, &st)
			}
		}
	}
	u := s.webUser(r)
	if err != nil || r.FormValue("state") != st.State || u == nil || u.ID != st.User {
		no("La richiesta è scaduta. Riprova dalle impostazioni.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "botless_connect", Path: "/connect", MaxAge: -1})
	p := findService(st.Provider)
	if r.FormValue("code") == "" {
		no("Collegamento annullato.")
		return
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {r.FormValue("code")}, "redirect_uri": {s.PublicURL + "/connect/callback"}}
	if p.pkce {
		form.Set("code_verifier", st.Verifier)
	}
	got, err := s.tokenRequest(r.Context(), p, form)
	if err != nil {
		slog.Warn("connect", "err", err)
		no(p.Name + " non ha completato il collegamento. Riprova.")
		return
	}
	account := ""
	if p.ID == "jira" {
		k := &conn{s: s, p: p, user: u.ID, c: *got}
		var sites []struct{ ID, Name string }
		if err := k.call(r.Context(), "GET", "https://api.atlassian.com/oauth/token/accessible-resources", nil, &sites); err != nil || len(sites) == 0 {
			no("Nessun sito Jira accessibile con questo account.")
			return
		}
		got.Cloud, account = sites[0].ID, sites[0].Name
	}
	if err := s.saveConnection(r.Context(), u, p, *got, account); err != nil {
		no("Servizio temporaneamente non disponibile.")
		return
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "connection.create", p.ID, clientIP(r))
	page(w, 200, p.Name+" collegato", connectedTmpl, "Fatto: puoi chiudere questa pagina e tornare a Botless.")
}
