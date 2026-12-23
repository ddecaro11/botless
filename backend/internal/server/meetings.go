package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ddecaro11/botless/backend/internal/pipeline"
	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/transcript"
	"github.com/ddecaro11/botless/core/wav"
)

const (
	chunkSeconds  = 30
	liveSeconds   = 10
	maxChunkBytes = 5 << 20
)

func jsonOf(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (s *Server) meetingRoutes() {
	s.api("GET /v1/me", s.me)
	s.api("PATCH /v1/me", s.updateMe)
	s.api("POST /v1/meetings", s.createMeeting)
	s.api("GET /v1/meetings", s.listMeetings)
	s.api("GET /v1/meetings/{id}", s.getMeeting)
	s.api("PATCH /v1/meetings/{id}", s.updateMeeting)
	s.api("DELETE /v1/meetings/{id}", s.deleteMeeting)
	s.api("PUT /v1/meetings/{id}/tracks/{track}/chunks/{seq}", s.putChunk)
	s.api("DELETE /v1/meetings/{id}/tracks/{track}/chunks", s.forgetFrom)
	s.api("POST /v1/meetings/{id}/redact", s.redact)
	s.api("POST /v1/meetings/{id}/finalize", s.finalize)
	s.api("POST /v1/meetings/{id}/retry", s.retry)
	s.api("GET /v1/meetings/{id}/summary", s.getSummary)
	s.api("PUT /v1/meetings/{id}/summary", s.putSummary)
	s.api("POST /v1/meetings/{id}/summary", s.rewriteSummary)
	s.api("GET /v1/meetings/{id}/transcript", s.getTranscript)
	s.api("PUT /v1/meetings/{id}/speakers/{label}", s.nameSpeaker)
	s.api("GET /v1/meetings/{id}/events", s.events)
	s.api("GET /v1/meetings/{id}/live", func(w http.ResponseWriter, r *http.Request, u *User) error {
		m, err := s.meeting(r.Context(), u, r.PathValue("id"))
		if err != nil {
			return err
		}
		segs, err := s.live(r.Context(), m)
		if err == nil {
			reply(w, 200, map[string]any{"meeting_id": m.ID, "segments": segs})
		}
		return err
	})
}

func (s *Server) usedMinutes(ctx context.Context, user string) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT (coalesce(sum(duration_ms), 0) / 60000)::int FROM meetings WHERE user_id=$1 AND source <> 'local' AND started_at >= date_trunc('month', now())`, user).Scan(&n)
	return n, err
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, u *User) error {
	used, err := s.usedMinutes(r.Context(), u.ID)
	if err != nil {
		return err
	}
	p := s.Plans[u.Plan]
	out := map[string]any{
		"id": u.ID, "email": u.Email, "name": u.Name, "plan": u.Plan, "settings": u.Settings, "policy": u.Policy,
		"limits": map[string]int{"monthly_minutes": p.MonthlyMinutes, "used_minutes": used, "max_meeting_minutes": p.MaxMeetingMinutes},
	}
	if u.Workspace != nil {
		var name string
		if err := s.DB.QueryRow(r.Context(), `SELECT name FROM workspaces WHERE id=$1`, *u.Workspace).Scan(&name); err != nil {
			return err
		}
		out["workspace"] = map[string]string{"id": *u.Workspace, "name": name, "role": u.Role}
	}
	reply(w, 200, out)
	return nil
}

func (s *Server) updateMe(w http.ResponseWriter, r *http.Request, u *User) error {
	in := struct {
		Name     *string  `json:"name"`
		Settings Settings `json:"settings"`
	}{Settings: u.Settings}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Name != nil {
		if u.Name = strings.TrimSpace(*in.Name); len(u.Name) > 200 {
			return invalid("Nome troppo lungo.")
		}
	}
	if in.Settings.KeepAudioDays < 0 || in.Settings.KeepAudioDays > 3650 {
		return invalid("I giorni di conservazione dell'audio vanno da 0 a 3650.")
	}
	if u.Policy.DisableVoices {
		in.Settings.Voiceprints = false
	}
	if !in.Settings.Voiceprints && u.Settings.Voiceprints {
		// Turning voice recognition off erases the biometric data.
		if _, err := s.DB.Exec(r.Context(), `WITH a AS (DELETE FROM voiceprints WHERE user_id=$1) UPDATE meetings SET voices='{}' WHERE user_id=$1`, u.ID); err != nil {
			return err
		}
	}
	u.Settings = in.Settings
	if _, err := s.DB.Exec(r.Context(), `UPDATE users SET name=$2, settings=$3 WHERE id=$1`, u.ID, u.Name, u.Settings); err != nil {
		return err
	}
	return s.me(w, r, u)
}

// Meeting row with the caller's rights on it.
type Meeting struct {
	ID, Owner, ClientID, Title, Status, Platform, Source, Language, Template string
	StartedAt                                                                time.Time
	EndedAt                                                                  *time.Time
	DurationMs                                                               int64
	Participants                                                             []meeting.Participant
	Notes                                                                    []meeting.Note
	Progress, Error                                                          json.RawMessage
	Folder                                                                   *string
	CanEdit                                                                  bool
	// Transcript is false for people who were given only the summary.
	Transcript bool
}

const meetingColumns = `m.id, m.user_id, m.client_meeting_id, m.title, m.status, m.platform, m.source, m.language, m.template, m.started_at, m.ended_at, m.duration_ms,
	m.participants, m.notes, coalesce(m.progress, 'null'), coalesce(m.error, 'null'), m.folder_id,
	(m.user_id = $1 OR coalesce(f.team_can_edit, false) OR coalesce(sh.editor, false)), (m.user_id = $1 OR f.id IS NOT NULL OR coalesce(sh.transcript, false))`

// visible joins what decides who sees a meeting: its owner, the team when it
// is in a shared folder, and the people or domains it was shared with. $1 is
// the user, $2 the workspace.
const visible = ` FROM meetings m LEFT JOIN folders f ON f.id = m.folder_id AND f.workspace_id IS NOT NULL AND f.workspace_id = $2
	LEFT JOIN LATERAL (SELECT bool_or(s.role = 'editor') AS editor, bool_or(s.include_transcript) AS transcript FROM shares s JOIN users me ON me.id = $1
		WHERE s.meeting_id = m.id AND (s.expires_at IS NULL OR s.expires_at > now())
		AND (s.kind = 'invite' AND s.target = lower(me.email) OR s.kind = 'domain' AND s.target = split_part(lower(me.email), '@', 2))) sh ON true
	WHERE (m.user_id = $1 OR f.id IS NOT NULL OR sh.editor IS NOT NULL)`

func scanMeeting(row pgx.CollectableRow) (*Meeting, error) {
	m := &Meeting{}
	err := row.Scan(&m.ID, &m.Owner, &m.ClientID, &m.Title, &m.Status, &m.Platform, &m.Source, &m.Language, &m.Template, &m.StartedAt, &m.EndedAt, &m.DurationMs,
		&m.Participants, &m.Notes, &m.Progress, &m.Error, &m.Folder, &m.CanEdit, &m.Transcript)
	return m, err
}

func (s *Server) meeting(ctx context.Context, u *User, id string) (*Meeting, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+meetingColumns+visible+` AND m.id=$3`, u.ID, u.Workspace, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectExactlyOneRow(rows, scanMeeting)
}

// own is meeting for changes: only people who may edit get through.
func (s *Server) own(ctx context.Context, u *User, id string) (*Meeting, error) {
	m, err := s.meeting(ctx, u, id)
	if err == nil && !m.CanEdit {
		return nil, errForbidden
	}
	return m, err
}

func (m *Meeting) view() map[string]any {
	v := map[string]any{
		"id": m.ID, "client_meeting_id": m.ClientID, "title": m.Title, "status": m.Status, "platform": m.Platform, "source": m.Source, "template": m.Template,
		"started_at": m.StartedAt.UTC(), "duration_ms": m.DurationMs, "participants": m.Participants, "notes": m.Notes, "can_edit": m.CanEdit, "can_read_transcript": m.Transcript,
	}
	if !m.Transcript {
		delete(v, "notes")
	}
	if m.EndedAt != nil {
		v["ended_at"] = m.EndedAt.UTC()
	}
	if m.Language != "" {
		v["language"] = m.Language
	}
	if m.Folder != nil {
		v["folder_id"] = *m.Folder
	}
	if string(m.Progress) != "null" {
		v["progress"] = m.Progress
	}
	if string(m.Error) != "null" {
		v["error"] = m.Error
	}
	return v
}

var platforms = []string{"zoom", "google_meet", "teams", "webex", "slack", "in_person", "other"}

func (s *Server) createMeeting(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		ClientID     string                `json:"client_meeting_id"`
		Title        string                `json:"title"`
		StartedAt    time.Time             `json:"started_at"`
		Platform     string                `json:"platform"`
		Detection    string                `json:"detection"`
		Language     string                `json:"language_hint"`
		Template     string                `json:"template"`
		Event        string                `json:"calendar_event_id"`
		Participants []meeting.Participant `json:"participants"`
		Live         bool                  `json:"live"`
		Audio        *struct {
			Codec      string   `json:"codec"`
			Container  string   `json:"container"`
			SampleRate int      `json:"sample_rate"`
			Channels   int      `json:"channels"`
			Tracks     []string `json:"tracks"`
		} `json:"audio"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Title = strings.TrimSpace(in.Title); in.Title == "" || in.ClientID == "" || len(in.ClientID) > 100 || in.StartedAt.IsZero() || len(in.Title) > 500 || len(in.Participants) > 500 {
		return invalid("Servono client_meeting_id, title e started_at.")
	}
	if !slices.Contains(platforms, in.Platform) {
		return invalid("Piattaforma sconosciuta.")
	}
	if a := in.Audio; a == nil || a.Codec != "pcm_s16le" || a.Container != "wav" || a.SampleRate != wav.Rate || a.Channels != 1 {
		return &Error{422, "unsupported_audio_format", "Formato audio non supportato: serve WAV PCM 16 bit, 16 kHz, mono.", false, nil}
	}
	if in.Detection != "auto" {
		in.Detection = "manual"
	}
	if in.Language == "" {
		in.Language = "auto"
	}
	if in.Template == "" {
		in.Template = u.Settings.Template
	}
	if in.Participants == nil {
		in.Participants = []meeting.Participant{}
	}
	upload := map[string]int{"chunk_seconds": chunkSeconds, "max_chunk_bytes": maxChunkBytes}
	if in.Live {
		upload["chunk_seconds"] = liveSeconds
	}
	existing := func() (bool, error) {
		var id string
		err := s.DB.QueryRow(r.Context(), `SELECT id FROM meetings WHERE user_id=$1 AND client_meeting_id=$2`, u.ID, in.ClientID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		m, err := s.meeting(r.Context(), u, id)
		if err != nil {
			return false, err
		}
		v := m.view()
		v["upload"] = upload
		reply(w, 200, v)
		return true, nil
	}
	if done, err := existing(); done || err != nil {
		return err
	}
	if err := s.policyAllows(u, in.Participants, "cloud"); err != nil {
		return err
	}
	if p := s.Plans[u.Plan]; p.MonthlyMinutes > 0 {
		used, err := s.usedMinutes(r.Context(), u.ID)
		if err != nil {
			return err
		}
		if used >= p.MonthlyMinutes {
			return &Error{402, "quota_exceeded", fmt.Sprintf("Hai usato i %d minuti mensili del tuo piano.", p.MonthlyMinutes), false, nil}
		}
	}
	id := store.NewID("mtg")
	tag, err := s.DB.Exec(r.Context(), `INSERT INTO meetings (id, user_id, client_meeting_id, title, status, platform, detection, language_hint, template, calendar_event_id, participants, started_at)
		VALUES ($1,$2,$3,$4,'recording',$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
		id, u.ID, in.ClientID, in.Title, in.Platform, in.Detection, in.Language, in.Template, in.Event, in.Participants, in.StartedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 { // the same request arrived twice at once
		_, err := existing()
		return err
	}
	m, err := s.meeting(r.Context(), u, id)
	if err != nil {
		return err
	}
	v := m.view()
	v["upload"] = upload
	reply(w, 201, v)
	return nil
}

// policyAllows enforces the company's rules on where and with whom to record.
func (s *Server) policyAllows(u *User, people []meeting.Participant, where string) error {
	if u.Policy.Processing != "" && u.Policy.Processing != where {
		if where == "cloud" {
			return &Error{403, "policy_violation", "La tua azienda permette solo l'elaborazione sul dispositivo.", false, nil}
		}
		return &Error{403, "policy_violation", "La tua azienda permette solo l'elaborazione nel cloud.", false, nil}
	}
	if u.Policy.BlockExternal {
		inside := append([]string{domainOf(u.Email)}, u.Policy.InternalDomains...)
		for _, p := range people {
			if p.Email != "" && !slices.Contains(inside, domainOf(p.Email)) {
				return &Error{403, "policy_violation", "La tua azienda non permette di registrare riunioni con partecipanti esterni.", false, nil}
			}
		}
	}
	return nil
}

func (s *Server) listMeetings(w http.ResponseWriter, r *http.Request, u *User) error {
	q := r.URL.Query()
	limit := 20
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 {
			return invalid("limit non valido.")
		}
		limit = min(n, 100)
	}
	args := []any{u.ID, u.Workspace, limit + 1}
	where := ""
	add := func(cond string, v ...any) {
		for _, x := range v {
			args = append(args, x)
			cond = strings.Replace(cond, "?", "$"+strconv.Itoa(len(args)), 1)
		}
		where += " AND " + cond
	}
	if c := q.Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		at, id, ok := strings.Cut(string(b), "|")
		t, terr := time.Parse(time.RFC3339Nano, at)
		if err != nil || !ok || terr != nil {
			return invalid("cursor non valido.")
		}
		add("(m.started_at, m.id) < (?, ?)", t, id)
	}
	if f := q.Get("folder_id"); f != "" {
		add("m.folder_id = ?", f)
	} else if q.Get("shared") == "" {
		add("m.user_id = ?", u.ID)
	}
	if e := q.Get("participant"); e != "" {
		add("m.participants @> ?::jsonb", string(jsonOf([]map[string]string{{"email": e}})))
	}
	if x := q.Get("status"); x != "" {
		add("m.status = ?", x)
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+meetingColumns+visible+where+` ORDER BY m.started_at DESC, m.id DESC LIMIT $3`, args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, scanMeeting)
	if err != nil {
		return err
	}
	out := map[string]any{}
	if len(list) > limit {
		list = list[:limit]
		l := list[limit-1]
		out["next_cursor"] = base64.RawURLEncoding.EncodeToString([]byte(l.StartedAt.UTC().Format(time.RFC3339Nano) + "|" + l.ID))
	}
	items := []any{}
	for _, m := range list {
		items = append(items, m.view())
	}
	out["items"] = items
	reply(w, 200, out)
	return nil
}

func (s *Server) getMeeting(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	reply(w, 200, m.view())
	return nil
}

func (s *Server) updateMeeting(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	var in struct {
		Title        *string                `json:"title"`
		Folder       *string                `json:"folder_id"`
		Notes        *[]meeting.Note        `json:"notes"`
		Participants *[]meeting.Participant `json:"participants"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Title != nil {
		if m.Title = strings.TrimSpace(*in.Title); m.Title == "" || len(m.Title) > 500 {
			return invalid("Titolo non valido.")
		}
	}
	if in.Notes != nil {
		m.Notes = *in.Notes
	}
	if in.Participants != nil {
		m.Participants = *in.Participants
	}
	if in.Folder != nil {
		if m.Folder = in.Folder; *in.Folder == "" {
			m.Folder = nil
		} else if _, err := s.folder(r.Context(), u, *in.Folder, true); err != nil {
			return err
		}
		if m.Owner != u.ID {
			return errForbidden // only the owner decides who sees a meeting
		}
	}
	if m.Notes == nil {
		m.Notes = []meeting.Note{}
	}
	if m.Participants == nil {
		m.Participants = []meeting.Participant{}
	}
	if _, err := s.DB.Exec(r.Context(), `UPDATE meetings SET title=$2, folder_id=$3, notes=$4, participants=$5, updated_at=now(),
		summary = CASE WHEN summary IS NULL THEN NULL ELSE jsonb_set(summary, '{title}', to_jsonb($2::text)) END WHERE id=$1`, m.ID, m.Title, m.Folder, m.Notes, m.Participants); err != nil {
		return err
	}
	if err := s.DB.Enqueue(r.Context(), s.DB, "index", "meeting/"+m.ID, 2*time.Second); err != nil {
		return err
	}
	reply(w, 200, m.view())
	return nil
}

func (s *Server) deleteMeeting(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if m.Owner != u.ID {
		return errForbidden
	}
	if err := s.Pipe.DeleteMeeting(r.Context(), m.ID); err != nil {
		return err
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "meeting.delete", m.ID, clientIP(r))
	s.notify(r.Context(), u.ID, "meeting.deleted", m.ID)
	w.WriteHeader(204)
	return nil
}

func (s *Server) putChunk(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx, id, track := r.Context(), r.PathValue("id"), r.PathValue("track")
	seq, err := strconv.Atoi(r.PathValue("seq"))
	start, err1 := strconv.ParseInt(r.Header.Get("X-Chunk-Start-Ms"), 10, 64)
	dur, err2 := strconv.ParseInt(r.Header.Get("X-Chunk-Duration-Ms"), 10, 64)
	sum := strings.ToLower(r.Header.Get("X-Content-SHA256"))
	if err != nil || err1 != nil || err2 != nil || seq < 0 || start < 0 || dur < 0 || len(sum) != 64 || (track != "mic" && track != "system") {
		return &Error{400, "invalid_request", "Blocco non valido: controlla traccia, numero e header.", false, nil}
	}
	m, err := s.meeting(ctx, u, id)
	if err != nil {
		return err
	}
	if m.Owner != u.ID {
		return errNotFound
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxChunkBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return &Error{413, "chunk_too_large", "Blocco audio troppo grande.", false, nil}
	}
	if err != nil {
		return &Error{400, "checksum_mismatch", "Trasferimento interrotto.", true, nil}
	}
	h := sha256.Sum256(body)
	if hex.EncodeToString(h[:]) != sum {
		return &Error{400, "checksum_mismatch", "Il blocco è arrivato danneggiato.", true, nil}
	}
	done := func(status int, dup bool) error {
		reply(w, status, map[string]any{"track": track, "seq": seq, "duplicate": dup})
		return nil
	}
	check := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) (bool, error) {
		var have string
		err := q.QueryRow(ctx, `SELECT sha256 FROM chunks WHERE meeting_id=$1 AND track=$2 AND seq=$3`, id, track, seq).Scan(&have)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err == nil && have != sum {
			err = &Error{409, "chunk_conflict", "Questo blocco è già stato ricevuto con un contenuto diverso.", false, nil}
		}
		return true, err
	}
	if have, err := check(s.DB); err != nil {
		return err
	} else if have {
		return done(200, true)
	}
	pcm, err := wav.Decode(body)
	if err != nil {
		return &Error{415, "unsupported_audio_format", "Serve un WAV a 16 kHz, mono, 16 bit.", false, nil}
	}
	key := fmt.Sprintf("audio/%s/%s-%06d-%s", id, track, seq, store.NewID("b"))
	var dup bool
	put := false
	err = pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		var status string
		var red []pipeline.Range
		// The lock orders this against finalize and redact.
		if err := tx.QueryRow(ctx, `SELECT status, redactions FROM meetings WHERE id=$1 FOR UPDATE`, id).Scan(&status, &red); err != nil {
			return err
		}
		var err error
		if dup, err = check(tx); dup || err != nil {
			return err
		}
		if status != "recording" {
			return &Error{409, "meeting_not_recording", "La riunione è già stata chiusa.", false, nil}
		}
		if pipeline.Silence(pcm, start, red) {
			body = wav.Encode(pcm)
		}
		if err := s.DB.Blobs.Put(ctx, key, body); err != nil {
			return err
		}
		put = true
		if _, err := tx.Exec(ctx, `INSERT INTO chunks (meeting_id, track, seq, start_ms, duration_ms, sha256, blob_key) VALUES ($1,$2,$3,$4,$5,$6,$7)`, id, track, seq, start, dur, sum, key); err != nil {
			return err
		}
		return s.DB.Enqueue(ctx, tx, "asr", id+"/"+track, 0)
	})
	if err != nil {
		if put {
			_ = s.DB.Blobs.Delete(context.WithoutCancel(ctx), key)
		}
		return err
	}
	if dup {
		return done(200, true)
	}
	return done(201, false)
}

// forgetFrom deletes everything recorded from a moment on, on one track.
func (s *Server) forgetFrom(w http.ResponseWriter, r *http.Request, u *User) error {
	from, err := strconv.ParseInt(r.URL.Query().Get("from_ms"), 10, 64)
	if err != nil || from < 0 {
		return invalid("from_ms non valido.")
	}
	var end int64
	if err := s.DB.QueryRow(r.Context(), `SELECT coalesce(max(start_ms + duration_ms), 0) FROM chunks WHERE meeting_id=$1`, r.PathValue("id")).Scan(&end); err != nil {
		return err
	}
	if err := s.erase(r.Context(), u, r.PathValue("id"), pipeline.Range{From: from, To: max(end, from)}); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

// redact forgets a span of the meeting: audio already here, audio that still
// has to arrive, and words already recognized.
func (s *Server) redact(w http.ResponseWriter, r *http.Request, u *User) error {
	var in pipeline.Range
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.From < 0 || in.To <= in.From {
		return invalid("Intervallo non valido.")
	}
	if err := s.erase(r.Context(), u, r.PathValue("id"), in); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) erase(ctx context.Context, u *User, id string, in pipeline.Range) error {
	m, err := s.own(ctx, u, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		var status string
		var tr *meeting.Transcript
		if err := tx.QueryRow(ctx, `UPDATE meetings SET redactions = redactions || $2::jsonb, updated_at=now() WHERE id=$1 RETURNING status, transcript`, m.ID, []pipeline.Range{in}).Scan(&status, &tr); err != nil {
			return err
		}
		if status == "processing" {
			return &Error{409, "not_ready", "La riunione è in elaborazione: riprova tra poco.", true, nil}
		}
		rows, err := tx.Query(ctx, `SELECT start_ms, blob_key FROM chunks WHERE meeting_id=$1 AND blob_key <> '' AND start_ms < $3 AND start_ms + duration_ms > $2`, m.ID, in.From, in.To)
		if err != nil {
			return err
		}
		type hit struct {
			Start int64
			Key   string
		}
		hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hit])
		if err != nil {
			return err
		}
		for _, h := range hits {
			b, err := s.DB.Blobs.Get(ctx, h.Key)
			if err != nil {
				return err
			}
			pcm, err := wav.Decode(b)
			if err != nil {
				return err
			}
			if pipeline.Silence(pcm, h.Start, []pipeline.Range{in}) {
				if err := s.DB.Blobs.Put(ctx, h.Key, wav.Encode(pcm)); err != nil {
					return err
				}
			}
		}
		for _, track := range []string{"mic", "system"} {
			segs, err := s.Pipe.Heard(ctx, m.ID, track)
			if err != nil {
				return err
			}
			if len(segs) == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE tracks SET segments=$3 WHERE meeting_id=$1 AND track=$2`, m.ID, track, pipeline.Forget(segs, []pipeline.Range{in})); err != nil {
				return err
			}
		}
		if tr != nil {
			segs := []meeting.Segment{}
			for _, x := range tr.Segments {
				if x.EndMs <= in.From || x.StartMs >= in.To {
					segs = append(segs, x)
				}
			}
			tr.Segments = segs
			// The summary may quote what was removed: write it again.
			if _, err := tx.Exec(ctx, `UPDATE meetings SET transcript=$2, status='processing', progress='{"stage":"summarizing","percent":0}' WHERE id=$1`, m.ID, tr); err != nil {
				return err
			}
			if err := s.DB.Enqueue(ctx, tx, "process", m.ID+"/summary", 0); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `SELECT pg_notify('meeting', $1)`, m.ID)
		return err
	})
}

func (s *Server) finalize(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		EndedAt    time.Time      `json:"ended_at"`
		DurationMs int64          `json:"duration_ms"`
		LastSeq    map[string]int `json:"last_seq"`
		Notes      []meeting.Note `json:"notes"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.DurationMs < 0 || in.LastSeq == nil {
		return invalid("Servono duration_ms e last_seq.")
	}
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if in.Notes == nil {
		in.Notes = []meeting.Note{}
	}
	already := false
	err = pgx.BeginFunc(r.Context(), s.DB.Pool, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(r.Context(), `SELECT status FROM meetings WHERE id=$1 FOR UPDATE`, m.ID).Scan(&status); err != nil {
			return err
		}
		if status != "recording" {
			already = true
			return nil
		}
		missing := map[string][]int{}
		for track, last := range in.LastSeq {
			if last > 100000 || track != "mic" && track != "system" {
				return invalid("last_seq non valido.")
			}
			rows, err := tx.Query(r.Context(), `SELECT g FROM generate_series(0, $3::int) g WHERE NOT EXISTS (SELECT 1 FROM chunks WHERE meeting_id=$1 AND track=$2 AND seq=g) ORDER BY g`, m.ID, track, last)
			if err != nil {
				return err
			}
			gaps, err := pgx.CollectRows(rows, pgx.RowTo[int])
			if err != nil {
				return err
			}
			if len(gaps) > 0 {
				missing[track] = gaps
			}
		}
		if len(missing) > 0 {
			return &Error{409, "missing_chunks", "Mancano alcuni blocchi audio.", false, map[string]any{"missing": missing}}
		}
		if _, err := tx.Exec(r.Context(), `UPDATE meetings SET status='processing', ended_at=$2, duration_ms=$3, notes=$4, progress='{"stage":"transcribing","percent":0}', updated_at=now() WHERE id=$1`,
			m.ID, in.EndedAt, in.DurationMs, in.Notes); err != nil {
			return err
		}
		return s.DB.Enqueue(r.Context(), tx, "process", m.ID, 0)
	})
	if err != nil {
		return err
	}
	if m, err = s.meeting(r.Context(), u, m.ID); err != nil {
		return err
	}
	status := 202
	if already {
		status = 200
	}
	reply(w, status, m.view())
	return nil
}

// reprocess puts a finished meeting back in the pipeline.
func (s *Server) reprocess(ctx context.Context, m *Meeting, key, set string, args ...any) error {
	return pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE meetings SET status='processing', error=NULL, progress='{"stage":"summarizing","percent":0}', updated_at=now()`+set+` WHERE id=$1 AND status IN ('ready','failed')`, append([]any{m.ID}, args...)...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return &Error{409, "not_ready", "La riunione è ancora in elaborazione.", true, nil}
		}
		return s.DB.Enqueue(ctx, tx, "process", key, 0)
	})
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if m.Status != "failed" {
		return &Error{409, "invalid_request", "La riunione non è in errore.", false, nil}
	}
	if err := s.reprocess(r.Context(), m, m.ID, ""); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) rewriteSummary(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	var in struct {
		Template string `json:"template"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Template == "" {
		in.Template = m.Template
	}
	if m.Source == "local" && u.Policy.Processing == "local" {
		return s.policyAllows(u, nil, "cloud")
	}
	if err := s.reprocess(r.Context(), m, m.ID+"/summary", ", template=$2", in.Template); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) content(ctx context.Context, m *Meeting) (*meeting.Summary, *meeting.Transcript, error) {
	if m.Status != "ready" {
		return nil, nil, &Error{409, "not_ready", "La riunione non è ancora pronta.", true, nil}
	}
	var sum *meeting.Summary
	var tr *meeting.Transcript
	err := s.DB.QueryRow(ctx, `SELECT summary, transcript FROM meetings WHERE id=$1`, m.ID).Scan(&sum, &tr)
	if err == nil && (sum == nil || tr == nil) {
		err = errNotFound
	}
	return sum, tr, err
}

func (s *Server) getSummary(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	sum, _, err := s.content(r.Context(), m)
	if err != nil {
		return err
	}
	reply(w, 200, sum)
	return nil
}

func (s *Server) putSummary(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	sum, _, err := s.content(r.Context(), m)
	if err != nil {
		return err
	}
	gen := sum.GeneratedAt
	if err := decode(r, sum); err != nil {
		return err
	}
	sum.MeetingID, sum.GeneratedAt = m.ID, gen
	if strings.TrimSpace(sum.Title) == "" {
		sum.Title = m.Title
	}
	if _, err := s.DB.Exec(r.Context(), `UPDATE meetings SET summary=$2, title=$3, updated_at=now() WHERE id=$1`, m.ID, sum, sum.Title); err != nil {
		return err
	}
	if err := s.DB.Enqueue(r.Context(), s.DB, "index", "meeting/"+m.ID, 2*time.Second); err != nil {
		return err
	}
	reply(w, 200, sum)
	return nil
}

func (s *Server) getTranscript(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if !m.Transcript {
		return errForbidden
	}
	_, tr, err := s.content(r.Context(), m)
	if err != nil {
		return err
	}
	text := func(kind, ext, body string) error {
		w.Header().Set("Content-Type", kind+"; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="trascrizione.`+ext+`"`)
		_, err := io.WriteString(w, body)
		return err
	}
	switch r.URL.Query().Get("format") {
	case "txt":
		return text("text/plain", "txt", transcript.Text(*tr))
	case "srt":
		return text("application/x-subrip", "srt", transcript.SRT(*tr))
	case "vtt":
		return text("text/vtt", "vtt", transcript.VTT(*tr))
	}
	reply(w, 200, tr)
	return nil
}

// live is the transcript as far as it goes, before voices are told apart.
func (s *Server) live(ctx context.Context, m *Meeting) ([]meeting.Segment, error) {
	if !m.Transcript {
		return nil, errForbidden
	}
	mic, err := s.Pipe.Heard(ctx, m.ID, "mic")
	if err != nil {
		return nil, err
	}
	sys, err := s.Pipe.Heard(ctx, m.ID, "system")
	if err != nil {
		return nil, err
	}
	out := transcript.Build(transcript.Input{Mic: mic, System: sys, InPerson: m.Platform == "in_person" || m.Source == "import"})
	if out == nil {
		out = []meeting.Segment{}
	}
	return out, nil
}

// nameSpeaker says who a voice belongs to, and remembers the voice if the
// user agreed to it.
func (s *Server) nameSpeaker(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.own(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	var who meeting.Participant
	if err := decode(r, &who); err != nil {
		return err
	}
	if !m.Transcript {
		return errForbidden
	}
	label := r.PathValue("label")
	who.Name, who.Email = strings.TrimSpace(who.Name), strings.TrimSpace(who.Email)
	if len(who.Name) > 200 || len(who.Email) > 200 {
		return invalid("Nome troppo lungo.")
	}
	_, tr, err := s.content(r.Context(), m)
	if err != nil {
		return err
	}
	found := false
	for i := range tr.Segments {
		if sp := &tr.Segments[i].Speaker; sp.Label == label {
			found = true
			sp.Participant = nil
			if who.Name != "" {
				sp.Participant = &who
			}
		}
	}
	if !found {
		return errNotFound
	}
	var voices map[string][]float32
	if err := s.DB.QueryRow(r.Context(), `UPDATE meetings SET transcript=$2, updated_at=now(), speakers = CASE WHEN $4 THEN speakers || jsonb_build_object($3::text, $5::jsonb) ELSE speakers - $3::text END
		WHERE id=$1 RETURNING voices`, m.ID, tr, label, who.Name != "", who).Scan(&voices); err != nil {
		return err
	}
	if v := voices[label]; v != nil && who.Name != "" && u.Settings.Voiceprints && !u.Policy.DisableVoices && m.Owner == u.ID {
		if err := s.learnVoice(r.Context(), u, who, v); err != nil {
			return err
		}
	}
	if err := s.DB.Enqueue(r.Context(), s.DB, "index", "meeting/"+m.ID, 2*time.Second); err != nil {
		return err
	}
	reply(w, 200, tr)
	return nil
}

func (s *Server) learnVoice(ctx context.Context, u *User, who meeting.Participant, v []float32) error {
	var id string
	var old []float32
	var n int
	err := s.DB.QueryRow(ctx, `SELECT id, embedding, samples FROM voiceprints WHERE user_id=$1 AND lower(name)=lower($2) AND lower(email)=lower($3)`, u.ID, who.Name, who.Email).Scan(&id, &old, &n)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = s.DB.Exec(ctx, `INSERT INTO voiceprints (id, user_id, name, email, embedding) VALUES ($1,$2,$3,$4,$5)`, store.NewID("voice"), u.ID, who.Name, who.Email, v)
		return err
	}
	if err != nil {
		return err
	}
	if len(old) == len(v) {
		k := float32(min(n, 10)) // recent meetings count more than a plain average
		for i := range v {
			v[i] = (old[i]*k + v[i]) / (k + 1)
		}
	}
	_, err = s.DB.Exec(ctx, `UPDATE voiceprints SET embedding=$2, samples=samples+1, updated_at=now() WHERE id=$1`, id, v)
	return err
}

func isUnique(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "23505"
}
