package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/transcript"
	"github.com/ddecaro11/botless/core/wav"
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
	tag, err := p.DB.Exec(ctx, `UPDATE meetings SET status='ready', progress=NULL, error=NULL, summary=$2, transcript=$3, language=$4, updated_at=now(),
		title = CASE WHEN title ~ '^(Riunione|Meeting|Call) (del|of|on) ' AND $5 <> '' THEN $5 ELSE title END WHERE id=$1 AND status='processing'`,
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
	voiceTrack := "system"
	if inPerson {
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
		turns, err := p.Diarizer.Diarize(ctx, tl.pcm, 0)
		if err != nil {
			return fmt.Errorf("diarize: %w", err)
		}
		turns = transcript.Clean(turns)
		if r.voiceprints && p.Voice != nil {
			voices = p.voices(tl.pcm, turns)
		}
		for i := range turns {
			turns[i].StartMs, turns[i].EndMs = tl.real(turns[i].StartMs), tl.real(turns[i].EndMs)
		}
		if inPerson {
			in.MicTurns = turns
		} else {
			in.SystemTurns = turns
		}
	}
	segs := transcript.Build(in)
	if err := p.correct(ctx, r.user, segs); err != nil {
		return err
	}
	r.tr = &meeting.Transcript{MeetingID: r.id, Segments: segs, Language: transcript.Language(in.Mic, in.System)}
	if r.tr.Segments == nil {
		r.tr.Segments = []meeting.Segment{}
	}
	if r.tr.Language == "" {
		r.tr.Language = transcript.Guess(segs)
	}
	if r.tr.Language == "" && r.hint != "auto" {
		r.tr.Language = r.hint
	}
	if err := p.identify(ctx, r, voices); err != nil {
		return err
	}
	_, err := p.DB.Exec(ctx, `UPDATE meetings SET transcript=$2, voices=$3 WHERE id=$1`, r.id, r.tr, voices)
	return err
}

// timeline is a whole track without its pauses, with the way back to real time.
type timeline struct {
	pcm    []int16
	pieces []piece
}

type piece struct{ atMs, startMs int64 }

func (t timeline) real(ms int64) int64 {
	i := sort.Search(len(t.pieces), func(i int) bool { return t.pieces[i].atMs > ms }) - 1
	if i < 0 {
		return ms
	}
	return t.pieces[i].startMs + ms - t.pieces[i].atMs
}

func (p *Pipeline) timeline(ctx context.Context, id, track string) (timeline, error) {
	var t timeline
	next, pos := 0, int64(0)
	for {
		r, n, more, err := p.load(ctx, id, track, next, pos)
		if err != nil {
			return t, err
		}
		if len(r.pcm) > 0 {
			t.pieces = append(t.pieces, piece{wav.Ms(len(t.pcm)), r.startMs})
			t.pcm = append(t.pcm, r.pcm...)
		}
		if !more {
			return t, nil
		}
		next = n
	}
}

// voices computes a voiceprint per speaker from up to 20 s of their longest turns.
func (p *Pipeline) voices(pcm []int16, turns []stt.Turn) map[string][]float32 {
	by := map[int][]stt.Turn{}
	for _, t := range turns {
		by[t.Speaker] = append(by[t.Speaker], t)
	}
	out := map[string][]float32{}
	for s, ts := range by {
		sort.Slice(ts, func(i, j int) bool { return ts[i].EndMs-ts[i].StartMs > ts[j].EndMs-ts[j].StartMs })
		var clip []int16
		for _, t := range ts {
			a, b := wav.Samples(t.StartMs), min(wav.Samples(t.EndMs), len(pcm))
			if a < b {
				clip = append(clip, pcm[a:b]...)
			}
			if len(clip) > 20*wav.Rate {
				break
			}
		}
		if len(clip) < 3*wav.Rate {
			continue
		}
		if v, err := p.Voice.Embed(clip); err == nil {
			out[fmt.Sprintf("speaker_%d", s+1)] = v
		}
	}
	return out
}

// Cosine similarity.
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return ab / math.Sqrt(aa*bb)
}

// identify names the speakers it is sure about: the user's corrections first,
// then voices heard in other meetings, then the only possible participant.
func (p *Pipeline) identify(ctx context.Context, r *record, voices map[string][]float32) error {
	names := map[string]meeting.Participant{}
	labels := map[string]bool{}
	for _, s := range r.tr.Segments {
		if s.Speaker.Label != "me" {
			labels[s.Speaker.Label] = true
		}
	}
	for l, who := range r.speakers {
		names[l] = who
	}
	if len(voices) > 0 {
		rows, err := p.DB.Query(ctx, `SELECT name, email, embedding FROM voiceprints WHERE user_id=$1`, r.user)
		if err != nil {
			return err
		}
		type known struct {
			Name, Email string
			Vec         []float32
		}
		all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[known])
		if err != nil {
			return err
		}
		invited := map[string]bool{}
		for _, x := range r.participants {
			invited[strings.ToLower(x.Email)] = true
			invited[strings.ToLower(x.Name)] = true
		}
		taken := map[string]bool{}
		for label, v := range voices {
			if _, ok := names[label]; ok {
				continue
			}
			best, second, who := 0.0, 0.0, known{}
			for _, k := range all {
				// With a guest list, only the guests are candidates.
				if len(r.participants) > 0 && !invited[strings.ToLower(k.Email)] && !invited[strings.ToLower(k.Name)] {
					continue
				}
				if c := Cosine(v, k.Vec); c > best {
					best, second, who = c, best, k
				} else if c > second {
					second = c
				}
			}
			if best >= 0.6 && best-second >= 0.03 && !taken[who.Name] {
				taken[who.Name] = true
				names[label] = meeting.Participant{Name: who.Name, Email: who.Email}
			}
		}
	}
	var others []meeting.Participant
	for _, x := range r.participants {
		if !strings.EqualFold(x.Email, r.me.Email) || x.Email == "" {
			others = append(others, x)
		}
	}
	if len(others) == 1 && len(labels) == 1 && r.platform != "in_person" && r.source != "import" {
		for l := range labels {
			if _, ok := names[l]; !ok {
				names[l] = others[0]
			}
		}
	}
	for i := range r.tr.Segments {
		s := &r.tr.Segments[i].Speaker
		if who, ok := names[s.Label]; ok {
			s.Participant = &who
		}
	}
	return nil
}

// correct applies the spellings of the user's dictionary.
func (p *Pipeline) correct(ctx context.Context, user string, segs []meeting.Segment) error {
	rows, err := p.DB.Query(ctx, `SELECT d.word, d.replaces FROM dictionary d JOIN users u ON u.id=$1 WHERE d.user_id=$1 OR d.workspace_id=u.workspace_id`, user)
	if err != nil {
		return err
	}
	type entry struct {
		Word     string
		Replaces []string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
	if err != nil {
		return err
	}
	for _, e := range list {
		wrong := []string{regexp.QuoteMeta(e.Word)}
		for _, w := range e.Replaces {
			if w = strings.TrimSpace(w); w != "" {
				wrong = append(wrong, regexp.QuoteMeta(w))
			}
		}
		re, err := regexp.Compile(`(?i)(^|[^\p{L}\p{N}])(` + strings.Join(wrong, "|") + `)($|[^\p{L}\p{N}])`)
		if err != nil {
			continue
		}
		for i := range segs {
			segs[i].Text = re.ReplaceAllString(segs[i].Text, "${1}"+strings.ReplaceAll(e.Word, "$", "$$")+"${3}")
		}
	}
	return nil
}
