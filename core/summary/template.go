package summary

import (
	"errors"
	"strings"
)

// Section a template adds to the summary.
type Section struct {
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
}

// Template adapts the summary to a kind of meeting.
type Template struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Instructions string    `json:"instructions"`
	Sections     []Section `json:"sections"`
	BuiltIn      bool      `json:"built_in"`
}

// BuiltIn templates.
var BuiltIn = []Template{
	{ID: "general", Name: "Generale", BuiltIn: true,
		Instructions: "A general meeting. Cover every topic discussed, in the order it came up."},
	{ID: "one_on_one", Name: "1:1", BuiltIn: true,
		Instructions: "A one-to-one between a manager and a report, or between peers. Keep a respectful, private tone.",
		Sections: []Section{
			{"Come sta andando", "How the person feels about their work: wins, frustrations, workload"},
			{"Feedback", "Feedback given in either direction"},
			{"Crescita", "Goals, career and learning topics"},
			{"Ostacoli", "What is blocking the person and the help requested"},
		}},
	{ID: "standup", Name: "Stand-up", BuiltIn: true,
		Instructions: "A short team stand-up. Be very concise; group by person.",
		Sections: []Section{
			{"Fatto", "What each person completed, starting with the person's name"},
			{"In corso", "What each person works on next, starting with the person's name"},
			{"Blocchi", "Blockers, with who can remove them"},
		}},
	{ID: "sales", Name: "Vendita", BuiltIn: true,
		Instructions: "A sales call with a prospect or customer. Report figures, dates and names exactly.",
		Sections: []Section{
			{"Esigenze del cliente", "Problems and goals the customer stated"},
			{"Obiezioni", "Objections and concerns, with the answer given"},
			{"Budget e tempi", "Budget, pricing discussed, timeline"},
			{"Chi decide", "Decision makers and the buying process"},
			{"Concorrenti", "Competitors or alternatives mentioned"},
			{"Prossimi passi", "Agreed next steps in the deal"},
		}},
	{ID: "interview", Name: "Colloquio", BuiltIn: true,
		Instructions: "A job interview. Report what the candidate said without judging or recommending a hiring decision, and leave out health, family, religion, politics and other protected matters.",
		Sections: []Section{
			{"Esperienza", "Relevant experience the candidate described"},
			{"Competenze", "Skills shown, with the example given"},
			{"Motivazione", "Why the candidate is interested and what they look for"},
			{"Domande del candidato", "Questions the candidate asked and the answers"},
			{"Condizioni", "Availability, salary expectations, location"},
		}},
}

// Find returns the built-in template with that id, or the general one.
func Find(id string) Template {
	for _, t := range BuiltIn {
		if t.ID == id {
			return t
		}
	}
	return BuiltIn[0]
}

// Validate checks a custom template.
func (t Template) Validate() error {
	switch {
	case strings.TrimSpace(t.Name) == "" || len(t.Name) > 80:
		return errors.New("il nome del template è obbligatorio (massimo 80 caratteri)")
	case len(t.Instructions) > 4000:
		return errors.New("le istruzioni superano i 4000 caratteri")
	case len(t.Sections) > 20:
		return errors.New("al massimo 20 sezioni")
	}
	for _, s := range t.Sections {
		if strings.TrimSpace(s.Title) == "" || len(s.Title) > 80 || len(s.Prompt) > 1000 {
			return errors.New("ogni sezione richiede un titolo (massimo 80 caratteri) e una descrizione di al massimo 1000")
		}
	}
	return nil
}
