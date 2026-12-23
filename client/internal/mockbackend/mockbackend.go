// Package mockbackend is an in-memory implementation of the backend contract
// (docs/backend-api.md). It exists for local development and integration
// tests: it validates requests exactly as the real backend must, and returns
// a fake transcript and summary instead of running speech-to-text and an LLM.
package mockbackend

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options tunes the mock.
type Options struct {
	ProcessingDelay time.Duration // time between finalize and "ready"; default 2 s
	TokenTTL        time.Duration // access token lifetime; default 1 h
	ChunkSeconds    int           // returned in the upload policy; default 30
	MaxChunkBytes   int64         // default 5 MiB
	// FailEveryNthChunk makes every Nth chunk upload fail with a retryable 503,
	// to exercise the client's retry logic. 0 disables it.
	FailEveryNthChunk int
}

type chunk struct {
	StartMs, DurationMs int64
	SHA256              string
	Bytes               int
	RMS                 float64
}

type meeting struct {
	Owner      string
	Req        createRequest
	ID         string
	Status     string
	Created    time.Time
	EndedAt    *time.Time
	DurationMs int64
	Chunks     map[string]map[int]chunk
	Notes      []note
	ReadyAt    time.Time
}

type createRequest struct {
	ClientMeetingID string    `json:"client_meeting_id"`
	Title           string    `json:"title"`
	StartedAt       time.Time `json:"started_at"`
	Platform        string    `json:"platform"`
	Detection       string    `json:"detection"`
	LanguageHint    string    `json:"language_hint"`
	Template        string    `json:"template"`
	CalendarEventID string    `json:"calendar_event_id,omitempty"`
	Participants    []struct {
		Name  string `json:"name,omitempty"`
		Email string `json:"email,omitempty"`
	} `json:"participants,omitempty"`
	Audio struct {
		Codec      string   `json:"codec"`
		Container  string   `json:"container"`
		SampleRate int      `json:"sample_rate"`
		Channels   int      `json:"channels"`
		Tracks     []string `json:"tracks"`
	} `json:"audio"`
}

type note struct {
	OffsetMs int64  `json:"offset_ms"`
	Text     string `json:"text"`
}

type authCode struct {
	ClientID, Redirect, Challenge string
	Expires                       time.Time
}

type token struct {
	User    string
	Expires time.Time
}

// Server is the mock backend. It implements http.Handler.
type Server struct {
	opts       Options
	mu         sync.Mutex
	codes      map[string]authCode
	access     map[string]token
	refresh    map[string]string // refresh token -> user
	meetings   map[string]*meeting
	byClient   map[string]string // owner/client_meeting_id -> id
	uploads    int
	redactions []Redaction
	mux        *http.ServeMux
	now        func() time.Time
}

// New returns a mock backend.
func New(opts Options) *Server {
	if opts.ProcessingDelay == 0 {
		opts.ProcessingDelay = 2 * time.Second
	}
	if opts.TokenTTL == 0 {
		opts.TokenTTL = time.Hour
	}
	if opts.ChunkSeconds == 0 {
		opts.ChunkSeconds = 30
	}
	if opts.MaxChunkBytes == 0 {
		opts.MaxChunkBytes = 5 << 20
	}
	s := &Server{
		opts: opts, codes: map[string]authCode{}, access: map[string]token{}, refresh: map[string]string{},
		meetings: map[string]*meeting{}, byClient: map[string]string{}, mux: http.NewServeMux(), now: time.Now,
	}
	s.mux.HandleFunc("GET /oauth/authorize", s.authorize)
	s.mux.HandleFunc("POST /oauth/token", s.token)
	s.mux.HandleFunc("POST /oauth/revoke", s.revoke)
	s.mux.HandleFunc("GET /v1/me", s.auth(s.me))
	s.mux.HandleFunc("POST /v1/meetings", s.auth(s.createMeeting))
	s.mux.HandleFunc("GET /v1/meetings", s.auth(s.listMeetings))
	s.mux.HandleFunc("GET /v1/meetings/{id}", s.auth(s.getMeeting))
	s.mux.HandleFunc("DELETE /v1/meetings/{id}", s.auth(s.deleteMeeting))
	s.mux.HandleFunc("POST /v1/meetings/{id}/redact", s.auth(s.redact))
	s.mux.HandleFunc("PUT /v1/meetings/{id}/tracks/{track}/chunks/{seq}", s.auth(s.putChunk))
	s.mux.HandleFunc("POST /v1/meetings/{id}/finalize", s.auth(s.finalize))
	s.mux.HandleFunc("GET /v1/meetings/{id}/summary", s.auth(s.summary))
	s.mux.HandleFunc("GET /v1/meetings/{id}/transcript", s.auth(s.transcript))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// ---- helpers ----

func randomID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string, retryable bool, details map[string]any) {
	body := map[string]any{"code": code, "message": msg, "retryable": retryable}
	if details != nil {
		body["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": body})
}

func (s *Server) auth(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		t, found := s.access[tok]
		s.mu.Unlock()
		if !ok || !found || s.now().After(t.Expires) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "token mancante, scaduto o non valido", false, nil)
			return
		}
		h(w, r, t.User)
	}
}

// ---- OAuth ----

func loopback(redirect string) bool {
	u, err := url.Parse(redirect)
	return err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1") && u.Path == "/callback"
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect := q.Get("redirect_uri")
	if !loopback(redirect) {
		http.Error(w, "redirect_uri must be a loopback URL", http.StatusBadRequest)
		return
	}
	back, _ := url.Parse(redirect)
	rq := url.Values{"state": {q.Get("state")}}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("client_id") == "" {
		rq.Set("error", "invalid_request")
		back.RawQuery = rq.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
		return
	}
	// The mock signs in the single dev user without asking.
	code := randomID("code_")
	s.mu.Lock()
	s.codes[code] = authCode{ClientID: q.Get("client_id"), Redirect: redirect, Challenge: q.Get("code_challenge"), Expires: s.now().Add(5 * time.Minute)}
	s.mu.Unlock()
	rq.Set("code", code)
	back.RawQuery = rq.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (s *Server) issue(w http.ResponseWriter, user string) {
	at, rt := randomID("at_"), randomID("rt_")
	s.access[at] = token{User: user, Expires: s.now().Add(s.opts.TokenTTL)}
	s.refresh[rt] = user
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": at, "refresh_token": rt, "token_type": "Bearer", "expires_in": int(s.opts.TokenTTL.Seconds()),
	})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		c, ok := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || s.now().After(c.Expires) || c.Redirect != r.PostForm.Get("redirect_uri") ||
			c.ClientID != r.PostForm.Get("client_id") || base64.RawURLEncoding.EncodeToString(sum[:]) != c.Challenge {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "code o code_verifier non validi"})
			return
		}
		s.issue(w, "user_dev")
	case "refresh_token":
		rt := r.PostForm.Get("refresh_token")
		user, ok := s.refresh[rt]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "refresh token non valido"})
			return
		}
		delete(s.refresh, rt) // rotation: each refresh token works once
		s.issue(w, user)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	delete(s.refresh, r.PostForm.Get("token"))
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// ---- API ----

func (s *Server) me(w http.ResponseWriter, _ *http.Request, user string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": user, "email": "dev@example.com", "name": "Utente di sviluppo", "plan": "pro",
		"limits":   map[string]int{"monthly_minutes": 0, "used_minutes": 0, "max_meeting_minutes": 240},
		"settings": map[string]string{"default_language": "auto", "default_template": "general"},
	})
}

var validPlatforms = map[string]bool{"zoom": true, "google_meet": true, "teams": true, "webex": true, "slack": true, "in_person": true, "other": true}

func (s *Server) createMeeting(w http.ResponseWriter, r *http.Request, user string) {
	var req createRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "JSON non valido: "+err.Error(), false, nil)
		return
	}
	switch {
	case req.ClientMeetingID == "":
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", "client_meeting_id obbligatorio", false, nil)
		return
	case req.StartedAt.IsZero():
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", "started_at obbligatorio", false, nil)
		return
	case !validPlatforms[req.Platform]:
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", "platform non valida", false, nil)
		return
	case req.Audio.Codec != "pcm_s16le" || req.Audio.Container != "wav" || req.Audio.SampleRate != 16000 || req.Audio.Channels != 1:
		writeError(w, http.StatusUnprocessableEntity, "unsupported_audio_format", "formato audio non supportato", false, nil)
		return
	case len(req.Audio.Tracks) == 0:
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", "audio.tracks obbligatorio", false, nil)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.byClient[user+"/"+req.ClientMeetingID]; ok {
		writeJSON(w, http.StatusOK, s.view(s.meetings[id], true))
		return
	}
	m := &meeting{Owner: user, Req: req, ID: randomID("mtg_"), Status: "recording", Created: s.now(), Chunks: map[string]map[int]chunk{}}
	for _, t := range req.Audio.Tracks {
		m.Chunks[t] = map[int]chunk{}
	}
	s.meetings[m.ID] = m
	s.byClient[user+"/"+req.ClientMeetingID] = m.ID
	writeJSON(w, http.StatusCreated, s.view(m, true))
}

// view renders a meeting; the caller holds s.mu.
func (s *Server) view(m *meeting, withUpload bool) map[string]any {
	if m.Status == "processing" && !s.now().Before(m.ReadyAt) {
		m.Status = "ready"
	}
	v := map[string]any{
		"id": m.ID, "client_meeting_id": m.Req.ClientMeetingID, "title": m.Req.Title, "status": m.Status,
		"platform": m.Req.Platform, "started_at": m.Req.StartedAt, "duration_ms": m.DurationMs,
	}
	if m.EndedAt != nil {
		v["ended_at"] = m.EndedAt
	}
	if m.Status == "ready" {
		v["language"] = "it"
	}
	if m.Status == "processing" {
		total := float64(s.opts.ProcessingDelay)
		left := float64(m.ReadyAt.Sub(s.now()))
		pct := int(100 * (1 - left/total))
		stage := "transcribing"
		if pct >= 60 {
			stage = "summarizing"
		}
		v["progress"] = map[string]any{"stage": stage, "percent": pct}
	}
	if withUpload {
		v["upload"] = map[string]any{"chunk_seconds": s.opts.ChunkSeconds, "max_chunk_bytes": s.opts.MaxChunkBytes}
	}
	return v
}

func (s *Server) find(w http.ResponseWriter, r *http.Request, user string) *meeting {
	m, ok := s.meetings[r.PathValue("id")]
	if !ok || m.Owner != user {
		writeError(w, http.StatusNotFound, "not_found", "riunione non trovata", false, nil)
		return nil
	}
	return m
}

func (s *Server) getMeeting(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.find(w, r, user); m != nil {
		writeJSON(w, http.StatusOK, s.view(m, false))
	}
}

func (s *Server) listMeetings(w http.ResponseWriter, r *http.Request, user string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []*meeting
	for _, m := range s.meetings {
		if m.Owner == user {
			all = append(all, m)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Req.StartedAt.After(all[j].Req.StartedAt) })
	items := []map[string]any{}
	for i := offset; i < len(all) && i < offset+limit; i++ {
		items = append(items, s.view(all[i], false))
	}
	out := map[string]any{"items": items}
	if offset+limit < len(all) {
		out["next_cursor"] = strconv.Itoa(offset + limit)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteMeeting(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.find(w, r, user); m != nil {
		delete(s.meetings, m.ID)
		delete(s.byClient, user+"/"+m.Req.ClientMeetingID)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) putChunk(w http.ResponseWriter, r *http.Request, user string) {
	seq, err := strconv.Atoi(r.PathValue("seq"))
	if err != nil || seq < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "seq non valido", false, nil)
		return
	}
	startMs, err1 := strconv.ParseInt(r.Header.Get("X-Chunk-Start-Ms"), 10, 64)
	durMs, err2 := strconv.ParseInt(r.Header.Get("X-Chunk-Duration-Ms"), 10, 64)
	if err1 != nil || err2 != nil || startMs < 0 || durMs <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "X-Chunk-Start-Ms e X-Chunk-Duration-Ms obbligatori", false, nil)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "audio/wav" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_audio_format", "Content-Type deve essere audio/wav", false, nil)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.opts.MaxChunkBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "corpo non leggibile", true, nil)
		return
	}
	if int64(len(body)) > s.opts.MaxChunkBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "chunk_too_large", "chunk oltre max_chunk_bytes", false, nil)
		return
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	if h := r.Header.Get("X-Content-SHA256"); !strings.EqualFold(h, hash) {
		writeError(w, http.StatusBadRequest, "checksum_mismatch", "X-Content-SHA256 non corrisponde al corpo", true, nil)
		return
	}
	rms, ok := wavRMS(body)
	if !ok {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_audio_format", "atteso WAV PCM 16 kHz mono 16 bit", false, nil)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(w, r, user)
	if m == nil {
		return
	}
	track := r.PathValue("track")
	chunks, ok := m.Chunks[track]
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "traccia non dichiarata alla creazione", false, nil)
		return
	}
	if prev, ok := chunks[seq]; ok {
		if prev.SHA256 == hash {
			writeJSON(w, http.StatusOK, map[string]any{"track": track, "seq": seq, "duplicate": true})
			return
		}
		writeError(w, http.StatusConflict, "chunk_conflict", "seq già ricevuto con contenuto diverso", false, nil)
		return
	}
	if m.Status != "recording" {
		writeError(w, http.StatusConflict, "meeting_not_recording", "la riunione è già stata chiusa", false, nil)
		return
	}
	s.uploads++
	if n := s.opts.FailEveryNthChunk; n > 0 && s.uploads%n == 0 {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "errore simulato", true, nil)
		return
	}
	chunks[seq] = chunk{StartMs: startMs, DurationMs: durMs, SHA256: hash, Bytes: len(body), RMS: rms}
	writeJSON(w, http.StatusCreated, map[string]any{"track": track, "seq": seq, "duplicate": false})
}

func wavRMS(b []byte) (float64, bool) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" || string(b[12:16]) != "fmt " ||
		binary.LittleEndian.Uint16(b[20:]) != 1 || binary.LittleEndian.Uint16(b[22:]) != 1 ||
		binary.LittleEndian.Uint32(b[24:]) != 16000 || binary.LittleEndian.Uint16(b[34:]) != 16 || string(b[36:40]) != "data" {
		return 0, false
	}
	data := b[44:]
	if len(data) == 0 {
		return 0, true
	}
	var sum float64
	for i := 0; i+1 < len(data); i += 2 {
		x := float64(int16(binary.LittleEndian.Uint16(data[i:]))) / 32768
		sum += x * x
	}
	return math.Sqrt(sum / float64(len(data)/2)), true
}

func (s *Server) finalize(w http.ResponseWriter, r *http.Request, user string) {
	var req struct {
		EndedAt    time.Time      `json:"ended_at"`
		DurationMs int64          `json:"duration_ms"`
		LastSeq    map[string]int `json:"last_seq"`
		Notes      []note         `json:"notes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "JSON non valido", false, nil)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(w, r, user)
	if m == nil {
		return
	}
	if m.Status != "recording" {
		writeJSON(w, http.StatusOK, s.view(m, false)) // finalize is idempotent
		return
	}
	missing := map[string][]int{}
	for track, chunks := range m.Chunks {
		last, ok := req.LastSeq[track]
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "invalid_request", "last_seq manca per la traccia "+track, false, nil)
			return
		}
		for i := 0; i <= last; i++ {
			if _, ok := chunks[i]; !ok {
				missing[track] = append(missing[track], i)
			}
		}
	}
	if len(missing) > 0 {
		writeError(w, http.StatusConflict, "missing_chunks", "mancano alcuni chunk: inviali e riprova", false, map[string]any{"missing": missing})
		return
	}
	ended := req.EndedAt
	m.EndedAt, m.DurationMs, m.Notes = &ended, req.DurationMs, req.Notes
	m.Status, m.ReadyAt = "processing", s.now().Add(s.opts.ProcessingDelay)
	writeJSON(w, http.StatusAccepted, s.view(m, false))
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request, user string) *meeting {
	m := s.find(w, r, user)
	if m == nil {
		return nil
	}
	s.view(m, false) // refresh status
	if m.Status != "ready" {
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusConflict, "not_ready", "riassunto non ancora pronto", true, map[string]any{"status": m.Status})
		return nil
	}
	return m
}

// segments turns chunk loudness into fake speech: every loud chunk becomes
// one segment. Enough to see the shape of the data in the client.
func segments(m *meeting) []map[string]any {
	var out []map[string]any
	for track, chunks := range m.Chunks {
		label := "me"
		if track != "mic" {
			label = "speaker_1"
		}
		for seq, c := range chunks {
			if c.RMS < 0.01 {
				continue
			}
			out = append(out, map[string]any{
				"speaker":  map[string]any{"label": label, "track": track},
				"start_ms": c.StartMs, "end_ms": c.StartMs + c.DurationMs,
				"text": fmt.Sprintf("[trascrizione simulata: %s, blocco %d]", track, seq),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["start_ms"].(int64) < out[j]["start_ms"].(int64) })
	return out
}

func (s *Server) transcript(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.ready(w, r, user); m != nil {
		writeJSON(w, http.StatusOK, map[string]any{"meeting_id": m.ID, "language": "it", "segments": segments(m)})
	}
}

func (s *Server) summary(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.ready(w, r, user)
	if m == nil {
		return
	}
	minutes := m.DurationMs / 60000
	ref := []map[string]int64{{"start_ms": 0, "end_ms": min(m.DurationMs, 30000)}}
	keyPoints := []map[string]any{
		{"text": fmt.Sprintf("Riunione di %d minuti registrata senza bot (riassunto simulato).", minutes), "refs": ref},
	}
	for _, n := range m.Notes {
		keyPoints = append(keyPoints, map[string]any{
			"text": "Nota dell'utente: " + n.Text,
			"refs": []map[string]int64{{"start_ms": n.OffsetMs, "end_ms": n.OffsetMs}},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"meeting_id": m.ID, "language": "it", "template": m.Req.Template, "title": m.Req.Title,
		"overview":   "Questo è un riassunto generato dal backend finto: serve a provare il client.",
		"key_points": keyPoints,
		"decisions":  []map[string]any{{"text": "Usare il backend finto finché quello reale non è pronto.", "refs": ref}},
		"action_items": []map[string]any{{
			"text": "Collegare il backend reale", "owner": map[string]string{"name": "Team backend"}, "refs": ref,
		}},
		"follow_up_email": map[string]string{
			"subject": "Recap: " + m.Req.Title,
			"body":    "Ciao a tutti,\n\ngrazie per la riunione. Ecco i punti principali...\n",
		},
		"generated_at": s.now().UTC(),
	})
}

// Redaction asked by the client.
type Redaction struct {
	Meeting string `json:"-"`
	From    int64  `json:"from_ms"`
	To      int64  `json:"to_ms"`
}

func (s *Server) redact(w http.ResponseWriter, r *http.Request, _ string) {
	x := Redaction{Meeting: r.PathValue("id")}
	if err := json.NewDecoder(r.Body).Decode(&x); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.redactions = append(s.redactions, x)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// Redactions received so far.
func (s *Server) Redactions() []Redaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Redaction(nil), s.redactions...)
}

// Meetings lists the ids of the meetings received.
func (s *Server) Meetings() (ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.meetings {
		ids = append(ids, id)
	}
	return ids
}
