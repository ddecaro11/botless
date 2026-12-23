// Package uploader drains the spool in the background: it registers each
// meeting with the backend, uploads its chunks in order, finalizes it and
// polls until the summary is ready. Every step is idempotent, so the worker
// can stop and restart at any point (crash, sleep, network loss).
package uploader

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"botless/client/internal/api"
	"botless/client/internal/audio"
	"botless/client/internal/auth"
	"botless/client/internal/spool"
)

// Backend is the part of the API client the uploader needs.
type Backend interface {
	CreateMeeting(ctx context.Context, in api.CreateMeetingRequest) (*api.Meeting, error)
	UploadChunk(ctx context.Context, meetingID, track string, seq int, startMs, durationMs int64, wav []byte) (*api.ChunkAck, error)
	Finalize(ctx context.Context, meetingID string, in api.FinalizeRequest) (*api.Meeting, error)
	GetMeeting(ctx context.Context, meetingID string) (*api.Meeting, error)
	Redact(ctx context.Context, meetingID string, fromMs, toMs int64) error
}

// Uploader is the background worker.
type Uploader struct {
	Spool    *spool.Spool
	Backend  Backend
	Log      *slog.Logger
	OnUpdate func(spool.Meeting) // called after every state change
	// PollInterval is how often a processing meeting is polled; default 2 s.
	PollInterval time.Duration

	kick    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	retryAt map[string]time.Time
	backoff map[string]time.Duration
	authErr bool
}

func (u *Uploader) init() {
	u.once.Do(func() {
		u.kick = make(chan struct{}, 1)
		u.retryAt = map[string]time.Time{}
		u.backoff = map[string]time.Duration{}
		if u.Log == nil {
			u.Log = slog.Default()
		}
		if u.PollInterval <= 0 {
			u.PollInterval = 2 * time.Second
		}
	})
}

// Kick wakes the worker: call it after a new chunk, a stop, or a sign-in.
func (u *Uploader) Kick() {
	u.init()
	u.mu.Lock()
	u.authErr = false
	u.mu.Unlock()
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// Run processes the spool until ctx is cancelled.
func (u *Uploader) Run(ctx context.Context) {
	u.init()
	for {
		wait := u.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-u.kick:
		case <-time.After(wait):
		}
	}
}

// pass makes one sweep over the spool and returns how long to sleep.
func (u *Uploader) pass(ctx context.Context) time.Duration {
	idle := 30 * time.Second
	u.mu.Lock()
	blocked := u.authErr
	u.mu.Unlock()
	if blocked {
		return idle // wait for a Kick after sign-in
	}
	meetings, err := u.Spool.Meetings()
	if err != nil {
		u.Log.Error("uploader: list spool", "err", err)
		return 5 * time.Second
	}
	next := idle
	for _, m := range meetings {
		if ctx.Err() != nil {
			return 0
		}
		if m.Local {
			continue // never leaves this computer
		}
		u.mu.Lock()
		at := u.retryAt[m.ClientID]
		u.mu.Unlock()
		if d := time.Until(at); d > 0 {
			next = min(next, d)
			continue
		}
		wait, err := u.step(ctx, m)
		if err != nil {
			wait = u.fail(m, err)
		} else {
			u.resetBackoff(m.ClientID)
		}
		if wait > 0 {
			next = min(next, wait)
		}
	}
	return next
}

// step advances one meeting as far as it can. It returns how soon it wants
// to run again (0 = no preference).
func (u *Uploader) step(ctx context.Context, m spool.Meeting) (time.Duration, error) {
	switch m.State {
	case spool.StateReady, spool.StateFailed:
		return 0, nil
	case spool.StateProcessing:
		return u.poll(ctx, m)
	}

	if m.ServerID == "" {
		created, err := u.Backend.CreateMeeting(ctx, createRequest(m))
		if err != nil {
			return 0, err
		}
		m, err = u.Spool.Update(m.ClientID, func(x *spool.Meeting) error { x.ServerID = created.ID; return nil })
		if err != nil {
			return 0, err
		}
		u.notify(m)
	}

	refs, err := u.Spool.PendingChunks(m.ClientID)
	if err != nil {
		return 0, err
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		c, err := u.Spool.ReadChunk(ref)
		if err != nil {
			return 0, err
		}
		if _, err := u.Backend.UploadChunk(ctx, m.ServerID, string(c.Track), c.Seq, c.StartMs, c.DurationMs, c.WAV); err != nil {
			// Sent before, and silenced here since then: the redaction below
			// takes care of the copy on the backend.
			now, merr := u.Spool.Meeting(m.ClientID)
			if !api.IsCode(err, "chunk_conflict") || merr != nil || len(now.Forgotten) == 0 {
				return 0, err
			}
		}
		if err := u.Spool.DeleteChunk(ref); err != nil {
			return 0, err
		}
		u.resetBackoff(m.ClientID) // progress: a later failure starts again from a short wait
	}

	ended := m.State == spool.StateFinalizing // before the list of chunks was read, so it was complete
	// After the chunks: one of them may have been read before the user deleted it.
	if m, err = u.Spool.Meeting(m.ClientID); err != nil {
		return 0, err
	}
	for m.Told < len(m.Forgotten) {
		r := m.Forgotten[m.Told]
		if err := u.Backend.Redact(ctx, m.ServerID, r.From, r.To); err != nil {
			return 0, err
		}
		if m, err = u.Spool.Update(m.ClientID, func(x *spool.Meeting) error { x.Told++; return nil }); err != nil {
			return 0, err
		}
	}

	if !ended {
		return 0, nil // still recording: new chunks will Kick us
	}
	last := map[string]int{}
	for t, s := range m.LastSeq {
		last[string(t)] = s
	}
	notes := make([]api.Note, len(m.Notes))
	for i, n := range m.Notes {
		notes[i] = api.Note{OffsetMs: n.OffsetMs, Text: n.Text}
	}
	if _, err := u.Backend.Finalize(ctx, m.ServerID, api.FinalizeRequest{
		EndedAt: m.EndedAt, DurationMs: m.DurationMs, LastSeq: last, Notes: notes,
	}); err != nil {
		return 0, err
	}
	m, err = u.Spool.Update(m.ClientID, func(x *spool.Meeting) error { x.State = spool.StateProcessing; return nil })
	if err != nil {
		return 0, err
	}
	u.notify(m)
	return u.PollInterval, nil
}

func (u *Uploader) poll(ctx context.Context, m spool.Meeting) (time.Duration, error) {
	remote, err := u.Backend.GetMeeting(ctx, m.ServerID)
	if err != nil {
		return 0, err
	}
	switch remote.Status {
	case api.StatusReady:
		m, err = u.Spool.Update(m.ClientID, func(x *spool.Meeting) error { x.State = spool.StateReady; return nil })
		if err != nil {
			return 0, err
		}
		u.notify(m)
		// The summary lives on the backend now; the local copy is no longer needed.
		return 0, u.Spool.DeleteMeeting(m.ClientID)
	case api.StatusFailed:
		msg := "elaborazione non riuscita"
		if remote.Error != nil {
			msg = remote.Error.Message
		}
		return 0, u.markFailed(m, msg)
	}
	return u.PollInterval, nil
}

// fail decides what an error means: retry later, wait for sign-in, or give up.
func (u *Uploader) fail(m spool.Meeting, err error) time.Duration {
	if errors.Is(err, context.Canceled) {
		return 0
	}
	if errors.Is(err, auth.ErrNotSignedIn) {
		u.mu.Lock()
		u.authErr = true
		u.mu.Unlock()
		u.Log.Warn("uploader: waiting for sign-in")
		return 0
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) && !apiErr.Retryable() {
		switch {
		case apiErr.Status == http.StatusUnauthorized:
			u.mu.Lock()
			u.authErr = true
			u.mu.Unlock()
			return 0
		case apiErr.Body.Code == "missing_chunks":
			// We delete chunks only after the backend acknowledged them, so
			// this means the backend lost data: nothing left to resend.
			_ = u.markFailed(m, "il server non ha ricevuto tutto l'audio")
			return 0
		default:
			u.Log.Error("uploader: permanent error", "meeting", m.ClientID, "err", err)
			_ = u.markFailed(m, apiErr.Body.Message)
			return 0
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	d := u.backoff[m.ClientID]
	if d == 0 {
		d = time.Second
	} else {
		d = min(2*d, time.Minute)
	}
	u.backoff[m.ClientID] = d
	wait := d/2 + rand.N(d/2+1) // jitter
	if apiErr != nil && apiErr.RetryAfter > wait {
		wait = apiErr.RetryAfter
	}
	u.retryAt[m.ClientID] = time.Now().Add(wait)
	u.Log.Warn("uploader: will retry", "meeting", m.ClientID, "in", wait, "err", err)
	return wait
}

func (u *Uploader) resetBackoff(id string) {
	u.mu.Lock()
	delete(u.backoff, id)
	delete(u.retryAt, id)
	u.mu.Unlock()
}

func (u *Uploader) markFailed(m spool.Meeting, msg string) error {
	m, err := u.Spool.Update(m.ClientID, func(x *spool.Meeting) error {
		x.State = spool.StateFailed
		x.Error = msg
		return nil
	})
	if err == nil {
		u.notify(m)
	}
	return err
}

func (u *Uploader) notify(m spool.Meeting) {
	if u.OnUpdate != nil {
		u.OnUpdate(m)
	}
}

func createRequest(m spool.Meeting) api.CreateMeetingRequest {
	parts := make([]api.Participant, len(m.Participants))
	for i, p := range m.Participants {
		parts[i] = api.Participant{Name: p.Name, Email: p.Email}
	}
	tracks := make([]string, len(audio.Tracks))
	for i, t := range audio.Tracks {
		tracks[i] = string(t)
	}
	return api.CreateMeetingRequest{
		ClientMeetingID: m.ClientID,
		Title:           m.Title,
		StartedAt:       m.StartedAt,
		Platform:        m.Platform,
		Detection:       m.Detection,
		LanguageHint:    m.LanguageHint,
		Template:        m.Template,
		CalendarEventID: m.CalendarEventID,
		Participants:    parts,
		Audio: api.AudioFormat{
			Codec: "pcm_s16le", Container: "wav", SampleRate: audio.SampleRate, Channels: 1, Tracks: tracks,
		},
	}
}
