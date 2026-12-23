// Package pipeline does the slow work behind the API: recognition while the
// meeting is still going on, then diarization, summary, indexing, and the
// notifications to other systems. Work is a table of jobs in Postgres, so it
// survives restarts and spreads over several instances.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/stt"
)

// Handler runs a job. last says that a failure will not be tried again.
type Handler func(ctx context.Context, key string, last bool) error

// Embeddings turns texts into vectors for semantic search.
type Embeddings interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Pipeline holds the engines and the job handlers.
type Pipeline struct {
	DB         *store.Store
	STT        stt.Transcriber
	Diarizer   stt.Diarizer // may be nil
	Voice      stt.Embedder // may be nil
	Embeddings Embeddings   // may be nil
	// LLM returns the model for a user, or nil for extractive summaries.
	LLM func(ctx context.Context, userID string) (llm.Client, error)
	// OnReady is called after a meeting becomes ready or fails.
	OnReady func(ctx context.Context, meetingID, status string)

	handlers map[string]Handler
}

const (
	maxAttempts = 6
	lease       = 3 * time.Minute
)

// heavy jobs use the CPU or a paid provider; the others must not wait for them.
var heavy = map[string]bool{"asr": true, "process": true, "import": true}

// Permanent marks an error that trying again cannot fix.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }
func (p Permanent) Unwrap() error { return p.Err }

// Handle registers a job kind. Call it before Run.
func (p *Pipeline) Handle(kind string, h Handler) {
	if p.handlers == nil {
		p.handlers = map[string]Handler{}
	}
	p.handlers[kind] = h
}

// Run processes jobs until ctx ends.
func (p *Pipeline) Run(ctx context.Context, heavyWorkers, lightWorkers int) {
	p.Handle("asr", p.asrJob)
	p.Handle("process", p.processJob)
	p.Handle("index", p.indexJob)
	var groups [2][]string
	for k := range p.handlers {
		if heavy[k] {
			groups[0] = append(groups[0], k)
		} else {
			groups[1] = append(groups[1], k)
		}
	}
	var wg sync.WaitGroup
	for g, n := range []int{heavyWorkers, lightWorkers} {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p.loop(ctx, groups[g])
			}()
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.housekeeping(ctx)
	}()
	wg.Wait()
}

func (p *Pipeline) loop(ctx context.Context, kinds []string) {
	for ctx.Err() == nil {
		done, err := p.one(ctx, kinds)
		if err != nil && ctx.Err() == nil {
			slog.Error("jobs", "err", err)
		}
		if done {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (p *Pipeline) one(ctx context.Context, kinds []string) (bool, error) {
	var id int64
	var kind, key string
	var attempts int
	err := p.DB.QueryRow(ctx, `UPDATE jobs SET locked_until = now() + $2::interval, attempts = attempts + 1, again = false
		WHERE id = (SELECT id FROM jobs WHERE run_at <= now() AND (locked_until IS NULL OR locked_until < now()) AND kind = ANY($1)
			ORDER BY kind = 'process' DESC, run_at FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id, kind, key, attempts`, kinds, lease).Scan(&id, &kind, &key, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	jctx, cancel := context.WithCancel(ctx)
	go func() { // keep the lease while the job runs
		t := time.NewTicker(lease / 3)
		defer t.Stop()
		for {
			select {
			case <-jctx.Done():
				return
			case <-t.C:
				_, _ = p.DB.Exec(jctx, `UPDATE jobs SET locked_until = now() + $2::interval WHERE id = $1`, id, lease)
			}
		}
	}()
	last := attempts >= maxAttempts
	err = p.run(jctx, kind, key, last)
	cancel()
	if ctx.Err() != nil {
		// Shutting down: give the job back without counting the attempt.
		c, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_, err = p.DB.Exec(c, `UPDATE jobs SET locked_until = NULL, attempts = attempts - 1 WHERE id = $1`, id)
		return true, err
	}
	if err == nil {
		_, err = p.DB.Exec(ctx, `WITH d AS (DELETE FROM jobs WHERE id = $1 AND NOT again)
			UPDATE jobs SET again = false, locked_until = NULL, attempts = 0, run_at = now() WHERE id = $1 AND again`, id)
		return true, err
	}
	slog.Warn("job failed", "kind", kind, "key", key, "attempt", attempts, "err", err)
	var perm Permanent
	if last || errors.As(err, &perm) {
		_, err = p.DB.Exec(ctx, `DELETE FROM jobs WHERE id = $1`, id)
		return true, err
	}
	delay := time.Duration(1<<attempts) * time.Second
	_, err = p.DB.Exec(ctx, `UPDATE jobs SET locked_until = NULL, run_at = now() + $2::interval, last_error = $3 WHERE id = $1`, id, delay, err.Error())
	return true, err
}

func (p *Pipeline) run(ctx context.Context, kind, key string, last bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = Permanent{fmt.Errorf("panic: %v", r)}
			slog.Error("job panic", "kind", kind, "key", key, "panic", r)
		}
	}()
	return p.handlers[kind](ctx, key, last)
}

// housekeeping deletes what has expired.
func (p *Pipeline) housekeeping(ctx context.Context) {
	for ctx.Err() == nil {
		if err := p.sweep(ctx); err != nil && ctx.Err() == nil {
			slog.Error("housekeeping", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Minute):
		}
	}
}

func (p *Pipeline) sweep(ctx context.Context) error {
	for _, q := range []string{
		`DELETE FROM tokens WHERE expires_at < now() - interval '1 day'`,
		`DELETE FROM oauth_codes WHERE expires_at < now()`,
		`DELETE FROM login_codes WHERE expires_at < now()`,
		`DELETE FROM sso_requests WHERE expires_at < now()`,
		`DELETE FROM shares WHERE expires_at < now() - interval '30 days'`,
	} {
		if _, err := p.DB.Exec(ctx, q); err != nil {
			return err
		}
	}
	// Audio kept longer than the user or the company asked for.
	rows, err := p.DB.Query(ctx, `SELECT DISTINCT m.id FROM meetings m JOIN chunks c ON c.meeting_id = m.id AND c.blob_key <> ''
		JOIN users u ON u.id = m.user_id LEFT JOIN workspaces w ON w.id = u.workspace_id
		WHERE m.status = 'ready' AND m.updated_at < now() - make_interval(days =>
			least(coalesce((u.settings->>'keep_audio_days')::int, 0), coalesce((w.policy->>'max_audio_days')::int, 3650)))`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.DeleteAudio(ctx, id); err != nil {
			return err
		}
	}
	// Meetings beyond the company's retention.
	rows, err = p.DB.Query(ctx, `SELECT m.id FROM meetings m JOIN users u ON u.id = m.user_id JOIN workspaces w ON w.id = u.workspace_id
		WHERE (w.policy->>'retention_days')::int > 0 AND m.started_at < now() - make_interval(days => (w.policy->>'retention_days')::int)`)
	if err != nil {
		return err
	}
	if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.DeleteMeeting(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// DeleteAudio removes the recordings of a meeting and keeps the text.
func (p *Pipeline) DeleteAudio(ctx context.Context, id string) error {
	rows, err := p.DB.Query(ctx, `SELECT blob_key FROM chunks WHERE meeting_id = $1 AND blob_key <> ''`, id)
	if err != nil {
		return err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := p.DB.Blobs.Delete(ctx, k); err != nil {
			return err
		}
	}
	_, err = p.DB.Exec(ctx, `UPDATE chunks SET blob_key = '' WHERE meeting_id = $1`, id)
	return err
}

// DeleteMeeting removes a meeting with everything derived from it.
func (p *Pipeline) DeleteMeeting(ctx context.Context, id string) error {
	if err := p.DeleteAudio(ctx, id); err != nil {
		return err
	}
	_, err := p.DB.Exec(ctx, `DELETE FROM meetings WHERE id = $1`, id)
	return err
}
