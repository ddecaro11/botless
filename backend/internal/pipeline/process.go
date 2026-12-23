package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/transcript"
)

type record struct {
	id, user, title, platform, hint, template, status, source string
	started                                                   time.Time
	duration                                                  int64
	participants                                              []meeting.Participant
	notes                                                     []meeting.Note
	speakers                                                  map[string]meeting.Participant
	tr                                                        *meeting.Transcript
	me                                                        meeting.Participant
	voiceprints                                               bool
	keepDays                                                  int
	summaryLanguage                                           string
}

func (p *Pipeline) read(ctx context.Context, id string) (*record, error) {
	r := &record{id: id}
	err := p.DB.QueryRow(ctx, `SELECT m.user_id, m.title, m.platform, m.language_hint, m.template, m.status, m.source, m.started_at, m.duration_ms,
		m.participants, m.notes, m.speakers, m.transcript, u.name, u.email, coalesce((u.settings->>'voiceprints')::bool, false),
		least(coalesce((u.settings->>'keep_audio_days')::int, 0), coalesce((w.policy->>'max_audio_days')::int, 3650)),
		coalesce(u.settings->>'summary_language', '')
		FROM meetings m JOIN users u ON u.id = m.user_id LEFT JOIN workspaces w ON w.id = u.workspace_id WHERE m.id = $1`, id).
		Scan(&r.user, &r.title, &r.platform, &r.hint, &r.template, &r.status, &r.source, &r.started, &r.duration,
			&r.participants, &r.notes, &r.speakers, &r.tr, &r.me.Name, &r.me.Email, &r.voiceprints, &r.keepDays, &r.summaryLanguage)
	return r, err
}

func (p *Pipeline) progress(ctx context.Context, id, stage string, percent int) {
	_, _ = p.DB.Exec(ctx, `WITH u AS (UPDATE meetings SET progress = jsonb_build_object('stage', $2::text, 'percent', $3::int) WHERE id = $1 AND status = 'processing')
		SELECT pg_notify('meeting', $1)`, id, stage, percent)
}

// processJob takes a finalized meeting to ready. The key is the meeting id,
// with "/summary" to write only the summary again.
func (p *Pipeline) processJob(ctx context.Context, key string, last bool) error {
	id, only, _ := strings.Cut(key, "/")
	err := p.process(ctx, id, only == "summary")
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	var perm Permanent
	if !last && !errors.As(err, &perm) || ctx.Err() != nil {
		return err
	}
	slog.Error("meeting failed", "meeting", id, "err", err)
	body := map[string]any{"code": "processing_failed", "message": "Non è stato possibile elaborare la riunione. L'audio è conservato: puoi riprovare.", "retryable": true}
	if _, derr := p.DB.Exec(ctx, `WITH u AS (UPDATE meetings SET status='failed', progress=NULL, error=$2, updated_at=now() WHERE id=$1) SELECT pg_notify('meeting', $1)`, id, body); derr != nil {
		return derr
	}
	if p.OnReady != nil {
		p.OnReady(ctx, id, "failed")
	}
	return err
}

func (p *Pipeline) process(ctx context.Context, id string, summaryOnly bool) error {
	r, err := p.read(ctx, id)
	if err != nil {
		return err
	}
	if r.status != "processing" {
		return nil
	}
	if r.tr == nil || !summaryOnly && r.source != "local" {
		if err := p.transcript(ctx, r); err != nil {
			return err
		}
	}
	p.progress(ctx, id, "summarizing", 70)
	var client llm.Client
	if p.LLM != nil {
		if client, err = p.LLM(ctx, r.user); err != nil {
			return err
		}
	}
	tpl, err := p.Template(ctx, r.user, r.template)
	if err != nil {
		return err
	}
	in := summary.Input{
		MeetingID: id, Title: r.title, StartedAt: r.started, Transcript: *r.tr, Participants: r.participants, Me: &r.me,
		Notes: r.notes, Template: tpl, Language: r.summaryLanguage,
		Progress: func(f float64) { p.progress(ctx, id, "summarizing", 70+int(25*f)) },
	}
	res, err := summary.Write(ctx, client, in)
	if errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrTruncated) || errors.Is(err, llm.ErrBadOutput) {
		// The transcript is good; an extractive summary beats a failed meeting.
		slog.Warn("model gave no usable summary", "meeting", id, "err", err)
		res, err = summary.Write(ctx, nil, in)
	}
	if err != nil {
		return err
	}
	for label, who := range res.Speakers {
		if _, ok := r.speakers[label]; !ok {
			for i := range r.tr.Segments {
				if s := &r.tr.Segments[i].Speaker; s.Label == label && s.Participant == nil {
					s.Participant = &who
				}
			}
		}
	}
	res.Summary.MeetingID = id
	lang := res.Summary.Language
	if r.tr.Language != "" {
		lang = r.tr.Language
	}
	// The title people chose stays, in the summary too; an automatic one is replaced.
	const title = `CASE WHEN title ~ '^(Riunione|Meeting|Call) (del|of|on) ' AND $5::text <> '' THEN $5::text ELSE title END`
	tag, err := p.DB.Exec(ctx, `UPDATE meetings SET status='ready', progress=NULL, error=NULL, transcript=$3, language=$4, updated_at=now(),
		title = `+title+`, summary = jsonb_set($2::jsonb, '{title}', to_jsonb(`+title+`)) WHERE id=$1 AND status='processing'`,
		id, res.Summary, r.tr, lang, res.Summary.Title)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if _, err := p.DB.Exec(ctx, `SELECT pg_notify('meeting', $1)`, id); err != nil {
		return err
	}
	if _, err := p.DB.Exec(ctx, `DELETE FROM tracks WHERE meeting_id=$1`, id); err != nil {
		return err
	}
	if r.keepDays == 0 {
		if err := p.DeleteAudio(ctx, id); err != nil {
			slog.Error("delete audio", "meeting", id, "err", err) // the sweep tries again
		}
	}
	if err := p.DB.Enqueue(ctx, p.DB, "index", "meeting/"+id, 0); err != nil {
		return err
	}
	if p.OnReady != nil {
		p.OnReady(ctx, id, "ready")
	}
	return nil
}

// Template finds a built-in or custom template usable by the user.
func (p *Pipeline) Template(ctx context.Context, user, id string) (summary.Template, error) {
	var t summary.Template
	err := p.DB.QueryRow(ctx, `SELECT t.body FROM templates t JOIN users u ON u.id=$1 WHERE t.id=$2 AND (t.user_id=$1 OR t.workspace_id=u.workspace_id)`, user, id).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return summary.Find(id), nil
	}
	t.ID = id
	return t, err
}

func (p *Pipeline) transcript(ctx context.Context, r *record) error {
	p.progress(ctx, r.id, "transcribing", 5)
	heard := map[string][]stt.Segment{}
	for i, track := range []string{"system", "mic"} {
		err := p.transcribe(ctx, r.id, track, true, func(ms int64) {
			if r.duration > 0 {
				p.progress(ctx, r.id, "transcribing", 5+25*i+int(25*min(ms, r.duration)/r.duration))
			}
		})
		if err != nil {
			return err
		}
		if heard[track], err = p.Heard(ctx, r.id, track); err != nil {
			return err
		}
	}
	inPerson := r.platform == "in_person" || r.source == "import"
	voiceTrack := "system" // imported files are on it too
	if r.platform == "in_person" {
		voiceTrack = "mic"
	}
	p.progress(ctx, r.id, "transcribing", 55)
	in := transcript.Input{Mic: heard["mic"], System: heard["system"], InPerson: inPerson}
	voices := map[string][]float32{}
	if p.Diarizer != nil && len(heard[voiceTrack]) > 0 {
		tl, err := p.timeline(ctx, r.id, voiceTrack)
		if err != nil {
			return err
		}
		turns, err := p.Diarizer.Diarize(ctx, tl.PCM, 0)
		if err != nil {
			return fmt.Errorf("diarize: %w", err)
		}
		turns = transcript.Clean(turns)
		if r.voiceprints && p.Voice != nil {
			voices = process.Voices(p.Voice, tl.PCM, turns)
		}
		for i := range turns {
			turns[i].StartMs, turns[i].EndMs = tl.Real(turns[i].StartMs), tl.Real(turns[i].EndMs)
		}
		if voiceTrack == "mic" {
			in.MicTurns = turns
		} else {
			in.SystemTurns = turns
		}
	}
	t := process.Finish(in, r.hint)
	t.MeetingID, r.tr = r.id, &t
	rows, err := p.DB.Query(ctx, `SELECT d.word, d.replaces FROM dictionary d JOIN users u ON u.id=$1 WHERE d.user_id=$1 OR d.workspace_id=u.workspace_id`, r.user)
	if err != nil {
		return err
	}
	words, err := pgx.CollectRows(rows, pgx.RowToStructByPos[process.Entry])
	if err != nil {
		return err
	}
	process.Correct(words, t.Segments)
	who := process.Who{Participants: r.participants, Me: r.me, InPerson: inPerson, Fixed: r.speakers, Voices: voices}
	if len(voices) > 0 {
		if rows, err = p.DB.Query(ctx, `SELECT name, email, embedding FROM voiceprints WHERE user_id=$1`, r.user); err != nil {
			return err
		}
		if who.Known, err = pgx.CollectRows(rows, pgx.RowToStructByPos[process.Voice]); err != nil {
			return err
		}
	}
	process.Identify(t.Segments, who)
	_, err = p.DB.Exec(ctx, `UPDATE meetings SET transcript=$2, voices=$3 WHERE id=$1`, r.id, r.tr, voices)
	return err
}

func (p *Pipeline) timeline(ctx context.Context, id, track string) (process.Timeline, error) {
	var t process.Timeline
	next, pos := 0, int64(0)
	for {
		r, n, more, err := p.load(ctx, id, track, next, pos)
		if err != nil {
			return t, err
		}
		if len(r.PCM) > 0 {
			t.Add(r)
		}
		if !more {
			return t, nil
		}
		next = n
	}
}
