package desk

import (
	"context"
	"errors"
	"net/http"
	"time"

	"botless/client/internal/ondevice"
)

// download in progress, or its last error.
type download struct {
	ID    string `json:"id"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Error string `json:"error,omitempty"`
	stop  context.CancelFunc
}

func (d *Desk) modelRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /local/models", func(w http.ResponseWriter, _ *http.Request) error {
		p, e := d.Core.Policy(), d.Core.Engine
		items := []map[string]any{}
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, kind := range []string{ondevice.KindASR, ondevice.KindLLM} {
			list := e.Catalog.Here(kind)
			best, ok := e.HW.Recommend(list)
			if kind == ondevice.KindASR {
				best, ok = list[0], true
			}
			for _, m := range list {
				x := map[string]any{"id": m.ID, "kind": m.Kind, "name": m.Name, "description": m.Description, "license": m.License, "ram_gb": m.RAM, "size": m.Size(),
					"installed": d.Core.Models.Installed(m), "recommended": ok && m.ID == best.ID, "fits": m.RAM <= e.HW.RAM, "allowed": kind != ondevice.KindLLM || p.AllowsModel(m.ID)}
				if dl := d.downloads[m.ID]; dl != nil {
					x["download"] = *dl
				}
				items = append(items, x)
			}
		}
		return reply(w, map[string]any{"items": items, "hardware": e.HW, "strong": e.HW.Strong(), "ready": e.Ready()})
	})
	h("POST /local/models/{id}", func(w http.ResponseWriter, r *http.Request) error {
		m, ok := d.Core.Engine.Catalog.Find(r.PathValue("id"))
		if !ok || m.Kind != ondevice.KindASR && m.Kind != ondevice.KindLLM {
			return errNotFound
		}
		if m.Kind == ondevice.KindLLM && !d.Core.Policy().AllowsModel(m.ID) {
			return &Problem{"policy_violation", "La tua azienda non consente questo modello."}
		}
		d.install(m)
		return reply(w, nil)
	})
	h("DELETE /local/models/{id}", func(w http.ResponseWriter, r *http.Request) error {
		m, ok := d.Core.Engine.Catalog.Find(r.PathValue("id"))
		if !ok {
			return errNotFound
		}
		d.mu.Lock()
		dl := d.downloads[m.ID]
		delete(d.downloads, m.ID)
		d.mu.Unlock()
		if dl != nil && dl.stop != nil {
			dl.stop()
			return reply(w, nil)
		}
		if busy(d) {
			return &Problem{"busy", "Aspetta la fine della registrazione."}
		}
		d.Core.Engine.Close() // a model in use cannot be deleted on Windows
		if err := d.Core.Models.Remove(m.ID); err != nil {
			return err
		}
		d.EmitState()
		return reply(w, nil)
	})
}

// install downloads a model with what it needs to run.
func (d *Desk) install(m ondevice.Model) {
	all := []ondevice.Model{m}
	need := ondevice.KindSupport
	if m.Kind == ondevice.KindLLM {
		need = ondevice.KindRuntime
	}
	all = append(d.Core.Engine.Catalog.Here(need), all...)
	ctx, stop := context.WithCancel(d.context())
	dl := &download{ID: m.ID, stop: stop}
	for _, x := range all {
		if !d.Core.Models.Installed(x) {
			dl.Total += x.Size()
		}
	}
	d.mu.Lock()
	if old := d.downloads[m.ID]; old != nil && old.stop != nil {
		d.mu.Unlock()
		stop()
		return
	}
	d.downloads[m.ID] = dl
	d.mu.Unlock()
	go func() {
		defer stop()
		base, last := int64(0), time.Time{}
		var err error
		for _, x := range all {
			if d.Core.Models.Installed(x) {
				continue
			}
			err = d.Core.Models.Install(ctx, x, func(done, _ int64) {
				d.mu.Lock()
				dl.Done = base + done
				now := *dl
				d.mu.Unlock()
				if time.Since(last) > 300*time.Millisecond {
					last = time.Now()
					d.Shell.Emit(EventModels, now)
				}
			})
			if err != nil {
				break
			}
			base += x.Size()
		}
		d.mu.Lock()
		dl.stop = nil
		if err == nil {
			delete(d.downloads, m.ID)
		} else if errors.Is(err, context.Canceled) {
			err = nil
		} else {
			dl.Error = "Download non riuscito: riprova. Riprende da dove si era fermato."
		}
		now := *dl
		d.mu.Unlock()
		if err != nil {
			d.Log.Warn("install model", "model", m.ID, "err", err)
		} else {
			d.Core.Audit.Write("model.install", "", m.ID)
		}
		d.Shell.Emit(EventModels, now)
		d.Core.Processor.Kick()
		d.EmitState()
	}()
}
