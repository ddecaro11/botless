// Package auth signs the user in with OAuth 2.0 Authorization Code + PKCE and
// a loopback redirect (RFC 8252): the app opens the system browser, the user
// signs in on the web, and the browser hands the code back to a one-shot HTTP
// listener on 127.0.0.1. Tokens are kept in the OS credential store.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"botless/client/internal/keystore"
)

// ErrNotSignedIn means there is no stored session.
var ErrNotSignedIn = errors.New("auth: not signed in")

// Token is an OAuth token pair.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
}

// Manager signs in, stores and refreshes tokens. It implements api.TokenSource.
type Manager struct {
	BaseURL  string // backend origin, e.g. https://api.example.eu
	ClientID string // public client id of the desktop app
	Store    keystore.Store
	HTTP     *http.Client

	mu  sync.Mutex
	tok *Token
}

const storeKey = "oauth-token"

func (m *Manager) httpClient() *http.Client {
	if m.HTTP != nil {
		return m.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// SignedIn reports whether a session is stored.
func (m *Manager) SignedIn() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.load() == nil
}

func (m *Manager) load() error {
	if m.tok != nil {
		return nil
	}
	v, err := m.Store.Get(storeKey)
	if errors.Is(err, keystore.ErrNotFound) {
		return ErrNotSignedIn
	}
	if err != nil {
		return err
	}
	var t Token
	if err := json.Unmarshal([]byte(v), &t); err != nil {
		return ErrNotSignedIn
	}
	m.tok = &t
	return nil
}

func (m *Manager) save(t *Token) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	m.tok = t
	return m.Store.Set(storeKey, string(b))
}

// Login runs the browser flow. open must open the URL in the system browser.
func (m *Manager) Login(ctx context.Context, open func(string) error) error {
	verifier := randomString(48)
	challenge := sha256.Sum256([]byte(verifier))
	state := randomString(24)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("auth: open loopback listener: %w", err)
	}
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var res result
		switch {
		case q.Get("state") != state:
			res.err = errors.New("auth: state mismatch")
		case q.Get("error") != "":
			res.err = fmt.Errorf("auth: %s: %s", q.Get("error"), q.Get("error_description"))
		case q.Get("code") == "":
			res.err = errors.New("auth: no code in callback")
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		msg := "Accesso completato. Puoi chiudere questa finestra e tornare all'app."
		if res.err != nil {
			msg = "Accesso non riuscito: " + res.err.Error()
		}
		fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><body style=\"font-family:system-ui;padding:3em\"><p>%s</p>", html.EscapeString(msg))
		select {
		case results <- res:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {m.ClientID},
		"redirect_uri":          {redirect},
		"scope":                 {"meetings offline_access"},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	if err := open(m.BaseURL + "/oauth/authorize?" + q.Encode()); err != nil {
		return fmt.Errorf("auth: open browser: %w", err)
	}

	var res result
	select {
	case res = <-results:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Minute):
		return errors.New("auth: sign-in timed out")
	}
	if res.err != nil {
		return res.err
	}
	tok, err := m.exchange(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {redirect},
		"client_id":     {m.ClientID},
		"code_verifier": {verifier},
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.save(tok)
}

// Logout forgets the session locally and revokes the refresh token (best effort).
func (m *Manager) Logout(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.load() == nil && m.tok.RefreshToken != "" {
		form := url.Values{"token": {m.tok.RefreshToken}, "client_id": {m.ClientID}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.BaseURL+"/oauth/revoke", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if resp, err := m.httpClient().Do(req); err == nil {
			resp.Body.Close()
		}
	}
	m.tok = nil
	return m.Store.Delete(storeKey)
}

// Token returns a valid access token, refreshing it when it expires within a minute.
func (m *Manager) Token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return "", err
	}
	if time.Until(m.tok.Expiry) > time.Minute {
		return m.tok.AccessToken, nil
	}
	return m.refreshLocked(ctx)
}

// Refresh forces a refresh.
func (m *Manager) Refresh(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return "", err
	}
	return m.refreshLocked(ctx)
}

func (m *Manager) refreshLocked(ctx context.Context) (string, error) {
	tok, err := m.exchange(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {m.tok.RefreshToken},
		"client_id":     {m.ClientID},
	})
	var oe *oauthError
	if errors.As(err, &oe) && oe.Code == "invalid_grant" {
		// The session was revoked or expired: the user must sign in again.
		m.tok = nil
		_ = m.Store.Delete(storeKey)
		return "", ErrNotSignedIn
	}
	if err != nil {
		return "", err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = m.tok.RefreshToken
	}
	if err := m.save(tok); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *oauthError) Error() string { return "auth: " + e.Code + ": " + e.Description }

func (m *Manager) exchange(ctx context.Context, form url.Values) (*Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.BaseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var oe oauthError
		if json.NewDecoder(resp.Body).Decode(&oe) == nil && oe.Code != "" {
			return nil, &oe
		}
		return nil, fmt.Errorf("auth: token endpoint returned %d", resp.StatusCode)
	}
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.AccessToken == "" {
		return nil, errors.New("auth: empty access token")
	}
	return &Token{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		Expiry:       time.Now().Add(time.Duration(body.ExpiresIn) * time.Second),
	}, nil
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
