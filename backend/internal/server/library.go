package server

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/transcript"
)

// Note is a free text of the user, in Markdown.
type Note struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Meeting   *string   `json:"meeting_id"`
	Folder    *string   `json:"folder_id"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	CanEdit   bool      `json:"can_edit"`
}

const noteColumns = `SELECT n.id, n.title, n.body, n.meeting_id, n.folder_id, n.source, n.created_at, n.updated_at, (n.user_id=$1 OR f.team_can_edit)
	FROM notes n LEFT JOIN folders f ON f.id=n.folder_id AND f.workspace_id=$2 WHERE (n.user_id=$1 OR f.id IS NOT NULL)`

func (s *Server) note(ctx context.Context, u *User, id string, edit bool) (*Note, error) {
	rows, err := s.DB.Query(ctx, noteColumns+` AND n.id=$3`, u.ID, u.Workspace, id)
	if err != nil {
		return nil, err
	}
	n, err := pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByPos[Note])
	if err == nil && edit && !n.CanEdit {
		return nil, errForbidden
	}
	return n, err
}

// saveNote creates the note when its ID is empty.
func (s *Server) saveNote(ctx context.Context, u *User, n *Note) error {
	n.Title = strings.TrimSpace(n.Title)
	if n.Title == "" {
		n.Title = "Nota senza titolo"
	}
	if len(n.Title) > 500 || len(n.Body) > 2<<20 {
		return invalid("Nota troppo lunga.")
	}
	if n.Folder != nil && *n.Folder == "" {
		n.Folder = nil
	}
	if n.Meeting != nil && *n.Meeting == "" {
		n.Meeting = nil
	}
	if n.Folder != nil {
		if _, err := s.folder(ctx, u, *n.Folder, true); err != nil {
			return err
		}
	}
	if n.Meeting != nil {
		if _, err := s.meeting(ctx, u, *n.Meeting); err != nil {
			return err
		}
	}
	n.CanEdit = true
	var err error
	if n.ID == "" {
		n.ID = store.NewID("note")
		err = s.DB.QueryRow(ctx, `INSERT INTO notes (id, user_id, title, body, meeting_id, folder_id) VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at, updated_at`,
			n.ID, u.ID, n.Title, n.Body, n.Meeting, n.Folder).Scan(&n.CreatedAt, &n.UpdatedAt)
	} else {
		err = s.DB.QueryRow(ctx, `UPDATE notes SET title=$2, body=$3, meeting_id=$4, folder_id=$5, updated_at=now() WHERE id=$1 RETURNING updated_at`, n.ID, n.Title, n.Body, n.Meeting, n.Folder).Scan(&n.UpdatedAt)
	}
	if err != nil {
		return err
	}
	return s.DB.Enqueue(ctx, s.DB, "index", "note/"+n.ID, 2*time.Second)
}

func (s *Server) libraryRoutes() {
	s.api("GET /v1/notes", func(w http.ResponseWriter, r *http.Request, u *User) error {
		q := noteColumns
		args := []any{u.ID, u.Workspace}
		for param, col := range map[string]string{"folder_id": "n.folder_id", "meeting_id": "n.meeting_id"} {
			if v := r.URL.Query().Get(param); v != "" {
				args = append(args, v)
				q += fmt.Sprintf(" AND %s=$%d", col, len(args))
			}
		}
		if len(args) == 2 {
			q += ` AND n.user_id=$1`
		}
		rows, err := s.DB.Query(r.Context(), q+` ORDER BY n.updated_at DESC LIMIT 1000`, args...)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[Note])
	})
	s.api("POST /v1/notes", func(w http.ResponseWriter, r *http.Request, u *User) error {
		var n Note
		if err := decode(r, &n); err != nil {
			return err
		}
		n.ID, n.Source = "", ""
		if err := s.saveNote(r.Context(), u, &n); err != nil {
			return err
		}
		reply(w, 201, n)
		return nil
	})
	s.api("GET /v1/notes/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		n, err := s.note(r.Context(), u, r.PathValue("id"), false)
		if err == nil {
			reply(w, 200, n)
		}
		return err
	})
	s.api("PATCH /v1/notes/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		n, err := s.note(r.Context(), u, r.PathValue("id"), true)
		if err != nil {
			return err
		}
		id, folder := n.ID, n.Folder
		if err := decode(r, n); err != nil {
			return err
		}
		n.ID = id
		if (folder == nil) != (n.Folder == nil) || folder != nil && *folder != *n.Folder {
			var mine bool
			if err := s.DB.QueryRow(r.Context(), `SELECT user_id=$2 FROM notes WHERE id=$1`, id, u.ID).Scan(&mine); err != nil {
				return err
			}
			if !mine {
				return errForbidden
			}
		}
		if err := s.saveNote(r.Context(), u, n); err != nil {
			return err
		}
		reply(w, 200, n)
		return nil
	})
	s.api("DELETE /v1/notes/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM notes WHERE id=$1 AND user_id=$2`, r.PathValue("id"), u.ID)
	})

	s.api("GET /v1/templates", func(w http.ResponseWriter, r *http.Request, u *User) error {
		type row struct {
			ID     string
			Body   summary.Template
			Shared bool
			Mine   bool
		}
		rows, err := s.DB.Query(r.Context(), `SELECT id, body, workspace_id IS NOT NULL, user_id=$1 FROM templates WHERE user_id=$1 OR workspace_id=$2 ORDER BY created_at`, u.ID, u.Workspace)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		type view struct {
			summary.Template
			Shared bool `json:"shared"`
			Mine   bool `json:"mine"`
		}
		out := []view{}
		for _, t := range summary.BuiltIn {
			out = append(out, view{Template: t})
		}
		for _, t := range list {
			t.Body.ID, t.Body.BuiltIn = t.ID, false
			out = append(out, view{t.Body, t.Shared, t.Mine})
		}
		reply(w, 200, map[string]any{"items": out})
		return nil
	})
	save := func(w http.ResponseWriter, r *http.Request, u *User) error {
		var in struct {
			summary.Template
			Shared bool `json:"shared"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		if err := in.Validate(); err != nil {
			return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + ".")
		}
		var ws *string
		if in.Shared {
			if ws = u.Workspace; ws == nil {
				return invalid("Per condividere un template serve un team.")
			}
		}
		in.BuiltIn = false
		status := 200
		if in.ID = r.PathValue("id"); in.ID == "" {
			in.ID, status = store.NewID("tpl"), 201
			if _, err := s.DB.Exec(r.Context(), `INSERT INTO templates (id, user_id, workspace_id, body) VALUES ($1,$2,$3,$4)`, in.ID, u.ID, ws, in.Template); err != nil {
				return err
			}
		} else if tag, err := s.DB.Exec(r.Context(), `UPDATE templates SET workspace_id=$3, body=$4 WHERE id=$1 AND user_id=$2`, in.ID, u.ID, ws, in.Template); err != nil {
			return err
		} else if tag.RowsAffected() == 0 {
			return errNotFound
		}
		reply(w, status, in)
		return nil
	}
	s.api("POST /v1/templates", save)
	s.api("PUT /v1/templates/{id}", save)
	s.api("DELETE /v1/templates/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM templates WHERE id=$1 AND user_id=$2`, r.PathValue("id"), u.ID)
	})

	type word struct {
		Word     string   `json:"word"`
		Replaces []string `json:"replaces"`
		Shared   bool     `json:"shared"`
		Mine     bool     `json:"mine"`
	}
	s.api("GET /v1/dictionary", func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT word, replaces, workspace_id IS NOT NULL, user_id=$1 FROM dictionary WHERE user_id=$1 OR workspace_id=$2 ORDER BY lower(word)`, u.ID, u.Workspace)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[word])
	})
	s.api("PUT /v1/dictionary/{word}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		in := word{Mine: true}
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Word = strings.TrimSpace(r.PathValue("word")); in.Word == "" || len(in.Word) > 100 || len(in.Replaces) > 20 {
			return invalid("Parola non valida.")
		}
		clean := []string{}
		for _, x := range in.Replaces {
			if x = strings.TrimSpace(x); x != "" && x != in.Word {
				clean = append(clean, x)
			}
		}
		in.Replaces = clean
		var ws *string
		if in.Shared {
			if ws = u.Workspace; ws == nil {
				return invalid("Per condividere una parola serve un team.")
			}
		}
		var n int
		if err := s.DB.QueryRow(r.Context(), `SELECT count(*) FROM dictionary WHERE user_id=$1`, u.ID).Scan(&n); err != nil {
			return err
		}
		if n >= 1000 {
			return invalid("Il dizionario può contenere al massimo 1000 parole.")
		}
		if _, err := s.DB.Exec(r.Context(), `INSERT INTO dictionary (user_id, word, replaces, workspace_id) VALUES ($1,$2,$3,$4) ON CONFLICT (user_id, word) DO UPDATE SET replaces=$3, workspace_id=$4`, u.ID, in.Word, in.Replaces, ws); err != nil {
			return err
		}
		reply(w, 200, in)
		return nil
	})
	s.api("DELETE /v1/dictionary/{word}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM dictionary WHERE word=$1 AND user_id=$2`, r.PathValue("word"), u.ID)
	})

	type voice struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Email     string    `json:"email"`
		Samples   int       `json:"samples"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	s.api("GET /v1/voiceprints", func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT id, name, email, samples, updated_at FROM voiceprints WHERE user_id=$1 ORDER BY lower(name)`, u.ID)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[voice])
	})
	s.api("DELETE /v1/voiceprints/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM voiceprints WHERE id=$1 AND user_id=$2`, r.PathValue("id"), u.ID)
	})

	s.api("GET /v1/meetings/{id}/markdown", func(w http.ResponseWriter, r *http.Request, u *User) error {
		m, err := s.meeting(r.Context(), u, r.PathValue("id"))
		if err != nil {
			return err
		}
		sum, tr, err := s.content(r.Context(), m)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		text := summary.Markdown(*sum, m.StartedAt)
		if r.URL.Query().Get("transcript") != "" && m.Transcript {
			text += "\n## Trascrizione\n\n" + transcript.Text(*tr)
		}
		_, err = io.WriteString(w, text)
		return err
	})
	s.api("POST /v1/meetings/{id}/actions", s.quickAction)
	s.api("GET /v1/meetings/{id}/context", s.meetingContext)
	s.api("GET /v1/people", s.people)
	s.api("GET /v1/people/{email}", s.person)
	s.api("GET /v1/tasks", s.tasks)
	s.api("PATCH /v1/meetings/{id}/action_items/{n}", s.updateTask)
	s.api("PUT /v1/local_meetings/{client_id}", s.syncLocal)

	s.api("GET /v1/meetings/{id}/shares", s.listShares)
	s.api("POST /v1/meetings/{id}/shares", s.createShare)
	s.api("DELETE /v1/meetings/{id}/shares/{share}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM shares s USING meetings m WHERE s.id=$1 AND s.meeting_id=$2 AND m.id=s.meeting_id AND m.user_id=$3`, r.PathValue("share"), r.PathValue("id"), u.ID)
	})
	s.mux.HandleFunc("GET /s/{token}", s.sharePage)
}

// --- quick actions on a summary ---

var quick = map[string]string{
	"shorter": "Rewrite the summary at about half its length, in Markdown, keeping every decision and action item.",
	"tldr":    "Write a TL;DR of at most two sentences, plain text.",
	"todo":    "Write only the to-do list in Markdown checkboxes (- [ ]), one per action item, with owner and due date when known.",
	"slack":   "Write an update for a Slack channel: one line saying what the meeting was, then short bullets with •, then who does what. Use *bold* the Slack way and no Markdown headings.",
	"email":   "Write a follow-up email to the participants: first line 'Oggetto: …' (in the meeting's language), blank line, then a short friendly body with decisions and next steps.",
}

func (s *Server) quickAction(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	var in struct {
		Action   string `json:"action"`
		Language string `json:"language"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	how, ok := quick[in.Action]
	if !ok {
		return invalid("Azione sconosciuta.")
	}
	sum, _, err := s.content(r.Context(), m)
	if err != nil {
		return err
	}
	md := summary.Markdown(*sum, m.StartedAt)
	c, err := s.LLM(r.Context(), u.ID)
	if err != nil {
		return err
	}
	if c == nil {
		text := plainAction(in.Action, *sum)
		if text == "" {
			return errNoModel
		}
		reply(w, 200, map[string]string{"text": text})
		return nil
	}
	lang := sum.Language
	if in.Language != "" {
		lang = in.Language
	}
	text, err := c.Complete(r.Context(), llm.Request{
		System: "You edit meeting summaries. Use only facts in the summary; never add anything. Reply with the text alone, in the language with code \"" + lang + "\".",
		Prompt: how + "\n\n<summary>\n" + md + "\n</summary>", MaxTokens: 8000,
	})
	if err != nil {
		return modelError(err)
	}
	reply(w, 200, map[string]string{"text": strings.TrimSpace(text)})
	return nil
}

// plainAction covers what needs no language model.
func plainAction(action string, sum meeting.Summary) string {
	var b strings.Builder
	owner := func(a meeting.ActionItem) string {
		if a.Owner == nil {
			return ""
		}
		if a.Owner.Name != "" {
			return " (" + a.Owner.Name + ")"
		}
		return " (" + a.Owner.Email + ")"
	}
	switch action {
	case "todo":
		for _, a := range sum.ActionItems {
			fmt.Fprintf(&b, "- [ ] %s%s\n", a.Text, owner(a))
		}
	case "slack":
		fmt.Fprintf(&b, "*%s*\n", sum.Title)
		for _, d := range append(slices.Clone(sum.Decisions), sum.KeyPoints[:min(5, len(sum.KeyPoints))]...) {
			fmt.Fprintf(&b, "• %s\n", d.Text)
		}
		for _, a := range sum.ActionItems {
			fmt.Fprintf(&b, "☐ %s%s\n", a.Text, owner(a))
		}
	case "email":
		if sum.FollowUpEmail != nil {
			fmt.Fprintf(&b, "Oggetto: %s\n\n%s", sum.FollowUpEmail.Subject, sum.FollowUpEmail.Body)
		}
	}
	return b.String()
}

// --- people and earlier meetings ---

type past struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	StartedAt time.Time `json:"started_at"`
	Overview  string    `json:"overview"`
	Open      []string  `json:"open_items"`
}

// earlier returns meetings with any of these people, the most recent first.
// Only the user's own: what a colleague shared is not "our" history.
func (s *Server) earlier(ctx context.Context, u *User, emails []string, except string, limit int) ([]past, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, title, started_at, coalesce(summary->>'overview', ''),
		ARRAY(SELECT a->>'text' FROM jsonb_array_elements(coalesce(summary->'action_items', '[]')) a WHERE NOT coalesce((a->>'done')::bool, false))
		FROM meetings m WHERE user_id=$1 AND status='ready' AND id<>$3
		AND EXISTS (SELECT 1 FROM jsonb_array_elements(participants) p WHERE lower(p->>'email') = ANY($2)) ORDER BY started_at DESC LIMIT $4`, u.ID, emails, except, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[past])
}

func (s *Server) others(u *User, people []meeting.Participant) []string {
	out := []string{}
	for _, p := range people {
		if e := strings.ToLower(p.Email); e != "" && e != strings.ToLower(u.Email) {
			out = append(out, e)
		}
	}
	return out
}

func (s *Server) meetingContext(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	list, err := s.earlier(r.Context(), u, s.others(u, m.Participants), m.ID, 5)
	if err != nil {
		return err
	}
	if list == nil {
		list = []past{}
	}
	reply(w, 200, map[string]any{"meetings": list})
	return nil
}

func (s *Server) people(w http.ResponseWriter, r *http.Request, u *User) error {
	type person struct {
		Email   string    `json:"email"`
		Name    string    `json:"name"`
		Company string    `json:"company"`
		Count   int       `json:"meetings"`
		Last    time.Time `json:"last_meeting"`
	}
	rows, err := s.DB.Query(r.Context(), `SELECT lower(p->>'email'), coalesce(max(p->>'name'), ''), split_part(lower(p->>'email'), '@', 2), count(DISTINCT m.id)::int, max(m.started_at)
		FROM meetings m, jsonb_array_elements(m.participants) p WHERE m.user_id=$1 AND coalesce(p->>'email', '') <> '' AND lower(p->>'email') <> lower($2)
		GROUP BY 1, 3 ORDER BY max(m.started_at) DESC LIMIT 500`, u.ID, u.Email)
	if err != nil {
		return err
	}
	return items(w, rows, func(row pgx.CollectableRow) (person, error) {
		p, err := pgx.RowToStructByPos[person](row)
		if public(p.Company) {
			p.Company = ""
		}
		return p, err
	})
}

func (s *Server) person(w http.ResponseWriter, r *http.Request, u *User) error {
	email := strings.ToLower(r.PathValue("email"))
	list, err := s.earlier(r.Context(), u, []string{email}, "", 100)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return errNotFound
	}
	reply(w, 200, map[string]any{"email": email, "meetings": list})
	return nil
}

// tasks lists action items across meetings.
func (s *Server) tasks(w http.ResponseWriter, r *http.Request, u *User) error {
	rows, err := s.taskRows(r.Context(), u, r.URL.Query().Get("all") != "")
	if err != nil {
		return err
	}
	return items(w, rows, pgx.RowToStructByPos[task])
}

type task struct {
	Meeting string             `json:"meeting_id"`
	Title   string             `json:"meeting_title"`
	At      time.Time          `json:"meeting_at"`
	N       int                `json:"n"`
	Item    meeting.ActionItem `json:"item"`
}

func (s *Server) taskRows(ctx context.Context, u *User, all bool) (pgx.Rows, error) {
	return s.DB.Query(ctx, `SELECT m.id, m.title, m.started_at, (a.n - 1)::int, a.item FROM meetings m, jsonb_array_elements(m.summary->'action_items') WITH ORDINALITY a(item, n)
		WHERE m.user_id=$1 AND m.status='ready' AND ($2 OR NOT coalesce((a.item->>'done')::bool, false)) ORDER BY m.started_at DESC, a.n LIMIT 500`, u.ID, all)
}

func (s *Server) updateTask(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		Done bool `json:"done"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.setDone(r.Context(), u, r.PathValue("id"), r.PathValue("n"), in.Done); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) setDone(ctx context.Context, u *User, id, n string, done bool) error {
	m, err := s.own(ctx, u, id)
	if err != nil {
		return err
	}
	tag, err := s.DB.Exec(ctx, `UPDATE meetings SET summary=jsonb_set(summary, ARRAY['action_items', $2::text, 'done'], to_jsonb($3::bool)), updated_at=now()
		WHERE id=$1 AND summary->'action_items'->($2::text)::int IS NOT NULL`, m.ID, n, done)
	if err != nil {
		return invalid("Attività non valida.")
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	return nil
}

// syncLocal stores the text of a meeting processed on the device. The audio
// never leaves the computer.
func (s *Server) syncLocal(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		Title        string                `json:"title"`
		StartedAt    time.Time             `json:"started_at"`
		EndedAt      time.Time             `json:"ended_at"`
		DurationMs   int64                 `json:"duration_ms"`
		Platform     string                `json:"platform"`
		Template     string                `json:"template"`
		Participants []meeting.Participant `json:"participants"`
		Notes        []meeting.Note        `json:"notes"`
		Summary      *meeting.Summary      `json:"summary"`
		Transcript   *meeting.Transcript   `json:"transcript"`
	}
	if err := decodeMax(r, &in, 32<<20); err != nil {
		return err
	}
	if in.Summary == nil || in.Transcript == nil || strings.TrimSpace(in.Title) == "" || in.StartedAt.IsZero() || !slices.Contains(platforms, in.Platform) {
		return invalid("Servono title, started_at, platform, summary e transcript.")
	}
	if err := s.policyAllows(u, in.Participants, "local"); err != nil {
		return err
	}
	if in.Participants == nil {
		in.Participants = []meeting.Participant{}
	}
	if in.Notes == nil {
		in.Notes = []meeting.Note{}
	}
	if in.Transcript.Segments == nil {
		in.Transcript.Segments = []meeting.Segment{}
	}
	var id string
	var fresh bool
	err := s.DB.QueryRow(r.Context(), `INSERT INTO meetings (id, user_id, client_meeting_id, title, status, source, platform, template, language, participants, notes, started_at, ended_at, duration_ms, summary, transcript)
		VALUES ($1,$2,$3,$4,'ready','local',$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		ON CONFLICT (user_id, client_meeting_id) DO UPDATE SET title=$4, participants=$8, notes=$9, duration_ms=$12, summary=$13, transcript=$14, template=$6, language=$7, updated_at=now() WHERE meetings.source='local'
		RETURNING id, xmax=0`, store.NewID("mtg"), u.ID, r.PathValue("client_id"), in.Title, in.Platform, in.Template, in.Transcript.Language, in.Participants, in.Notes, in.StartedAt, in.EndedAt, in.DurationMs, in.Summary, in.Transcript).Scan(&id, &fresh)
	if err == pgx.ErrNoRows {
		return &Error{409, "invalid_request", "La riunione è già stata elaborata nel cloud.", false, nil}
	}
	if err != nil {
		return err
	}
	in.Summary.MeetingID, in.Transcript.MeetingID = id, id
	if _, err := s.DB.Exec(r.Context(), `UPDATE meetings SET summary=$2, transcript=$3 WHERE id=$1`, id, in.Summary, in.Transcript); err != nil {
		return err
	}
	if err := s.DB.Enqueue(r.Context(), s.DB, "index", "meeting/"+id, 0); err != nil {
		return err
	}
	if fresh {
		s.onReady(r.Context(), id, "ready")
	}
	m, err := s.meeting(r.Context(), u, id)
	if err != nil {
		return err
	}
	reply(w, 200, m.view())
	return nil
}

// --- sharing ---

// Share gives access to a meeting.
type Share struct {
	ID         string     `json:"id"`
	Token      string     `json:"-"`
	Kind       string     `json:"kind"` // link | domain | invite
	Target     string     `json:"target,omitempty"`
	Role       string     `json:"role"`
	Transcript bool       `json:"include_transcript"`
	ExpiresAt  *time.Time `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
	URL        string     `json:"url" db:"-"`
}

// Addresses here say nothing about the company.
var publicDomains = strings.Fields("gmail.com googlemail.com outlook.com hotmail.com hotmail.it live.com live.it msn.com yahoo.com yahoo.it icloud.com me.com libero.it virgilio.it alice.it tim.it tiscali.it fastwebnet.it proton.me protonmail.com gmx.de gmx.net web.de orange.fr free.fr laposte.net aol.com pec.it")

func public(domain string) bool { return slices.Contains(publicDomains, domain) }

func (s *Server) listShares(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if m.Owner != u.ID {
		return errForbidden
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, token, kind, target, role, include_transcript, expires_at, created_at FROM shares WHERE meeting_id=$1 ORDER BY created_at`, m.ID)
	if err != nil {
		return err
	}
	return items(w, rows, func(row pgx.CollectableRow) (Share, error) {
		x, err := pgx.RowToStructByPos[Share](row)
		x.URL = s.PublicURL + "/s/" + x.Token
		return x, err
	})
}

func (s *Server) createShare(w http.ResponseWriter, r *http.Request, u *User) error {
	m, err := s.meeting(r.Context(), u, r.PathValue("id"))
	if err != nil {
		return err
	}
	if m.Owner != u.ID {
		return errForbidden
	}
	var in struct {
		Share
		Message string `json:"message"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	x := in.Share
	x.Target = strings.ToLower(strings.TrimSpace(x.Target))
	if x.Role == "" {
		x.Role = "viewer"
	}
	if x.Role != "viewer" && x.Role != "editor" {
		return invalid("Permesso sconosciuto.")
	}
	if x.ExpiresAt != nil && x.ExpiresAt.Before(time.Now()) {
		return invalid("La scadenza è già passata.")
	}
	switch x.Kind {
	case "link":
		x.Target = ""
		if x.Role != "viewer" {
			return invalid("Chi apre un link pubblico può solo leggere. Per far modificare la riunione invita la persona.")
		}
		if u.Policy.PublicLinks != nil && !*u.Policy.PublicLinks {
			return &Error{403, "policy_violation", "La tua azienda non permette i link pubblici.", false, nil}
		}
	case "domain":
		if x.Target != domainOf(u.Email) || public(x.Target) {
			return invalid("Puoi condividere solo con il dominio della tua azienda.")
		}
	case "invite":
		a, err := mail.ParseAddress(x.Target)
		if err != nil || a.Address != x.Target {
			return invalid("Indirizzo email non valido.")
		}
		if u.Policy.BlockExternal && domainOf(x.Target) != domainOf(u.Email) && !slices.Contains(u.Policy.InternalDomains, domainOf(x.Target)) {
			return &Error{403, "policy_violation", "La tua azienda non permette di condividere con persone esterne.", false, nil}
		}
		if s.limit.takeAt("invite:"+u.ID, 0.02, 50) > 0 {
			return &Error{429, "rate_limited", "Hai inviato molti inviti. Riprova più tardi.", true, nil}
		}
	default:
		return invalid("Tipo di condivisione sconosciuto.")
	}
	x.ID, x.Token = store.NewID("share"), store.NewSecret("s")
	if err := s.DB.QueryRow(r.Context(), `INSERT INTO shares (id, token, meeting_id, kind, target, role, include_transcript, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING created_at`,
		x.ID, x.Token, m.ID, x.Kind, x.Target, x.Role, x.Transcript, x.ExpiresAt).Scan(&x.CreatedAt); err != nil {
		return err
	}
	x.URL = s.PublicURL + "/s/" + x.Token
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "meeting.share."+x.Kind, m.ID, clientIP(r))
	if x.Kind == "invite" {
		from := u.Name
		if from == "" {
			from = u.Email
		}
		text := from + " ha condiviso con te «" + m.Title + "».\n\n"
		if msg := strings.TrimSpace(in.Message); msg != "" && len(msg) <= 2000 {
			text += msg + "\n\n"
		}
		if err := s.Mail.Send(x.Target, from+" ha condiviso una riunione", text+"Aprila qui: "+x.URL); err != nil {
			_, _ = s.DB.Exec(r.Context(), `DELETE FROM shares WHERE id=$1`, x.ID)
			return &Error{503, "unavailable", "Non è stato possibile inviare l'email.", true, nil}
		}
	}
	reply(w, 201, x)
	return nil
}

func (s *Server) sharePage(w http.ResponseWriter, r *http.Request) {
	token, md := strings.CutSuffix(r.PathValue("token"), ".md")
	gone := func() {
		page(w, 404, "Riunione non disponibile", messageTmpl, "Il link non è valido, è scaduto o è stato revocato.")
	}
	var x Share
	var sum *meeting.Summary
	var tr *meeting.Transcript
	var started time.Time
	var policy Policy
	err := s.DB.QueryRow(r.Context(), `SELECT s.kind, s.target, s.include_transcript, m.summary, m.transcript, m.started_at, coalesce(w.policy, '{}') FROM shares s JOIN meetings m ON m.id=s.meeting_id
		JOIN users u ON u.id=m.user_id LEFT JOIN workspaces w ON w.id=u.workspace_id WHERE s.token=$1 AND (s.expires_at IS NULL OR s.expires_at > now()) AND m.status='ready' AND u.active`, token).
		Scan(&x.Kind, &x.Target, &x.Transcript, &sum, &tr, &started, &policy)
	if err != nil || sum == nil || x.Kind == "link" && policy.PublicLinks != nil && !*policy.PublicLinks {
		gone()
		return
	}
	if x.Kind != "link" {
		u := s.webUser(r)
		if u == nil {
			http.Redirect(w, r, "/login?next="+r.URL.EscapedPath(), http.StatusSeeOther)
			return
		}
		email := strings.ToLower(u.Email)
		if x.Kind == "invite" && email != x.Target || x.Kind == "domain" && domainOf(email) != x.Target {
			page(w, 403, "Riunione non disponibile", messageTmpl, "Hai effettuato l'accesso come "+u.Email+", ma la riunione è condivisa con "+x.Target+".")
			return
		}
	}
	w.Header().Set("X-Robots-Tag", "noindex")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if md {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = io.WriteString(w, summary.Markdown(*sum, started))
		return
	}
	if !x.Transcript {
		tr = nil
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	_ = shareTmpl.Execute(w, map[string]any{"S": sum, "T": tr, "At": started, "Token": token})
}

var shareTmpl = template.Must(template.New("share").Funcs(template.FuncMap{"clock": transcript.Clock}).Parse(`<!doctype html><html lang="{{.S.Language}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.S.Title}}</title><style>
:root{color-scheme:light dark;--bg:#fff;--fg:#1c1c1a;--mut:#63635e;--line:#dcdcd6;--acc:#1f5f4a}@media(prefers-color-scheme:dark){:root{--bg:#161615;--fg:#eeeee9;--mut:#a3a39c;--line:#383835;--acc:#7cc7ab}}
body{margin:0 auto;max-width:44rem;padding:2rem 1rem 4rem;font:17px/1.6 system-ui,sans-serif;background:var(--bg);color:var(--fg);overflow-wrap:anywhere}h1{font-size:1.7rem;line-height:1.25;margin:0}h2{font-size:1.1rem;margin:2rem 0 .5rem}ul{padding-left:1.2rem;margin:0}li{margin:.35rem 0}
.m{color:var(--mut);font-size:.9rem}a{color:var(--acc)}details{margin-top:2rem;border-top:1px solid var(--line);padding-top:1rem}summary{font-weight:600;cursor:pointer}</style></head><body>
<h1>{{.S.Title}}</h1><p class="m">{{.At.Format "02/01/2006"}} · <a href="/s/{{.Token}}.md">Scarica in Markdown</a></p><p>{{.S.Overview}}</p>
{{define "l"}}<ul>{{range .}}<li>{{.Text}}</li>{{end}}</ul>{{end}}
{{with .S.KeyPoints}}<h2>Punti chiave</h2>{{template "l" .}}{{end}}{{with .S.Decisions}}<h2>Decisioni</h2>{{template "l" .}}{{end}}
{{with .S.ActionItems}}<h2>Azioni</h2><ul>{{range .}}<li>{{if .Done}}<s>{{.Text}}</s>{{else}}{{.Text}}{{end}}{{with .Owner}} <span class="m">{{if .Name}}{{.Name}}{{else}}{{.Email}}{{end}}</span>{{end}}{{with .DueDate}} <span class="m">entro {{.}}</span>{{end}}</li>{{end}}</ul>{{end}}
{{range .S.Sections}}{{if .Items}}<h2>{{.Title}}</h2>{{template "l" .Items}}{{end}}{{end}}
{{with .T}}<details><summary>Trascrizione</summary>{{range .Segments}}<p><span class="m">{{clock .StartMs}} {{.Speaker.Name}}</span><br>{{.Text}}</p>{{end}}</details>{{end}}</body></html>`))
