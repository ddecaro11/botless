package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ddecaro11/botless/backend/internal/safehttp"
	"github.com/ddecaro11/botless/backend/internal/store"
)

// OIDC is an identity provider: Google and Microsoft for everybody, or the
// one of a company.
type OIDC struct {
	ID, Name             string
	Issuer               string
	ClientID, Secret     string
	workspace            string
	restrict             bool // believe only addresses of the company's domains
	authorization, token string
}

// Google sign-in.
func Google(id, secret string) OIDC {
	return OIDC{ID: "google", Name: "Google", Issuer: "https://accounts.google.com", ClientID: id, Secret: secret}
}

// Microsoft sign-in, for work and personal accounts.
func Microsoft(id, secret string) OIDC {
	return OIDC{ID: "microsoft", Name: "Microsoft", Issuer: "https://login.microsoftonline.com/common/v2.0", ClientID: id, Secret: secret}
}

type discovery struct {
	mu sync.Mutex
	m  map[string][2]string
}

func (d *discovery) fill(ctx context.Context, p *OIDC) error {
	d.mu.Lock()
	e, ok := d.m[p.Issuer]
	d.mu.Unlock()
	if !ok {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.Issuer, "/")+"/.well-known/openid-configuration", nil)
		if err != nil {
			return err
		}
		resp, err := safehttp.Client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var doc struct {
			Auth  string `json:"authorization_endpoint"`
			Token string `json:"token_endpoint"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
			return err
		}
		if doc.Auth == "" || doc.Token == "" {
			return errors.New("oidc: incomplete discovery document")
		}
		e = [2]string{doc.Auth, doc.Token}
		d.mu.Lock()
		if d.m == nil {
			d.m = map[string][2]string{}
		}
		d.m[p.Issuer] = e
		d.mu.Unlock()
	}
	p.authorization, p.token = e[0], e[1]
	return nil
}

// sso is the sign-in configuration of a company.
type sso struct {
	Type     string `json:"type"` // oidc | saml
	Issuer   string `json:"issuer,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	Secret   []byte `json:"secret,omitempty"` // encrypted
	Metadata string `json:"metadata,omitempty"`
}

// companyLogin returns where people of a domain must sign in, or "".
func (s *Server) companyLogin(ctx context.Context, domain, n string) string {
	var id string
	var c sso
	if s.DB.QueryRow(ctx, `SELECT w.id, w.sso FROM workspace_domains d JOIN workspaces w ON w.id=d.workspace_id WHERE d.domain=$1 AND d.verified_at IS NOT NULL`, domain).Scan(&id, &c) != nil {
		return ""
	}
	switch c.Type {
	case "oidc":
		return "/login/oidc/" + id + "?next=" + url.QueryEscape(n)
	case "saml":
		return "/login/saml/" + id + "?next=" + url.QueryEscape(n)
	}
	return ""
}

func (s *Server) provider(ctx context.Context, id string) (OIDC, error) {
	for _, p := range s.Providers {
		if p.ID == id {
			return p, s.oidc.fill(ctx, &p)
		}
	}
	var c sso
	if err := s.DB.QueryRow(ctx, `SELECT sso FROM workspaces WHERE id=$1`, id).Scan(&c); err != nil {
		return OIDC{}, err
	}
	if c.Type != "oidc" {
		return OIDC{}, errNotFound
	}
	secret, err := s.DB.Unseal(c.Secret, "sso:"+id)
	if err != nil {
		return OIDC{}, err
	}
	p := OIDC{ID: id, Name: "SSO", Issuer: c.Issuer, ClientID: c.ClientID, Secret: string(secret), workspace: id, restrict: true}
	return p, s.oidc.fill(ctx, &p)
}

type oidcState struct{ Provider, State, Nonce, Verifier, Next string }

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	p, err := s.provider(r.Context(), r.PathValue("provider"))
	if err != nil {
		page(w, 502, "Accesso non riuscito", messageTmpl, "Il sistema di accesso scelto non risponde.")
		return
	}
	st := oidcState{p.ID, store.NewSecret("s"), store.NewSecret("n"), store.NewSecret("v"), next(r.FormValue("next"))}
	http.SetCookie(w, &http.Cookie{Name: "botless_oidc", Value: base64.RawURLEncoding.EncodeToString(s.DB.Seal(jsonOf(st), "oidc")), Path: "/login", MaxAge: 600, HttpOnly: true, Secure: !s.Dev, SameSite: http.SameSiteLaxMode})
	sum := sha256.Sum256([]byte(st.Verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {p.ClientID}, "redirect_uri": {s.PublicURL + "/login/oidc/callback"}, "scope": {"openid email profile"},
		"state": {st.State}, "nonce": {st.Nonce}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	sep := "?"
	if strings.Contains(p.authorization, "?") {
		sep = "&"
	}
	http.Redirect(w, r, p.authorization+sep+q.Encode(), http.StatusSeeOther)
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	no := func(msg string) { page(w, 400, "Accesso non riuscito", messageTmpl, msg) }
	var st oidcState
	c, err := r.Cookie("botless_oidc")
	if err == nil {
		var raw []byte
		if raw, err = base64.RawURLEncoding.DecodeString(c.Value); err == nil {
			if raw, err = s.DB.Unseal(raw, "oidc"); err == nil {
				err = json.Unmarshal(raw, &st)
			}
		}
	}
	if err != nil || r.FormValue("state") != st.State {
		no("La richiesta di accesso è scaduta. Riprova.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "botless_oidc", Path: "/login", MaxAge: -1})
	p, err := s.provider(r.Context(), st.Provider)
	if err != nil || r.FormValue("code") == "" {
		no("Accesso annullato o rifiutato.")
		return
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {r.FormValue("code")}, "redirect_uri": {s.PublicURL + "/login/oidc/callback"},
		"client_id": {p.ClientID}, "client_secret": {p.Secret}, "code_verifier": {st.Verifier}}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, p.token, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := safehttp.Client.Do(req)
	if err != nil {
		no("Il sistema di accesso non risponde. Riprova.")
		return
	}
	defer resp.Body.Close()
	var tok struct {
		ID string `json:"id_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	who, err := p.claims(tok.ID, st.Nonce)
	if err != nil {
		no("Risposta non valida dal sistema di accesso.")
		return
	}
	if p.restrict {
		var ok bool
		_ = s.DB.QueryRow(r.Context(), `SELECT true FROM workspace_domains WHERE domain=$1 AND workspace_id=$2 AND verified_at IS NOT NULL`, domainOf(who.Email), p.workspace).Scan(&ok)
		if !ok {
			no("L'indirizzo " + who.Email + " non appartiene ai domini dell'azienda.")
			return
		}
	} else if !who.verified() {
		// The provider does not guarantee the address: check it by email.
		page(w, 200, "Accedi", loginTmpl, map[string]any{"Next": st.Next, "Error": "Conferma il tuo indirizzo: inseriscilo qui e ti invieremo un codice."})
		return
	}
	s.enter(w, r, who.Email, who.Name, p.workspace, st.Next)
}

type idClaims struct {
	Iss, Sub, Nonce, Email, Name string
	Aud                          any
	Exp                          int64
	TID                          string `json:"tid"`
	EmailVerified                any    `json:"email_verified"`
	DomainVerified               any    `json:"xms_edov"`
}

func (c idClaims) verified() bool {
	yes := func(v any) bool { return v == true || v == "true" || v == "1" || v == float64(1) }
	return yes(c.EmailVerified) || yes(c.DomainVerified)
}

// claims reads an ID token received straight from the token endpoint over
// TLS, where OpenID Connect Core 3.1.3.7 allows skipping the signature.
func (p *OIDC) claims(token, nonce string) (*idClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("oidc: not a token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c idClaims
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	aud := c.Aud == p.ClientID
	if l, ok := c.Aud.([]any); ok {
		for _, a := range l {
			aud = aud || a == p.ClientID
		}
	}
	issuer := strings.TrimRight(p.Issuer, "/")
	if p.ID == "microsoft" {
		issuer = "https://login.microsoftonline.com/" + c.TID + "/v2.0"
	}
	if !aud || c.Nonce != nonce || time.Now().Unix() > c.Exp+60 || strings.TrimRight(c.Iss, "/") != issuer || !strings.Contains(c.Email, "@") {
		return nil, errors.New("oidc: claims rejected")
	}
	return &c, nil
}
