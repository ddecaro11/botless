package desk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"botless/client/internal/api"
	"botless/client/internal/app"
	"botless/client/internal/archive"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/transcript"

	"github.com/google/uuid"
)

func view(r archive.Record) map[string]any {
	id := r.ID
	if r.RemoteID != "" {
		id = r.RemoteID
	}
	people, notes := r.Participants, r.Notes
	if people == nil {
		people = []meeting.Participant{}
	}
	if notes == nil {
		notes = []meeting.Note{}
	}
	return map[string]any{
		"id": id, "client_meeting_id": r.ClientID, "title": r.Title, "status": "ready", "platform": r.Platform, "source": "local", "template": r.Template, "language": r.Language,
		"started_at": r.StartedAt, "ended_at": r.EndedAt, "duration_ms": r.DurationMs, "participants": people, "notes": notes, "can_edit": true, "can_read_transcript": true,
		"on_device": true, "synced": r.RemoteID != "" && !r.Pending,
	}
}

func offline(err error) bool {
	var e *api.Error
	return err != nil && !errors.As(err, &e)
}

var errOnlyHere = &Problem{"local_only", "Questa riunione è solo su questo computer: invia il testo al tuo account per condividerla o esportarla."}

func (d *Desk) libraryRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /v1/meetings", d.listMeetings)

	// local handles a meeting that exists only here; the others go to the
	// backend, and are read from the copy when it cannot be reached.
	local := func(pattern string, f func(http.ResponseWriter, *http.Request, archive.Record) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			rec, err := d.Core.Archive.Get(r.PathValue("id"))
			if err != nil {
				return d.proxy(w, r)
			}
			if rec.RemoteID == "" || !d.Core.Auth.SignedIn() {
				return f(w, r, rec)
			}
			if r.Method != http.MethodGet {
				return d.proxy(w, r)
			}
			b, err := d.fetch(r)
			if offline(err) {
				return f(w, r, rec)
			}
			if err != nil {
				return err
			}
			if strings.HasPrefix(string(b), "{") {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
			} else {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			}
			_, err = w.Write(b)
			return err
		})
	}
	only := func(http.ResponseWriter, *http.Request, archive.Record) error { return errOnlyHere }
	for _, p := range []string{"GET /v1/meetings/{id}/exports", "GET /v1/meetings/{id}/shares"} {
		local(p, func(w http.ResponseWriter, _ *http.Request, _ archive.Record) error {
			return reply(w, map[string]any{"items": []any{}})
		})
	}
	local("POST /v1/meetings/{id}/exports", only)
	local("POST /v1/meetings/{id}/shares", only)

	local("GET /v1/meetings/{id}", func(w http.ResponseWriter, _ *http.Request, r archive.Record) error { return reply(w, view(r)) })
	local("GET /v1/meetings/{id}/summary", func(w http.ResponseWriter, _ *http.Request, r archive.Record) error { return reply(w, r.Summary) })
	local("GET /v1/meetings/{id}/transcript", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		text := map[string]func(meeting.Transcript) string{"txt": transcript.Text, "srt": transcript.SRT, "vtt": transcript.VTT}[q.URL.Query().Get("format")]
		if text == nil {
			return reply(w, r.Transcript)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, err := io.WriteString(w, text(r.Transcript))
		return err
	})
	local("GET /v1/meetings/{id}/markdown", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, err := io.WriteString(w, markdown(r, q.URL.Query().Get("transcript") != ""))
		return err
	})
	local("GET /v1/meetings/{id}/context", func(w http.ResponseWriter, _ *http.Request, r archive.Record) error {
		return reply(w, map[string]any{"meetings": d.earlier(r.Participants, r.ID, 5)})
	})

	update := func(w http.ResponseWriter, id string, f func(*archive.Record) error) (archive.Record, error) {
		rec, err := d.Core.Archive.Update(id, func(x *archive.Record) error { x.Pending = x.RemoteID != ""; return f(x) })
		if err == nil {
			go d.mirror(d.context(), id)
		}
		return rec, err
	}
	local("PATCH /v1/meetings/{id}", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var in struct {
			Title        *string                `json:"title"`
			Folder       *string                `json:"folder_id"`
			Notes        *[]meeting.Note        `json:"notes"`
			Participants *[]meeting.Participant `json:"participants"`
		}
		if err := decode(q, &in); err != nil {
			return err
		}
		if in.Folder != nil && *in.Folder != "" {
			return errOnlyHere
		}
		if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
			return &Problem{"invalid_request", "Titolo non valido."}
		}
		rec, err := update(w, r.ID, func(x *archive.Record) error {
			if in.Title != nil {
				x.Title = strings.TrimSpace(*in.Title)
				x.Summary.Title = x.Title
			}
			if in.Notes != nil {
				x.Notes = *in.Notes
			}
			if in.Participants != nil {
				x.Participants = *in.Participants
			}
			return nil
		})
		if err != nil {
			return err
		}
		return reply(w, view(rec))
	})
	h("DELETE /v1/meetings/{id}", func(w http.ResponseWriter, r *http.Request) error {
		rec, err := d.Core.Archive.Get(r.PathValue("id"))
		if err == nil && rec.RemoteID != "" {
			var e *api.Error
			if err := d.Core.API.DeleteMeeting(r.Context(), rec.RemoteID); err != nil && !(errors.As(err, &e) && e.Status == 404) {
				return err // deleting half of it would be worse than failing
			}
		}
		if err == nil {
			if err := d.Core.Archive.Delete(rec.ID); err != nil {
				return err
			}
			d.Core.Audit.Write("meeting.delete", rec.ClientID, "")
			d.library.forget(r.PathValue("id"), rec.ID, rec.RemoteID)
			return reply(w, nil)
		}
		return d.proxy(w, r)
	})
	local("PUT /v1/meetings/{id}/summary", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var in meeting.Summary
		if err := decode(q, &in); err != nil {
			return err
		}
		rec, err := update(w, r.ID, func(x *archive.Record) error {
			in.MeetingID, in.Engine, in.GeneratedAt, in.Language, in.Template = x.ID, x.Summary.Engine, x.Summary.GeneratedAt, x.Summary.Language, x.Summary.Template
			x.Summary = in
			if in.Title != "" {
				x.Title = in.Title
			}
			return nil
		})
		if err != nil {
			return err
		}
		return reply(w, rec.Summary)
	})
	local("POST /v1/meetings/{id}/summary", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var in struct {
			Template string `json:"template"`
		}
		if err := decode(q, &in); err != nil {
			return err
		}
		rec, err := d.Core.Processor.Rewrite(q.Context(), r.ID, in.Template)
		if err != nil {
			return err
		}
		go d.mirror(d.context(), r.ID)
		return reply(w, view(rec))
	})
	local("PUT /v1/meetings/{id}/speakers/{label}", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var who meeting.Participant
		if err := decode(q, &who); err != nil {
			return err
		}
		label := q.PathValue("label")
		found := false
		rec, err := update(w, r.ID, func(x *archive.Record) error {
			for i := range x.Transcript.Segments {
				if sp := &x.Transcript.Segments[i].Speaker; sp.Label == label {
					found, sp.Participant = true, nil
					if who.Name != "" {
						sp.Participant = &who
					}
				}
			}
			if !found {
				return errNotFound
			}
			return nil
		})
		if err != nil {
			return err
		}
		if v := rec.Voices[label]; v != nil && who.Name != "" {
			d.learn(who, v)
		}
		return reply(w, rec.Transcript)
	})
	local("PATCH /v1/meetings/{id}/action_items/{n}", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var in struct{ Done bool }
		if err := decode(q, &in); err != nil {
			return err
		}
		if _, err := update(w, r.ID, func(x *archive.Record) error {
			n, err := strconv.Atoi(q.PathValue("n"))
			if err != nil || n < 0 || n >= len(x.Summary.ActionItems) {
				return errNotFound
			}
			x.Summary.ActionItems[n].Done = in.Done
			return nil
		}); err != nil {
			return err
		}
		return reply(w, nil)
	})
	local("POST /v1/meetings/{id}/actions", func(w http.ResponseWriter, q *http.Request, r archive.Record) error {
		var in struct{ Action, Language string }
		if err := decode(q, &in); err != nil {
			return err
		}
		c, err := d.Core.Processor.LLM()
		if err != nil {
			return err
		}
		text, err := summary.Quick(q.Context(), c, in.Action, in.Language, r.Summary, r.StartedAt)
		if errors.Is(err, summary.ErrNoModel) {
			return errNoModel
		}
		if err != nil {
			return err
		}
		return reply(w, map[string]string{"text": text})
	})
	h("POST /local/meetings/{id}/sync", func(w http.ResponseWriter, r *http.Request) error {
		if d.Core.Policy().DisableSync {
			return &Problem{"policy_violation", "La tua azienda tiene le riunioni solo sui computer."}
		}
		rec, err := d.Core.Sync(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return reply(w, view(rec))
	})

	// Lists that join both places.
	h("GET /v1/search", func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		items := []any{}
		if q.Get("participant") == "" {
			for _, x := range d.Core.Archive.Search(q.Get("q"), 40) {
				rec, err := d.Core.Archive.Get(x.ID)
				if err != nil || rec.RemoteID != "" && d.Core.Auth.SignedIn() || q.Get("meeting_id") != "" && q.Get("meeting_id") != x.ID {
					continue // found by the backend
				}
				if day := x.StartedAt.Format("2006-01-02"); q.Get("from") != "" && day < q.Get("from") || q.Get("to") != "" && day > q.Get("to") {
					continue
				}
				items = append(items, map[string]any{"meeting_id": x.ID, "title": x.Title, "started_at": x.StartedAt, "kind": x.Kind, "start_ms": x.StartMs, "end_ms": x.EndMs, "text": x.Text, "on_device": true})
			}
		}
		return d.joined(w, r, items)
	})
	h("GET /v1/tasks", func(w http.ResponseWriter, r *http.Request) error {
		items := []any{}
		for _, x := range d.Core.Archive.List() {
			if x.RemoteID != "" && d.Core.Auth.SignedIn() {
				continue
			}
			for n, a := range x.Summary.ActionItems {
				if !a.Done || r.URL.Query().Get("all") != "" {
					items = append(items, map[string]any{"meeting_id": x.ID, "meeting_title": x.Title, "meeting_at": x.StartedAt, "n": n, "item": a})
				}
			}
		}
		return d.joined(w, r, items)
	})
	h("GET /v1/people", func(w http.ResponseWriter, r *http.Request) error {
		if d.Core.Auth.SignedIn() {
			return d.proxy(w, r)
		}
		type person struct {
			Email   string    `json:"email"`
			Name    string    `json:"name"`
			Company string    `json:"company"`
			Count   int       `json:"meetings"`
			Last    time.Time `json:"last_meeting"`
		}
		var list []*person
		for _, m := range d.Core.Archive.List() {
			for _, p := range m.Participants {
				e := strings.ToLower(p.Email)
				if e == "" || strings.EqualFold(e, d.Core.Personal().Me.Email) {
					continue
				}
				i := slices.IndexFunc(list, func(x *person) bool { return x.Email == e })
				if i < 0 {
					_, host, _ := strings.Cut(e, "@")
					i, list = len(list), append(list, &person{Email: e, Name: p.Name, Company: host, Last: m.StartedAt})
				}
				list[i].Count++
			}
		}
		if list == nil {
			list = []*person{}
		}
		return reply(w, map[string]any{"items": list})
	})
	h("GET /v1/people/{email}", func(w http.ResponseWriter, r *http.Request) error {
		if d.Core.Auth.SignedIn() {
			return d.proxy(w, r)
		}
		return reply(w, map[string]any{"email": r.PathValue("email"), "meetings": d.earlier([]meeting.Participant{{Email: r.PathValue("email")}}, "", 100)})
	})

	// Without an account the dictionary and the templates stay here.
	here := func(pattern string, f func(http.ResponseWriter, *http.Request) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if d.Core.Auth.SignedIn() {
				return d.proxy(w, r)
			}
			return f(w, r)
		})
	}
	here("GET /v1/dictionary", func(w http.ResponseWriter, _ *http.Request) error {
		items := []any{}
		for _, e := range d.Core.Personal().Dictionary {
			items = append(items, map[string]any{"word": e.Word, "replaces": e.Replaces, "mine": true})
		}
		return reply(w, map[string]any{"items": items})
	})
	here("PUT /v1/dictionary/{word}", func(w http.ResponseWriter, r *http.Request) error {
		var in process.Entry
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Word = strings.TrimSpace(r.PathValue("word")); in.Word == "" {
			return &Problem{"invalid_request", "Parola non valida."}
		}
		if in.Replaces == nil {
			in.Replaces = []string{}
		}
		if err := d.Core.SetPersonal(func(p *app.Personal) {
			p.Dictionary = slices.DeleteFunc(p.Dictionary, func(e process.Entry) bool { return e.Word == in.Word })
			p.Dictionary = append(p.Dictionary, in)
		}); err != nil {
			return err
		}
		return reply(w, in)
	})
	here("DELETE /v1/dictionary/{word}", func(w http.ResponseWriter, r *http.Request) error {
		if err := d.Core.SetPersonal(func(p *app.Personal) {
			p.Dictionary = slices.DeleteFunc(p.Dictionary, func(e process.Entry) bool { return e.Word == r.PathValue("word") })
		}); err != nil {
			return err
		}
		return reply(w, nil)
	})
	here("GET /v1/templates", func(w http.ResponseWriter, _ *http.Request) error {
		items := []any{}
		for _, t := range summary.BuiltIn {
			items = append(items, t)
		}
		for _, t := range d.Core.Personal().Templates {
			items = append(items, map[string]any{"id": t.ID, "name": t.Name, "instructions": t.Instructions, "sections": t.Sections, "mine": true})
		}
		return reply(w, map[string]any{"items": items})
	})
	save := func(w http.ResponseWriter, r *http.Request) error {
		var in summary.Template
		if err := decode(r, &in); err != nil {
			return err
		}
		if err := in.Validate(); err != nil {
			return &Problem{"invalid_request", strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + "."}
		}
		in.BuiltIn = false
		if in.ID = r.PathValue("id"); in.ID == "" {
			in.ID = "tpl_" + uuid.NewString()
		}
		if err := d.Core.SetPersonal(func(p *app.Personal) {
			if i := slices.IndexFunc(p.Templates, func(t summary.Template) bool { return t.ID == in.ID }); i >= 0 {
				p.Templates[i] = in
			} else {
				p.Templates = append(p.Templates, in)
			}
		}); err != nil {
			return err
		}
		return reply(w, in)
	}
	here("POST /v1/templates", save)
	here("PUT /v1/templates/{id}", save)
	here("DELETE /v1/templates/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if err := d.Core.SetPersonal(func(p *app.Personal) {
			p.Templates = slices.DeleteFunc(p.Templates, func(t summary.Template) bool { return t.ID == r.PathValue("id") })
		}); err != nil {
			return err
		}
		return reply(w, nil)
	})
	h("GET /v1/voiceprints", func(w http.ResponseWriter, r *http.Request) error {
		items := []any{}
		for _, v := range d.Core.Personal().Voices {
			items = append(items, map[string]any{"id": voicePrefix + v.Name + "\n" + v.Email, "name": v.Name, "email": v.Email, "samples": 1, "on_device": true})
		}
		return d.joined(w, r, items)
	})
	h("DELETE /v1/voiceprints/{id}", func(w http.ResponseWriter, r *http.Request) error {
		id, ok := strings.CutPrefix(r.PathValue("id"), voicePrefix)
		if !ok {
			return d.proxy(w, r)
		}
		if err := d.Core.SetPersonal(func(p *app.Personal) {
			p.Voices = slices.DeleteFunc(p.Voices, func(v process.Voice) bool { return v.Name+"\n"+v.Email == id })
		}); err != nil {
			return err
		}
		return reply(w, nil)
	})
}

const voicePrefix = "loc_voice_"

// learn remembers a voice the user named, when voiceprints are on.
func (d *Desk) learn(who meeting.Participant, v []float32) {
	if !d.Core.Personal().KeepVoices {
		return
	}
	_ = d.Core.SetPersonal(func(p *app.Personal) {
		for i := range p.Voices {
			if x := &p.Voices[i]; x.Name == who.Name && x.Email == who.Email && len(x.Embedding) == len(v) {
				mix := make([]float32, len(v))
				for k := range v {
					mix[k] = 0.7*x.Embedding[k] + 0.3*v[k]
				}
				x.Embedding = mix
				return
			}
		}
		p.Voices = append(p.Voices, process.Voice{Name: who.Name, Email: who.Email, Embedding: v})
	})
}

// joined answers with the items of the backend after the local ones.
func (d *Desk) joined(w http.ResponseWriter, r *http.Request, items []any) error {
	out := map[string]any{}
	if d.Core.Auth.SignedIn() {
		b, err := d.fetch(r)
		if err != nil && !offline(err) {
			return err
		}
		var remote struct {
			Items []json.RawMessage `json:"items"`
		}
		if err == nil && json.Unmarshal(b, &remote) == nil {
			for _, x := range remote.Items {
				items = append(items, x)
			}
		}
		out["offline"] = err != nil
	}
	out["items"] = items
	return reply(w, out)
}

// listMeetings lays the local meetings among those of a page of the backend.
func (d *Desk) listMeetings(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var remote struct {
		Items []map[string]any `json:"items"`
		Next  string           `json:"next_cursor,omitempty"`
	}
	signed, away := d.Core.Auth.SignedIn(), false
	if signed {
		b, err := d.fetch(r)
		if away = offline(err); err != nil && !away {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(b, &remote); err != nil {
				return err
			}
		}
	}
	local := []archive.Record{}
	if q.Get("folder_id") == "" && q.Get("shared") == "" && (q.Get("status") == "" || q.Get("status") == "ready") {
		local = d.Core.Archive.List()
	}
	before := time.Time{}
	if b, err := base64.RawURLEncoding.DecodeString(q.Get("cursor")); err == nil && len(b) > 0 {
		at, _, _ := strings.Cut(string(b), "|")
		before, _ = time.Parse(time.RFC3339Nano, at)
	}
	oldest := time.Time{}
	if n := len(remote.Items); remote.Next != "" && n > 0 {
		oldest = started(remote.Items[n-1])
	}
	for _, rec := range local {
		switch {
		case rec.RemoteID != "" && signed && !away, // already in the list, or on another page
			!before.IsZero() && !rec.StartedAt.Before(before), rec.StartedAt.Before(oldest),
			q.Get("participant") != "" && !slices.ContainsFunc(rec.Participants, func(p meeting.Participant) bool { return strings.EqualFold(p.Email, q.Get("participant")) }):
			continue
		}
		remote.Items = append(remote.Items, view(rec))
	}
	slices.SortStableFunc(remote.Items, func(a, b map[string]any) int { return started(b).Compare(started(a)) })
	if remote.Items == nil {
		remote.Items = []map[string]any{}
	}
	return reply(w, map[string]any{"items": remote.Items, "next_cursor": remote.Next, "offline": away})
}

func started(m map[string]any) time.Time {
	switch v := m["started_at"].(type) {
	case time.Time:
		return v
	case string:
		t, _ := time.Parse(time.RFC3339Nano, v)
		return t
	}
	return time.Time{}
}

// earlier lists the local meetings with the same people.
func (d *Desk) earlier(people []meeting.Participant, except string, limit int) []map[string]any {
	me := d.Core.Personal().Me.Email
	out := []map[string]any{}
	for _, m := range d.Core.Archive.List() {
		if m.ID == except || len(out) >= limit || !slices.ContainsFunc(m.Participants, func(a meeting.Participant) bool {
			return a.Email != "" && !strings.EqualFold(a.Email, me) && slices.ContainsFunc(people, func(b meeting.Participant) bool { return strings.EqualFold(a.Email, b.Email) })
		}) {
			continue
		}
		open := []string{}
		for _, a := range m.Summary.ActionItems {
			if !a.Done {
				open = append(open, a.Text)
			}
		}
		out = append(out, map[string]any{"id": m.ID, "title": m.Title, "started_at": m.StartedAt, "overview": m.Summary.Overview, "open_items": open})
	}
	return out
}

func markdown(r archive.Record, withTranscript bool) string {
	text := summary.Markdown(r.Summary, r.StartedAt)
	if withTranscript {
		text += "\n## Trascrizione\n\n" + transcript.Text(r.Transcript)
	}
	return text
}

// ---- copy in Markdown files ----

// library writes meetings and notes as Markdown files in a folder of the
// user's choice.
type library struct {
	core *app.Core
	log  *slog.Logger
	mu   sync.Mutex
}

func (l *library) dir() string {
	if l.core.Policy().DisableFolders {
		return ""
	}
	return l.core.Config().MarkdownDir
}

const indexName = ".botless.json"

func (l *library) index(dir string) map[string]string {
	idx := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, indexName)); err == nil {
		_ = json.Unmarshal(b, &idx)
	}
	return idx
}

func fileName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100])
	}
	if s = strings.Trim(s, ". "); s == "" {
		s = "Senza titolo"
	}
	return s
}

// write stores a document. Its file follows the title; a name taken by
// something else gets a number.
func (l *library) write(id, folder, name, text string) {
	dir := l.dir()
	if dir == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	idx := l.index(dir)
	base := filepath.Join(folder, fileName(name))
	rel := base + ".md"
	for n := 2; idx[id] != rel; n++ {
		if _, err := os.Lstat(filepath.Join(dir, rel)); os.IsNotExist(err) {
			break
		}
		rel = base + " " + strconv.Itoa(n) + ".md"
	}
	full := filepath.Join(dir, rel)
	err := os.MkdirAll(filepath.Dir(full), 0o755)
	if err == nil {
		err = os.WriteFile(full, []byte(text), 0o644)
	}
	if err != nil {
		l.log.Warn("markdown copy", "err", err)
		return
	}
	if old := idx[id]; old != "" && old != rel && filepath.IsLocal(old) {
		_ = os.Remove(filepath.Join(dir, old))
	}
	idx[id] = rel
	b, _ := json.MarshalIndent(idx, "", " ")
	_ = os.WriteFile(filepath.Join(dir, indexName), b, 0o644)
}

// forget deletes the files of deleted documents.
func (l *library) forget(ids ...string) {
	dir := l.dir()
	if dir == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	idx := l.index(dir)
	for _, id := range ids {
		if rel := idx[id]; rel != "" && filepath.IsLocal(rel) {
			_ = os.Remove(filepath.Join(dir, rel))
			delete(idx, id)
		}
	}
	b, _ := json.MarshalIndent(idx, "", " ")
	_ = os.WriteFile(filepath.Join(dir, indexName), b, 0o644)
}

func (l *library) note(ctx context.Context, id string, deleted bool) {
	if deleted {
		l.forget(id)
		return
	}
	var n struct {
		Title, Body string
	}
	if l.dir() != "" && l.core.API.Do(ctx, http.MethodGet, "/v1/notes/"+url.PathEscape(id), nil, &n) == nil {
		l.write(id, "Note", n.Title, "# "+n.Title+"\n\n"+n.Body+"\n")
	}
}

func (l *library) newNotes(ctx context.Context) {
	dir := l.dir()
	if dir == "" {
		return
	}
	var list struct {
		Items []struct{ ID string } `json:"items"`
	}
	if l.core.API.Do(ctx, http.MethodGet, "/v1/notes", nil, &list) != nil {
		return
	}
	l.mu.Lock()
	idx := l.index(dir)
	l.mu.Unlock()
	for _, n := range list.Items {
		if idx[n.ID] == "" && ctx.Err() == nil {
			l.note(ctx, n.ID, false)
		}
	}
}

// mirror writes the file of a meeting.
func (d *Desk) mirror(ctx context.Context, id string) {
	if d.library.dir() == "" {
		return
	}
	if r, err := d.Core.Archive.Get(id); err == nil {
		d.library.write(r.ID, "Riunioni", r.StartedAt.Local().Format("2006-01-02")+" "+r.Title, markdown(r, true))
		return
	}
	m, err := d.Core.API.GetMeeting(ctx, id)
	if err != nil || m.Status != api.StatusReady {
		return
	}
	var text []byte
	if d.Core.API.Do(ctx, http.MethodGet, "/v1/meetings/"+url.PathEscape(id)+"/markdown?transcript=1", nil, &text) == nil {
		d.library.write(id, "Riunioni", m.StartedAt.Local().Format("2006-01-02")+" "+m.Title, string(text))
	}
}

// mirrorAll writes everything, when the user picks a folder.
func (d *Desk) mirrorAll(ctx context.Context) {
	for _, r := range d.Core.Archive.List() {
		d.mirror(ctx, r.ID)
	}
	if !d.Core.Auth.SignedIn() {
		return
	}
	d.library.newNotes(ctx)
	for cursor := ""; ctx.Err() == nil; {
		list, err := d.Core.API.ListMeetings(ctx, 100, cursor)
		if err != nil {
			return
		}
		for _, m := range list.Items {
			if _, err := d.Core.Archive.Get(m.ID); err != nil {
				d.mirror(ctx, m.ID)
			}
		}
		if cursor = list.NextCursor; cursor == "" {
			return
		}
	}
}
