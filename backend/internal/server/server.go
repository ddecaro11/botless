// Package server is the HTTP API of docs/backend-api.md plus the web app.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/mail"
	"github.com/ddecaro11/botless/backend/internal/pipeline"
	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/llm"
)

// Config of the server.
type Config struct {
	PublicURL string // how browsers reach the backend, without a final slash
	Dev       bool   // accept http, print login codes
	// DevLogin signs in this address without asking, for tests of the client.
	DevLogin string
	// OIDC providers of the sign-in page.
	Providers []OIDC
	Plans     map[string]Plan
	// SelfHosted says that a single company runs this server, so its cloud
	// identity may be used for the models of its teams.
	SelfHosted bool
	// ClientVersion is the latest desktop program and ClientURL the page to
	// get it from: programs that are older tell their user.
	ClientVersion, ClientURL string
	// Apps are the OAuth registrations with third-party services.
	Apps map[string]App
	// HTTP reaches those services; tests replace it.
	HTTP *http.Client
}

// Plan limits; zero means unlimited.
type Plan struct{ MonthlyMinutes, MaxMeetingMinutes int }

// DefaultPlans of the hosted service.
var DefaultPlans = map[string]Plan{"free": {300, 120}, "pro": {0, 240}, "team": {0, 240}}

// Server handles requests.
type Server struct {
	Config
	DB   *store.Store
	Pipe *pipeline.Pipeline
	Mail mail.Sender
	// DefaultLLM is used unless the company brings its own model; nil for none.
	DefaultLLM llm.Client

	mux   *http.ServeMux
	hub   hub
	limit limiter
	oidc  discovery
	llmMu sync.Mutex
	llms  map[string]llm.Client
	txt   func(domain string) []string // DNS, in tests
}

// New wires the routes.
func New(c Config, db *store.Store, p *pipeline.Pipeline, m mail.Sender) *Server {
	if c.Plans == nil {
		c.Plans = DefaultPlans
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	s := &Server{Config: c, DB: db, Pipe: p, Mail: m, mux: http.NewServeMux()}
	p.LLM = s.LLM
	p.OnReady = s.onReady
	p.Handle("webhook", s.webhookJob)
	p.Handle("export", s.exportJob)
	p.Handle("import", s.importJob)
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/app", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"version": s.ClientVersion, "url": s.ClientURL})
	})
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DB.Ping(r.Context()); err != nil {
			http.Error(w, "database", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	s.appRoutes()
	s.authRoutes()
	s.meetingRoutes()
	s.folderRoutes()
	s.libraryRoutes()
	s.searchRoutes()
	s.chatRoutes()
	s.connectRoutes()
	s.exportRoutes()
	s.calendarRoutes()
	s.workspaceRoutes()
	s.scimRoutes()
	s.samlRoutes()
	s.developerRoutes()
	s.mcpRoutes()
	s.importRoutes()
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	if !s.Dev {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	defer func() {
		if e := recover(); e != nil {
			if e == http.ErrAbortHandler {
				panic(e)
			}
			slog.Error("panic", "path", r.URL.Path, "err", e)
			fail(w, errUnavailable)
		}
	}()
	s.mux.ServeHTTP(w, r)
}

// Error is an API error as the contract describes it.
type Error struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

var (
	errUnavailable  = &Error{503, "unavailable", "Servizio temporaneamente non disponibile. Riprova tra poco.", true, nil}
	errUnauthorized = &Error{401, "unauthorized", "Accesso scaduto. Accedi di nuovo.", false, nil}
	errNotFound     = &Error{404, "not_found", "Elemento non trovato.", false, nil}
	errForbidden    = &Error{403, "forbidden", "Non hai il permesso per questa operazione.", false, nil}
	errReadOnly     = &Error{403, "forbidden", "Questa chiave API permette solo la lettura.", false, nil}
)

func invalid(msg string) *Error { return &Error{422, "invalid_request", msg, false, nil} }

func fail(w http.ResponseWriter, err error) {
	var e *Error
	switch {
	case errors.As(err, &e):
	case errors.Is(err, pgx.ErrNoRows):
		e = errNotFound
	case errors.Is(err, context.Canceled):
		return
	default:
		slog.Error("request", "err", err)
		e = errUnavailable
	}
	reply(w, e.Status, map[string]any{"error": e})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// User of a request.
type User struct {
	ID, Email, Name, Plan, Role string
	Workspace                   *string
	Settings                    Settings
	Policy                      Policy
	Scope                       string
}

func (u *User) admin() bool {
	return u.Workspace != nil && (u.Role == "owner" || u.Role == "admin")
}

// Settings of a user.
type Settings struct {
	Language        string `json:"default_language"`
	Template        string `json:"default_template"`
	SummaryLanguage string `json:"summary_language"`
	KeepAudioDays   int    `json:"keep_audio_days"`
	Voiceprints     bool   `json:"voiceprints"`
}

// Policy a company sets for its members.
type Policy struct {
	// Processing: "" lets people choose, "local" and "cloud" force one.
	Processing string `json:"processing"`
	// Models lists the language models allowed; empty allows the default one.
	Models          []string `json:"models"`
	RequireNotice   bool     `json:"require_notice"`
	BlockExternal   bool     `json:"block_external"`
	RetentionDays   int      `json:"retention_days"`
	MaxAudioDays    *int     `json:"max_audio_days,omitempty"`
	PublicLinks     *bool    `json:"public_links,omitempty"`
	AllowedExports  []string `json:"allowed_exports,omitempty"`
	MinimumVersion  string   `json:"minimum_version,omitempty"`
	DisableUpdates  bool     `json:"disable_updates"`
	RequireSSO      bool     `json:"require_sso"`
	DisableDictate  bool     `json:"disable_dictation"`
	DisableAPIKeys  bool     `json:"disable_api_keys"`
	DisableVoices   bool     `json:"disable_voiceprints"`
	NoticeText      string   `json:"notice_text,omitempty"`
	InternalDomains []string `json:"internal_domains,omitempty"`
}

type handler func(w http.ResponseWriter, r *http.Request, u *User) error

// api registers an authenticated endpoint.
func (s *Server) api(pattern string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		u, err := s.authenticate(r)
		if err != nil {
			fail(w, err)
			return
		}
		if wait := s.limit.take(u.ID); wait > 0 {
			w.Header().Set("Retry-After", itoa(int(wait/time.Second)+1))
			fail(w, &Error{429, "rate_limited", "Troppe richieste. Riprova tra poco.", true, nil})
			return
		}
		if u.Scope == "read" && r.Method != http.MethodGet {
			fail(w, errReadOnly)
			return
		}
		if err := h(w, r, u); err != nil {
			fail(w, err)
		}
	})
}

func decode(r *http.Request, v any) error { return decodeMax(r, v, 4<<20) }

func decodeMax(r *http.Request, v any, limit int64) error {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, limit))
	if err != nil {
		return &Error{413, "invalid_request", "Richiesta troppo grande.", false, nil}
	}
	if err := json.Unmarshal(b, v); err != nil {
		return &Error{400, "invalid_request", "JSON non valido.", false, nil}
	}
	return nil
}

func clientIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(f[strings.LastIndexByte(f, ',')+1:]) // the hop our proxy saw
	}
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return h
}

// limiter is a token bucket per key: 30 requests a second with bursts of 120.
type limiter struct {
	mu sync.Mutex
	m  map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func (l *limiter) take(key string) time.Duration { return l.takeAt(key, 30, 120) }

func (l *limiter) takeAt(key string, rate, burst float64) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.m == nil || len(l.m) > 50000 {
		l.m = map[string]*bucket{}
	}
	b := l.m[key]
	if b == nil {
		b = &bucket{burst, now}
		l.m[key] = b
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / rate * float64(time.Second))
	}
	b.tokens--
	return 0
}
