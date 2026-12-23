package summary

import (
	"fmt"
	"strings"
	"time"

	"github.com/ddecaro11/botless/core/meeting"
)

type words struct{ points, decisions, actions, due, email string }

var titles = map[string]words{
	"it": {"Punti chiave", "Decisioni", "Azioni", "entro", "Email di follow-up"},
	"en": {"Key points", "Decisions", "Action items", "by", "Follow-up email"},
	"es": {"Puntos clave", "Decisiones", "Acciones", "antes del", "Correo de seguimiento"},
	"fr": {"Points clés", "Décisions", "Actions", "avant le", "E-mail de suivi"},
	"de": {"Kernpunkte", "Entscheidungen", "Aufgaben", "bis", "Follow-up-E-Mail"},
}

// Markdown renders a summary for copying, sharing and exports.
func Markdown(s meeting.Summary, started time.Time) string {
	w, ok := titles[s.Language]
	if !ok {
		w = titles["it"]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", s.Title)
	if !started.IsZero() {
		fmt.Fprintf(&b, "_%s_\n\n", started.Format("02/01/2006 15:04"))
	}
	if s.Overview != "" {
		fmt.Fprintf(&b, "%s\n", s.Overview)
	}
	list := func(title string, items []meeting.SummaryItem) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		for _, i := range items {
			fmt.Fprintf(&b, "- %s\n", i.Text)
		}
	}
	list(w.points, s.KeyPoints)
	list(w.decisions, s.Decisions)
	if len(s.ActionItems) > 0 {
		fmt.Fprintf(&b, "\n## %s\n\n", w.actions)
		for _, a := range s.ActionItems {
			box := " "
			if a.Done {
				box = "x"
			}
			fmt.Fprintf(&b, "- [%s] %s", box, a.Text)
			if a.Owner != nil {
				if a.Owner.Name != "" {
					fmt.Fprintf(&b, " — %s", a.Owner.Name)
				} else {
					fmt.Fprintf(&b, " — %s", a.Owner.Email)
				}
			}
			if a.DueDate != "" {
				fmt.Fprintf(&b, " (%s %s)", w.due, a.DueDate)
			}
			b.WriteByte('\n')
		}
	}
	for _, sec := range s.Sections {
		list(sec.Title, sec.Items)
	}
	return b.String()
}
