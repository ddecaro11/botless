package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/store"
)

const (
	accessTTL  = time.Hour
	refreshTTL = 90 * 24 * time.Hour
	webTTL     = 30 * 24 * time.Hour
	cookieName = "botless_session"
)

func (s *Server) authRoutes() {
	s.mux.HandleFunc("GET /oauth/authorize", s.authorize)
	s.mux.HandleFunc("POST /oauth/authorize", s.approve)
	s.mux.HandleFunc("POST /oauth/token", s.token)
	s.mux.HandleFunc("POST /oauth/revoke", s.revoke)
	s.mux.HandleFunc("POST /oauth/register", s.registerClient)
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	s.mux.HandleFunc("GET /login", s.loginPage)
	s.mux.HandleFunc("POST /login", s.loginStart)
	s.mux.HandleFunc("POST /login/code", s.loginCode)
	s.mux.HandleFunc("GET /login/oidc/{provider}", s.oidcStart)
	s.mux.HandleFunc("GET /login/oidc/callback", s.oidcCallback)
	s.mux.HandleFunc("POST /logout", s.logout)
}

// loadUser reads a user with the company's policy.
func (s *Server) loadUser(ctx context.Context, id string) (*User, error) {
	u := &User{Scope: "write"}
	var active bool
	err := s.DB.QueryRow(ctx, `SELECT u.id, u.email, u.name, coalesce(w.plan, u.plan), u.role, u.workspace_id, u.settings, coalesce(w.policy, '{}'), u.active
		FROM users u LEFT JOIN workspaces w ON w.id = u.workspace_id WHERE u.id=$1`, id).
		Scan(&u.ID, &u.Email, &u.Name, &u.Plan, &u.Role, &u.Workspace, &u.Settings, &u.Policy, &active)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, errUnauthorized
	}
	if u.Settings.Language == "" {
		u.Settings.Language = "auto"
	}
	if u.Settings.Template == "" {
		u.Settings.Template = "general"
	}
	return u, nil
}

// authenticate accepts a bearer token (app, API key) or the web cookie. The
// cookie needs a header that other sites cannot send.
func (s *Server) authenticate(r *http.Request) (*User, error) {
	tok, kinds := "", []string{"access", "api"}
	if h := r.Header.Get("Authorization"); h != "" {
		t, ok := strings.CutPrefix(h, "Bearer ")
		if !ok {
			return nil, errUnauthorized
		}
		tok = t
	} else if c, err := r.Cookie(cookieName); err == nil {
		if r.Method != http.MethodGet && r.Header.Get("X-Botless") == "" {
			return nil, errUnauthorized
		}
		tok, kinds = c.Value, []string{"web"}
	}
	if tok == "" {
		return nil, errUnauthorized
	}
	var user, scope, kind string
	err := s.DB.QueryRow(r.Context(), `UPDATE tokens SET last_used_at = now() WHERE hash=$1 AND kind = ANY($2) AND (expires_at IS NULL OR expires_at > now())
		RETURNING user_id, scope, kind`, store.Hash(tok), kinds).Scan(&user, &scope, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnauthorized
	}
	if err != nil {
		return nil, err
	}
	u, err := s.loadUser(r.Context(), user)
	if err != nil {
		return nil, err
	}
	if kind == "api" && u.Policy.DisableAPIKeys {
		return nil, errUnauthorized
	}
	u.Scope = scope
	return u, nil
}

func (s *Server) webUser(r *http.Request) *User {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil
	}
	var id string
	if s.DB.QueryRow(r.Context(), `SELECT user_id FROM tokens WHERE hash=$1 AND kind='web' AND expires_at > now()`, store.Hash(c.Value)).Scan(&id) != nil {
		return nil
	}
	u, err := s.loadUser(r.Context(), id)
	if err != nil {
		return nil
	}
	return u
}

// --- OAuth ---

type authRequest struct {
	client, name, redirect, state, challenge, scope string
}

func loopback(redirect string) bool {
	u, err := url.Parse(redirect)
	return err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1") && u.Path == "/callback" && u.User == nil && u.Fragment == ""
}

func (s *Server) parseAuth(r *http.Request) (*authRequest, error) {
	q := r.FormValue
	a := &authRequest{client: q("client_id"), redirect: q("redirect_uri"), state: q("state"), challenge: q("code_challenge"), scope: "write"}
	switch a.client {
	case "botless-desktop":
		a.name = "Botless per computer"
		if !loopback(a.redirect) {
			return nil, errors.New("redirect_uri non valido")
		}
	default:
		var uris []string
		if err := s.DB.QueryRow(r.Context(), `SELECT name, redirect_uris FROM oauth_clients WHERE id=$1`, a.client).Scan(&a.name, &uris); err != nil {
			return nil, errors.New("applicazione sconosciuta")
		}
		if !slices.Contains(uris, a.redirect) {
			return nil, errors.New("redirect_uri non valido")
		}
		if strings.Contains(" "+q("scope")+" ", " read ") {
			a.scope = "read"
		}
	}
	if q("response_type") != "code" || q("code_challenge_method") != "S256" || len(a.challenge) != 43 {
		return nil, errors.New("serve response_type=code con PKCE S256")
	}
	return a, nil
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	a, err := s.parseAuth(r)
	if err != nil {
		page(w, 400, "Accesso non riuscito", messageTmpl, err.Error())
		return
	}
	u := s.webUser(r)
	if u == nil && s.Dev && s.DevLogin != "" {
		if u, err = s.signIn(r, s.DevLogin, "", ""); err == nil {
			s.finishAuth(w, r, a, u)
			return
		}
	}
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	page(w, 200, "Collega "+a.name, consentTmpl, map[string]any{"App": a.name, "Email": u.Email, "Action": template.URL("/oauth/authorize?" + r.URL.RawQuery), "Host": hostOf(a.redirect), "Read": a.scope == "read",
		"Token": s.csrf(r)})
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// csrf ties a form to the browser session.
func (s *Server) csrf(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	h := sha256.Sum256([]byte("csrf:" + c.Value))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	a, err := s.parseAuth(r)
	if err != nil {
		page(w, 400, "Accesso non riuscito", messageTmpl, err.Error())
		return
	}
	u := s.webUser(r)
	if u == nil || subtle.ConstantTimeCompare([]byte(r.PostFormValue("token")), []byte(s.csrf(r))) != 1 {
		page(w, 403, "Accesso non riuscito", messageTmpl, "Sessione scaduta: torna all'applicazione e riprova.")
		return
	}
	if r.PostFormValue("deny") != "" {
		s.back(w, r, a, url.Values{"error": {"access_denied"}, "error_description": {"Accesso rifiutato"}})
		return
	}
	s.finishAuth(w, r, a, u)
}

func (s *Server) back(w http.ResponseWriter, r *http.Request, a *authRequest, v url.Values) {
	v.Set("state", a.state)
	u, _ := url.Parse(a.redirect)
	q := u.Query()
	for k := range v {
		q.Set(k, v.Get(k))
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (s *Server) finishAuth(w http.ResponseWriter, r *http.Request, a *authRequest, u *User) {
	code := store.NewSecret("ac")
	if _, err := s.DB.Exec(r.Context(), `INSERT INTO oauth_codes (hash, user_id, client_id, redirect_uri, challenge, scope, expires_at) VALUES ($1,$2,$3,$4,$5,$6, now() + interval '5 minutes')`,
		store.Hash(code), u.ID, a.client, a.redirect, a.challenge, a.scope); err != nil {
		s.back(w, r, a, url.Values{"error": {"server_error"}})
		return
	}
	s.back(w, r, a, url.Values{"code": {code}})
}

func oauthError(w http.ResponseWriter, code, desc string) {
	reply(w, 400, map[string]string{"error": code, "error_description": desc})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	ctx := r.Context()
	client := r.PostFormValue("client_id")
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		var user, cid, redirect, challenge, scope string
		// Deleting first makes the code single use even with parallel requests.
		err := s.DB.QueryRow(ctx, `DELETE FROM oauth_codes WHERE hash=$1 RETURNING user_id, client_id, redirect_uri, challenge, CASE WHEN expires_at > now() THEN scope ELSE '' END`,
			store.Hash(r.PostFormValue("code"))).Scan(&user, &cid, &redirect, &challenge, &scope)
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if err != nil || scope == "" || cid != client || redirect != r.PostFormValue("redirect_uri") ||
			subtle.ConstantTimeCompare([]byte(challenge), []byte(base64.RawURLEncoding.EncodeToString(sum[:]))) != 1 {
			oauthError(w, "invalid_grant", "Codice non valido o scaduto.")
			return
		}
		s.issue(w, r, user, client, store.NewID("fam"), scope)
	case "refresh_token":
		var user, family, name, scope string
		var used bool
		h := store.Hash(r.PostFormValue("refresh_token"))
		err := s.DB.QueryRow(ctx, `WITH old AS (SELECT hash, used FROM tokens WHERE hash=$1 AND kind='refresh' AND expires_at > now() FOR UPDATE)
			UPDATE tokens t SET used = true, last_used_at = CASE WHEN old.used THEN t.last_used_at ELSE now() END FROM old WHERE t.hash = old.hash
			RETURNING t.user_id, t.family, t.name, t.scope, old.used AND t.last_used_at < now() - interval '1 minute'`, h).Scan(&user, &family, &name, &scope, &used)
		if err != nil || name != client {
			oauthError(w, "invalid_grant", "Sessione scaduta: accedi di nuovo.")
			return
		}
		if used {
			// A rotated token came back long after its use: somebody copied it.
			// Within a minute it is just a client repeating a lost answer.
			_, _ = s.DB.Exec(ctx, `DELETE FROM tokens WHERE family=$1`, family)
			oauthError(w, "invalid_grant", "Sessione chiusa per sicurezza: accedi di nuovo.")
			return
		}
		if _, err := s.loadUser(ctx, user); err != nil {
			oauthError(w, "invalid_grant", "Utente disattivato.")
			return
		}
		s.issue(w, r, user, client, family, scope)
	default:
		oauthError(w, "unsupported_grant_type", "Tipo di richiesta non supportato.")
	}
}

func (s *Server) issue(w http.ResponseWriter, r *http.Request, user, client, family, scope string) {
	at, err := s.newToken(r.Context(), "at", "access", user, family, client, scope, accessTTL)
	if err == nil {
		var rt string
		if rt, err = s.newToken(r.Context(), "rt", "refresh", user, family, client, scope, refreshTTL); err == nil {
			reply(w, 200, map[string]any{"access_token": at, "refresh_token": rt, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds())})
			return
		}
	}
	reply(w, 503, map[string]string{"error": "temporarily_unavailable"})
}

func (s *Server) newToken(ctx context.Context, prefix, kind, user, family, name, scope string, ttl time.Duration) (string, error) {
	t := store.NewSecret(prefix)
	var exp *time.Time
	if ttl > 0 {
		e := time.Now().Add(ttl)
		exp = &e
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO tokens (hash, id, kind, user_id, family, name, scope, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		store.Hash(t), store.NewID("tok"), kind, user, family, name, scope, exp)
	return t, err
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_, err := s.DB.Exec(r.Context(), `DELETE FROM tokens WHERE family <> '' AND family = (SELECT family FROM tokens WHERE hash=$1)`, store.Hash(r.PostFormValue("token")))
	if err != nil {
		w.WriteHeader(503)
	}
}

func (s *Server) metadata(w http.ResponseWriter, _ *http.Request) {
	reply(w, 200, map[string]any{
		"issuer": s.PublicURL, "authorization_endpoint": s.PublicURL + "/oauth/authorize", "token_endpoint": s.PublicURL + "/oauth/token",
		"revocation_endpoint": s.PublicURL + "/oauth/revoke", "registration_endpoint": s.PublicURL + "/oauth/register",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}, "scopes_supported": []string{"read", "write"},
	})
}

// registerClient lets MCP clients introduce themselves (RFC 7591). It grants
// nothing: the user still approves on the consent page.
func (s *Server) registerClient(w http.ResponseWriter, r *http.Request) {
	if s.limit.takeAt("reg:"+clientIP(r), 0.05, 10) > 0 {
		fail(w, &Error{429, "rate_limited", "Troppe richieste.", true, nil})
		return
	}
	var in struct {
		Name string   `json:"client_name"`
		URIs []string `json:"redirect_uris"`
	}
	if err := decode(r, &in); err != nil || len(in.URIs) == 0 || len(in.URIs) > 10 {
		oauthError(w, "invalid_client_metadata", "redirect_uris mancante.")
		return
	}
	for _, raw := range in.URIs {
		u, err := url.Parse(raw)
		local := err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
		if err != nil || u.Fragment != "" || !(u.Scheme == "https" && u.Host != "" || local) {
			oauthError(w, "invalid_redirect_uri", "Sono ammessi solo indirizzi https o locali.")
			return
		}
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" || len(in.Name) > 80 {
		in.Name = "Applicazione esterna"
	}
	id := store.NewID("client")
	if _, err := s.DB.Exec(r.Context(), `INSERT INTO oauth_clients (id, name, redirect_uris) VALUES ($1,$2,$3)`, id, in.Name, in.URIs); err != nil {
		fail(w, err)
		return
	}
	reply(w, 201, map[string]any{"client_id": id, "client_name": in.Name, "redirect_uris": in.URIs, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}})
}

// --- sign-in on the web ---

// next accepts only paths of this site.
func next(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || u.IsAbs() || u.Host != "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return "/"
	}
	return raw
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	page(w, 200, "Accedi", loginTmpl, map[string]any{"Next": next(r.FormValue("next")), "Providers": s.Providers})
}

func domainOf(email string) string {
	return strings.ToLower(email[strings.LastIndexByte(email, '@')+1:])
}

func (s *Server) loginStart(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	n := next(r.PostFormValue("next"))
	a, err := mail.ParseAddress(strings.TrimSpace(r.PostFormValue("email")))
	if err != nil || len(a.Address) > 200 {
		page(w, 400, "Accedi", loginTmpl, map[string]any{"Next": n, "Providers": s.Providers, "Error": "Indirizzo email non valido."})
		return
	}
	email := strings.ToLower(a.Address)
	if to := s.companyLogin(r.Context(), domainOf(email), n); to != "" {
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}
	if s.limit.takeAt("login:"+clientIP(r), 0.1, 20) > 0 || s.limit.takeAt("login:"+email, 0.02, 5) > 0 {
		page(w, 429, "Accedi", loginTmpl, map[string]any{"Next": n, "Providers": s.Providers, "Error": "Troppi tentativi. Riprova tra qualche minuto."})
		return
	}
	d, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic(err)
	}
	code := fmt.Sprintf("%06d", d)
	if _, err := s.DB.Exec(r.Context(), `INSERT INTO login_codes (email, hash, expires_at) VALUES ($1,$2, now() + interval '10 minutes')
		ON CONFLICT (email) DO UPDATE SET hash=excluded.hash, attempts=0, expires_at=excluded.expires_at`, email, store.Hash(email+code)); err != nil {
		page(w, 503, "Accedi", messageTmpl, "Servizio temporaneamente non disponibile.")
		return
	}
	if err := s.Mail.Send(email, "Il tuo codice Botless: "+code, "Il codice per accedere a Botless è "+code+".\n\nVale 10 minuti. Se non hai chiesto tu di accedere, ignora questo messaggio."); err != nil {
		page(w, 503, "Accedi", messageTmpl, "Non è stato possibile inviare l'email. Riprova.")
		return
	}
	page(w, 200, "Inserisci il codice", codeTmpl, map[string]any{"Next": n, "Email": email})
}

func (s *Server) loginCode(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	n, email := next(r.PostFormValue("next")), strings.ToLower(r.PostFormValue("email"))
	code := strings.ReplaceAll(strings.TrimSpace(r.PostFormValue("code")), " ", "")
	var hash []byte
	var attempts int
	err := s.DB.QueryRow(r.Context(), `UPDATE login_codes SET attempts = attempts + 1 WHERE email=$1 AND expires_at > now() RETURNING hash, attempts`, email).Scan(&hash, &attempts)
	if err != nil || attempts > 5 || subtle.ConstantTimeCompare(hash, store.Hash(email+code)) != 1 {
		page(w, 400, "Inserisci il codice", codeTmpl, map[string]any{"Next": n, "Email": email, "Error": "Codice errato o scaduto."})
		return
	}
	_, _ = s.DB.Exec(r.Context(), `DELETE FROM login_codes WHERE email=$1`, email)
	s.enter(w, r, email, "", "", n)
}

// enter opens the web session.
func (s *Server) enter(w http.ResponseWriter, r *http.Request, email, name, workspace, n string) {
	u, err := s.signIn(r, email, name, workspace)
	if err != nil {
		msg := "Servizio temporaneamente non disponibile."
		var e *Error
		if errors.As(err, &e) {
			msg = e.Message
		}
		page(w, 403, "Accesso non riuscito", messageTmpl, msg)
		return
	}
	t, err := s.newToken(r.Context(), "ws", "web", u.ID, store.NewID("fam"), "web", "write", webTTL)
	if err != nil {
		page(w, 503, "Accesso non riuscito", messageTmpl, "Servizio temporaneamente non disponibile.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: t, Path: "/", MaxAge: int(webTTL.Seconds()), HttpOnly: true, Secure: !s.Dev, SameSite: http.SameSiteLaxMode})
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "login", "", clientIP(r))
	http.Redirect(w, r, n, http.StatusSeeOther)
}

// signIn finds or creates the user of a verified address. workspace is set
// when a company's identity provider vouched for them.
func (s *Server) signIn(r *http.Request, email, name, workspace string) (*User, error) {
	ctx := r.Context()
	email = strings.ToLower(email)
	var id string
	err := s.DB.QueryRow(ctx, `INSERT INTO users (id, email, name) VALUES ($1,$2,$3)
		ON CONFLICT ((lower(email))) DO UPDATE SET name = CASE WHEN users.name = '' THEN excluded.name ELSE users.name END RETURNING id`,
		store.NewID("user"), email, name).Scan(&id)
	if err != nil {
		return nil, err
	}
	// A pending invitation puts the person in the team; so does the company's
	// own sign-in.
	if _, err := s.DB.Exec(ctx, `WITH i AS (DELETE FROM invitations WHERE email=$1 RETURNING workspace_id, role)
		UPDATE users SET workspace_id=i.workspace_id, role=i.role FROM i WHERE users.id=$2 AND users.workspace_id IS NULL`, email, id); err != nil {
		return nil, err
	}
	if workspace != "" {
		if _, err := s.DB.Exec(ctx, `UPDATE users SET workspace_id=$1, role='member' WHERE id=$2 AND workspace_id IS NULL`, workspace, id); err != nil {
			return nil, err
		}
	}
	u, err := s.loadUser(ctx, id)
	if err == errUnauthorized {
		return nil, &Error{403, "forbidden", "Questo utente è stato disattivato dall'amministratore.", false, nil}
	}
	if err == nil && u.Policy.RequireSSO && workspace == "" && u.Role != "owner" {
		return nil, &Error{403, "forbidden", "La tua azienda richiede l'accesso con il suo sistema (SSO).", false, nil}
	}
	return u, err
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil && r.Header.Get("X-Botless") != "" {
		_, _ = s.DB.Exec(r.Context(), `DELETE FROM tokens WHERE hash=$1`, store.Hash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: !s.Dev})
	w.WriteHeader(204)
}
