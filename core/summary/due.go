package summary

import (
	"strings"
	"time"
)

var weekdays = map[string]time.Weekday{}

func init() {
	for _, l := range []string{
		"sunday monday tuesday wednesday thursday friday saturday",
		"domenica lunedì martedì mercoledì giovedì venerdì sabato",
		"domingo lunes martes miércoles jueves viernes sábado",
		"dimanche lundi mardi mercredi jeudi vendredi samedi",
		"sonntag montag dienstag mittwoch donnerstag freitag samstag",
	} {
		for i, w := range strings.Fields(l) {
			weekdays[w] = time.Weekday(i)
		}
	}
}

// due reads the date of an action. Small models often answer with the words
// that were said instead of a date: the plain ones are resolved from the day
// of the meeting, the others are dropped.
func due(s string, day time.Time) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t.Format(time.DateOnly)
	}
	if day.IsZero() {
		return ""
	}
	switch s {
	case "today", "oggi", "hoy", "aujourd'hui", "heute":
		return day.Format(time.DateOnly)
	case "tomorrow", "domani", "mañana", "demain", "morgen":
		return day.AddDate(0, 0, 1).Format(time.DateOnly)
	case "end of the month", "end of month", "fine mese", "fine del mese", "la fine del mese", "fin de mes", "fin du mois", "ende des monats", "monatsende":
		return time.Date(day.Year(), day.Month()+1, 0, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	}
	if w, ok := weekdays[s]; ok {
		n := (int(w) - int(day.Weekday()) + 7) % 7
		if n == 0 {
			n = 7
		}
		return day.AddDate(0, 0, n).Format(time.DateOnly)
	}
	return ""
}
