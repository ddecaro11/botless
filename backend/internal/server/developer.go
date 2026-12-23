package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/pipeline"
	"github.com/ddecaro11/botless/backend/internal/safehttp"
	"github.com/ddecaro11/botless/backend/internal/store"
)

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

var webhookEvents = []string{"meeting.ready", "meeting.failed", "meeting.deleted"}

func (s *Server) developerRoutes() {
	type key struct {
		ID       string     `json:"id"`
		Name     string     `json:"name"`
		Scope    string     `json:"scope"`
		Created  time.Time  `json:"created_at"`
		LastUsed *time.Time `json:"last_used_at"`
		Expires  *time.Time `json:"expires_at"`
	}
	s.api("GET /v1/api_keys", func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT id, name, scope, created_at, last_used_at, expires_at FROM tokens WHERE user_id=$1 AND kind='api' ORDER BY created_at`, u.ID)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[key])
	})
	s.api("POST /v1/api_keys", func(w http.ResponseWriter, r *http.Request, u *User) error {
		var in struct {
			Name  string `json:"name"`
			Scope string `json:"scope"`
			Days  int    `json:"expires_in_days"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Scope == "" {
			in.Scope = "read"
		}
		if in.Name = strings.TrimSpace(in.Name); in.Name == "" || len(in.Name) > 80 || in.Scope != "read" && in.Scope != "write" || in.Days < 0 || in.Days > 3650 {
			return invalid("Nome, permesso o durata non validi.")
		}
		if u.Policy.DisableAPIKeys {
			return &Error{403, "policy_violation", "La tua azienda non permette le chiavi API.", false, nil}
		}
		t, err := s.newToken(r.Context(), "bk", "api", u.ID, "", in.Name, in.Scope, time.Duration(in.Days)*24*time.Hour)
		if err != nil {
			return err
		}
		s.DB.Audit(r.Context(), u.Workspace, u.ID, "api_key.create", in.Name, clientIP(r))
		reply(w, 201, map[string]string{"key": t, "name": in.Name, "scope": in.Scope})
		return nil
	})
	s.api("DELETE /v1/api_keys/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM tokens WHERE id=$1 AND user_id=$2 AND kind='api'`, r.PathValue("id"), u.ID)
	})
	type hook struct {
		ID      string    `json:"id"`
		URL     string    `json:"url"`
		Events  []string  `json:"events"`
		Active  bool      `json:"active"`
		Last    string    `json:"last_status"`
		Created time.Time `json:"created_at"`
	}
	s.api("GET /v1/webhooks", func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT id, url, events, active, last_status, created_at FROM webhooks WHERE user_id=$1 ORDER BY created_at`, u.ID)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[hook])
	})
	s.api("POST /v1/webhooks", func(w http.ResponseWriter, r *http.Request, u *User) error {
		var in hook
		if err := decode(r, &in); err != nil {
			return err
		}
		a, err := url.Parse(in.URL)
		if err != nil || a.Host == "" || a.User != nil || a.Scheme != "https" && !(s.Dev && a.Scheme == "http") || len(in.URL) > 2000 {
			return invalid("Serve un indirizzo https.")
		}
		if len(in.Events) == 0 {
			in.Events = []string{"meeting.ready"}
		}
		for _, e := range in.Events {
			if !slices.Contains(webhookEvents, e) {
				return invalid("Evento sconosciuto: " + e)
			}
		}
		var n int
		if err := s.DB.QueryRow(r.Context(), `SELECT count(*) FROM webhooks WHERE user_id=$1`, u.ID).Scan(&n); err != nil {
			return err
		}
		if n >= 20 {
			return invalid("Al massimo 20 webhook.")
		}
		id, secret := store.NewID("wh"), store.NewSecret("whsec")
		if _, err := s.DB.Exec(r.Context(), `INSERT INTO webhooks (id, user_id, url, secret, events) VALUES ($1,$2,$3,$4,$5)`, id, u.ID, in.URL, s.DB.Seal([]byte(secret), "webhook:"+id), in.Events); err != nil {
			return err
		}
		s.DB.Audit(r.Context(), u.Workspace, u.ID, "webhook.create", id, clientIP(r))
		reply(w, 201, map[string]any{"id": id, "url": in.URL, "events": in.Events, "active": true, "secret": secret})
		return nil
	})
	s.api("DELETE /v1/webhooks/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM webhooks WHERE id=$1 AND user_id=$2`, r.PathValue("id"), u.ID)
	})
}

// notify queues an event for the webhooks of a user.
func (s *Server) notify(ctx context.Context, user, event, meetingID string) {
	_, err := s.DB.Exec(ctx, `INSERT INTO jobs (kind, key) SELECT 'webhook', id || '/' || $2 || '/' || $3 FROM webhooks WHERE user_id=$1 AND active AND $2 = ANY(events) ON CONFLICT DO NOTHING`, user, event, meetingID)
	if err != nil {
		slog.Error("webhooks", "err", err)
	}
}

// onReady runs when a meeting is finished or fails.
func (s *Server) onReady(ctx context.Context, id, status string) {
	var user string
	if err := s.DB.QueryRow(ctx, `SELECT user_id FROM meetings WHERE id=$1`, id).Scan(&user); err != nil {
		return
	}
	s.notify(ctx, user, "meeting."+status, id)
	if status != "ready" {
		return
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO jobs (kind, key) SELECT 'export', $2 || '/' || provider FROM connections WHERE user_id=$1 AND status='ok' AND (settings->>'auto')::bool ON CONFLICT DO NOTHING`, user, id); err != nil {
		slog.Error("exports", "err", err)
	}
}

// settle stops the retries of an error that will not go away by itself.
func settle(err error) error {
	var e *Error
	if errors.As(err, &e) && !e.Retryable {
		return pipeline.Permanent{Err: err}
	}
	return err
}

// webhookJob delivers one event. The key is "<webhook>/<event>/<meeting>".
func (s *Server) webhookJob(ctx context.Context, key string, last bool) error {
	p := strings.SplitN(key, "/", 3)
	if len(p) != 3 {
		return nil
	}
	var user, address string
	var sealed []byte
	if err := s.DB.QueryRow(ctx, `SELECT user_id, url, secret FROM webhooks WHERE id=$1 AND active`, p[0]).Scan(&user, &address, &sealed); err != nil {
		return ignoreGone(err)
	}
	secret, err := s.DB.Unseal(sealed, "webhook:"+p[0])
	if err != nil {
		return err
	}
	data := map[string]any{"id": p[2]}
	if p[1] != "meeting.deleted" {
		u, err := s.loadUser(ctx, user)
		if err != nil {
			return ignoreGone(err)
		}
		m, err := s.meeting(ctx, u, p[2])
		if err != nil {
			return ignoreGone(err)
		}
		data = m.view()
		if sum, _, err := s.content(ctx, m); err == nil {
			data["summary"] = sum
		}
	}
	now := time.Now().Unix()
	body, _ := json.Marshal(map[string]any{"event": p[1], "created_at": time.Now().UTC(), "meeting": data})
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%d.%s", now, body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return pipeline.Permanent{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Botless-Webhook/1")
	req.Header.Set("X-Botless-Event", p[1])
	req.Header.Set("X-Botless-Delivery", hex.EncodeToString(store.Hash(key))[:32]) // same for every attempt
	req.Header.Set("X-Botless-Signature", fmt.Sprintf("t=%d,v1=%s", now, hex.EncodeToString(mac.Sum(nil))))
	resp, err := safehttp.Client.Do(req)
	status := ""
	if err != nil {
		status = "irraggiungibile"
		if errors.Is(err, safehttp.ErrBlocked) {
			status, err = "indirizzo non permesso", pipeline.Permanent{Err: err}
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if status = itoa(resp.StatusCode); resp.StatusCode >= 300 {
			err = fmt.Errorf("webhook: %s", resp.Status)
		}
		if resp.StatusCode == http.StatusGone {
			_, _ = s.DB.Exec(ctx, `UPDATE webhooks SET active=false WHERE id=$1`, p[0])
			err = nil
		}
	}
	_, _ = s.DB.Exec(ctx, `UPDATE webhooks SET last_status=$2 WHERE id=$1`, p[0], status)
	return err
}
