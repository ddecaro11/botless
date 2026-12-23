package desk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"botless/client/internal/archive"
	"botless/client/internal/config"
	"botless/client/internal/recorder"

	"github.com/ddecaro11/botless/core/summary"
)

// Handler serves the API of the interface: /v1 is the one of the backend with
// the meetings of this computer added, /local is this computer.
func (d *Desk) Handler() http.Handler {
	m := http.NewServeMux()
	h := func(pattern string, f func(http.ResponseWriter, *http.Request) error) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				fail(w, err)
			}
		})
	}
	d.libraryRoutes(h)
	d.modelRoutes(h)
	d.mediaRoutes(h)
	d.chatRoutes(h)

	h("GET /local/state", func(w http.ResponseWriter, _ *http.Request) error { return reply(w, d.State()) })
	do := func(pattern string, f func(ctx context.Context) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if err := f(r.Context()); err != nil {
				return err
			}
			return reply(w, d.State())
		})
	}
	do("POST /local/signin", d.SignIn)
	do("POST /local/signout", func(ctx context.Context) error {
		err := d.Core.SignOut(ctx)
		d.mu.Lock()
		d.agenda = nil
		d.mu.Unlock()
		d.EmitState()
		return err
	})
	do("POST /local/recording/stop", func(context.Context) error { return d.StopRecording() })
	do("POST /local/recording/pause", func(context.Context) error { defer d.EmitState(); return d.Core.Recorder.Pause() })
	do("POST /local/recording/resume", func(context.Context) error { defer d.EmitState(); return d.Core.Recorder.Resume() })
	do("POST /local/recording/discard", d.Discard)
	do("POST /local/detected/dismiss", func(context.Context) error {
		d.mu.Lock()
		d.detected = nil
		d.mu.Unlock()
		d.EmitState()
		return nil
	})
	h("POST /local/recording", func(w http.ResponseWriter, r *http.Request) error {
		var in Start
		if err := decode(r, &in); err != nil {
			return err
		}
		if err := d.StartRecording(in); err != nil {
			return err
		}
		return reply(w, d.State())
	})
	h("POST /local/recording/note", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ Text string }
		if err := decode(r, &in); err != nil {
			return err
		}
		if err := d.Core.Recorder.AddNote(in.Text); err != nil {
			return err
		}
		return reply(w, nil)
	})
	h("POST /local/recording/forget", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ Minutes float64 }
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Minutes <= 0 || in.Minutes > 24*60 {
			return &Problem{"invalid_request", "Indica quanti minuti cancellare."}
		}
		id := d.Core.Recorder.Status().MeetingID
		if err := d.Core.Recorder.Forget(time.Duration(in.Minutes * float64(time.Minute))); err != nil {
			return err
		}
		d.Core.Audit.Write("recording.forget", id, "")
		d.Shell.Emit(EventLive, map[string]string{})
		return reply(w, nil)
	})
	h("PATCH /local/config", d.patchConfig)
	h("DELETE /local/pending/{id}", func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if id == d.Core.Recorder.Status().MeetingID {
			return &Problem{"busy", "La riunione è in corso."}
		}
		m, err := d.Core.Spool.Meeting(id)
		if err != nil {
			return errNotFound
		}
		if err := d.Core.Spool.DeleteMeeting(id); err != nil {
			return err
		}
		if m.ServerID != "" && !m.Local {
			_ = d.Core.API.DeleteMeeting(r.Context(), m.ServerID)
		}
		d.Core.Audit.Write("meeting.delete", id, "")
		d.EmitState()
		return reply(w, nil)
	})
	h("POST /local/pending/{id}/retry", func(w http.ResponseWriter, r *http.Request) error {
		if err := d.Retry(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		return reply(w, nil)
	})
	h("POST /local/copy", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ Text string }
		if err := decode(r, &in); err != nil {
			return err
		}
		if !d.Shell.Copy(in.Text) {
			return &Problem{"unavailable", "Non riesco a scrivere negli appunti."}
		}
		return reply(w, nil)
	})
	h("POST /local/open", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ URL string }
		if err := decode(r, &in); err != nil {
			return err
		}
		if strings.HasPrefix(in.URL, "/") { // a page of the backend
			in.URL = d.Core.API.BaseURL + in.URL
		}
		u, err := url.Parse(in.URL)
		if err != nil || !slices.Contains([]string{"https", "http", "mailto"}, u.Scheme) {
			return &Problem{"invalid_request", "Link non valido."}
		}
		if err := d.Shell.OpenURL(in.URL); err != nil {
			return err
		}
		return reply(w, nil)
	})
	h("POST /local/join", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			ID string `json:"event_id"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		d.mu.Lock()
		i := slices.IndexFunc(d.agenda, func(e Event) bool { return e.ID == in.ID })
		var e Event
		if i >= 0 {
			e = d.agenda[i]
		}
		d.mu.Unlock()
		if i < 0 {
			return errNotFound
		}
		d.Join(e)
		return reply(w, nil)
	})
	h("GET /local/audit", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		return d.Core.Audit.Copy(w)
	})
	h("/local/", func(http.ResponseWriter, *http.Request) error { return errNotFound })

	h("/v1/", d.proxy)
	return m
}

var errNotFound = &Problem{"not_found", "Non trovato."}

var statuses = map[string]int{"not_found": 404, "unauthorized": 401, "signed_out": 401, "invalid_request": 400, "policy_violation": 403, "outdated": 403, "internal": 500, "unavailable": 503, "offline": 503, "llm_error": 503}

func fail(w http.ResponseWriter, err error) {
	p := Friendly(err)
	status := statuses[p.Code]
	if status == 0 {
		status = 409
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": p.Code, "message": p.Message}})
}

func reply(w http.ResponseWriter, v any) error {
	if v == nil {
		v = map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	return json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return &Problem{"invalid_request", "Richiesta non valida."}
	}
	return nil
}

// SignIn opens the browser and waits for the user to finish there.
func (d *Desk) SignIn(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := d.Core.Auth.Login(ctx, d.Shell.OpenURL); err != nil {
		return err
	}
	if err := d.Core.Refresh(ctx); err != nil {
		return err
	}
	d.Core.Audit.Write("account.signin", "", "")
	d.Core.Uploader.Kick() // meetings recorded while signed out can go now
	go d.LoadCalendar(d.context())
	d.Shell.Show()
	d.EmitState()
	return nil
}

func (d *Desk) patchConfig(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	before, next := d.Core.Config(), d.Core.Config()
	var secret struct {
		Key *string `json:"custom_llm_key"`
	}
	if json.Unmarshal(body, &next) != nil || json.Unmarshal(body, &secret) != nil {
		return &Problem{"invalid_request", "Impostazioni non valide."}
	}
	p := d.Core.Policy()
	switch {
	case !slices.Contains([]string{"auto", "local", "cloud"}, next.Processing):
		return &Problem{"invalid_request", "Scelta di elaborazione non valida."}
	case next.MarkdownDir != "" && p.DisableFolders, next.Dictation && p.DisableDictate, next.LLM == "custom" && p.DisableCustom:
		return &Problem{"policy_violation", "La tua azienda ha disattivato questa funzione."}
	}
	if next.LLM == "custom" && next.CustomURL != "" {
		u, err := url.Parse(next.CustomURL)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return &Problem{"invalid_request", "Indirizzo del modello non valido."}
		}
		next.CustomURL = strings.TrimSuffix(next.CustomURL, "/")
	}
	if secret.Key != nil {
		if err := d.Core.SetCustomKey(*secret.Key); err != nil {
			return err
		}
	}
	if next.AutoStart != before.AutoStart {
		if err := d.Shell.SetAutoStart(next.AutoStart); err != nil {
			return &Problem{"unavailable", "Il sistema non ha permesso di cambiare l'avvio automatico."}
		}
	}
	if err := d.Core.SetConfig(func(c *config.Config) { *c = next }); err != nil {
		return err
	}
	if next.Dictation != before.Dictation || next.DictateKey != before.DictateKey {
		if err := d.applyShortcut(); err != nil {
			_ = d.Core.SetConfig(func(c *config.Config) { c.Dictation, c.DictateKey = false, before.DictateKey })
			d.EmitState()
			return &Problem{"unavailable", "Questa combinazione di tasti non è disponibile: provane un'altra."}
		}
	}
	if next.MarkdownDir != "" && next.MarkdownDir != before.MarkdownDir {
		go d.mirrorAll(d.context())
	}
	d.EmitState()
	return reply(w, d.State())
}

// ---- backend ----

// proxy sends a request to the backend as the signed-in user.
func (d *Desk) proxy(w http.ResponseWriter, r *http.Request) error {
	token, err := d.Core.Auth.Token(r.Context())
	if err != nil {
		return err
	}
	target, err := url.Parse(d.Core.API.BaseURL)
	if err != nil {
		return err
	}
	status := 0
	p := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(q *httputil.ProxyRequest) {
			q.SetURL(target)
			q.Out.Header = http.Header{"Authorization": {"Bearer " + token}, "User-Agent": {d.Core.API.UserAgent}}
			for _, k := range []string{"Content-Type", "Accept"} {
				if v := r.Header.Get(k); v != "" {
					q.Out.Header.Set(k, v)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error { status = resp.StatusCode; return nil },
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				d.Log.Warn("backend unreachable", "err", err)
				fail(w, &Problem{"offline", "Botless non riesce a raggiungere il server. Controlla la connessione."})
			}
		},
	}
	p.ServeHTTP(w, r)
	if status >= 200 && status < 300 && r.Method != http.MethodGet {
		d.changed(r)
	}
	return nil
}

// changed follows a write on the backend with what depends on it here.
func (d *Desk) changed(r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 {
		return
	}
	id := ""
	if len(parts) > 2 {
		id = parts[2]
	}
	go func() {
		ctx, cancel := context.WithTimeout(d.context(), time.Minute)
		defer cancel()
		switch parts[1] {
		case "me", "dictionary", "templates", "workspace":
			if err := d.Core.Refresh(ctx); err == nil {
				d.EmitState()
			}
		case "connections":
			d.LoadCalendar(ctx)
		case "meetings":
			if r.Method == http.MethodDelete && len(parts) == 3 {
				d.library.forget(id)
				return
			}
			d.refreshCopy(ctx, id)
			d.mirror(ctx, id)
		case "notes":
			if id != "" {
				d.library.note(ctx, id, r.Method == http.MethodDelete)
			} else {
				d.library.newNotes(ctx)
			}
		}
	}()
}

// fetch makes a request to the backend and returns the answer as it is.
func (d *Desk) fetch(r *http.Request) ([]byte, error) {
	var out []byte
	err := d.Core.API.Do(r.Context(), http.MethodGet, r.URL.RequestURI(), nil, &out)
	return out, err
}

// refreshCopy brings the changes made to the synced text back to this computer.
func (d *Desk) refreshCopy(ctx context.Context, id string) {
	rec, err := d.Core.Archive.Get(id)
	if err != nil || rec.RemoteID == "" {
		return
	}
	m, err := d.Core.API.GetMeeting(ctx, id)
	if err != nil {
		return
	}
	s, err1 := d.Core.API.GetSummary(ctx, id)
	t, err2 := d.Core.API.GetTranscript(ctx, id)
	if err1 != nil || err2 != nil {
		return
	}
	_, _ = d.Core.Archive.Update(id, func(x *archive.Record) error {
		x.Title, x.Summary, x.Transcript = m.Title, *s, *t
		return nil
	})
}

func busy(d *Desk) bool { return d.Core.Recorder.Status().State != recorder.StateIdle }

// template of the user, by id.
func (d *Desk) template(id string) summary.Template { return d.Core.Personal().Template(id) }
