package summary

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
)

type fake struct {
	window  int
	prompts []string
	reply   func(n int, prompt string) string
}

func (f *fake) Name() string { return "fake" }
func (f *fake) Window() int  { return f.window }
func (f *fake) Complete(_ context.Context, r llm.Request) (string, error) {
	f.prompts = append(f.prompts, r.Prompt)
	return f.reply(len(f.prompts), r.Prompt), nil
}
func (f *fake) Chat(context.Context, string, []llm.Message, []llm.Tool, func(string)) (string, error) {
	return "", nil
}

func input() Input {
	seg := func(label, text string, at int64) meeting.Segment {
		return meeting.Segment{Speaker: meeting.Speaker{Label: label}, StartMs: at, EndMs: at + 900, Text: text}
	}
	return Input{
		MeetingID: "m1", Title: "Budget", StartedAt: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
		Me:           &meeting.Participant{Name: "Marco Rossi", Email: "marco@example.com"},
		Participants: []meeting.Participant{{Name: "Marco Rossi", Email: "marco@example.com"}, {Name: "Giulia Verdi", Email: "giulia@example.com"}},
		Transcript: meeting.Transcript{Language: "it", Segments: []meeting.Segment{
			seg("me", "Ciao Giulia, partiamo dal budget del prossimo trimestre.", 0),
			seg("speaker_1", "Abbiamo deciso di aumentare il budget del dieci per cento.", 1000),
			seg("speaker_1", "Mando la bozza entro venerdì.", 2000),
		}},
		Template: Find("sales"),
	}
}

func TestReferencesAreVerified(t *testing.T) {
	f := &fake{window: 100000, reply: func(int, string) string {
		return `{"title":"Budget Q2","language":"it","overview":"Incontro sul budget.","key_points":[{"text":"Si parla di budget","lines":[1,99,1]}],
		"decisions":[{"text":"Budget +10%","lines":[2]},{"text":"Inventata","lines":[42]}],
		"action_items":[{"text":"Mandare la bozza","owner":"Giulia","due_date":"2026-03-06","lines":[3]},{"text":"Senza prove","owner":"me","due_date":"","lines":[]},{"text":"Rivedere","owner":"speaker_1","due_date":"venerdì","lines":[3]}],
		"sections":[{"title":"Obiezioni","items":[]},{"title":"budget e tempi","items":[{"text":"+10%","lines":[2]}]},{"title":"Mai chiesta","items":[{"text":"x","lines":[1]}]}],
		"follow_up_email":{"subject":"Budget","body":"Ciao Giulia"},"speakers":[{"label":"speaker_1","name":"Giulia Verdi"},{"label":"me","name":"Giulia Verdi"},{"label":"speaker_2","name":"Nessuno"}]}`
	}}
	r, err := Write(context.Background(), f, input())
	if err != nil {
		t.Fatal(err)
	}
	s := r.Summary
	if len(s.Decisions) != 1 || len(s.ActionItems) != 2 || len(s.KeyPoints[0].Refs) != 1 {
		t.Fatalf("unsupported statements kept: %+v", s)
	}
	if a := s.ActionItems[0]; a.Owner == nil || a.Owner.Email != "giulia@example.com" || a.DueDate != "2026-03-06" || a.Refs[0].StartMs != 2000 {
		t.Errorf("action %+v", a)
	}
	if a := s.ActionItems[1]; a.Owner == nil || a.Owner.Email != "giulia@example.com" || a.DueDate != "2026-03-06" {
		t.Errorf("action %+v", a)
	}
	if len(s.Sections) != 1 || s.Sections[0].Title != "Budget e tempi" {
		t.Errorf("sections %+v", s.Sections)
	}
	if len(r.Speakers) != 1 || r.Speakers["speaker_1"].Email != "giulia@example.com" {
		t.Errorf("speakers %+v", r.Speakers)
	}
	md := Markdown(s, time.Time{})
	if !strings.Contains(md, "- [ ] Mandare la bozza — Giulia Verdi (entro 2026-03-06)") {
		t.Error(md)
	}
}

func TestLongMeetingIsMerged(t *testing.T) {
	in := input()
	for i := range 200 {
		in.Transcript.Segments = append(in.Transcript.Segments, meeting.Segment{Speaker: meeting.Speaker{Label: "me"}, StartMs: int64(3000 + i*1000), EndMs: int64(3900 + i*1000), Text: strings.Repeat("parola ", 20)})
	}
	f := &fake{window: 6000}
	f.reply = func(n int, p string) string {
		line := 1
		if strings.Contains(p, "<parts>") {
			line = 203
		}
		b, _ := json.Marshal(map[string]any{"title": "T", "language": "it", "overview": "o", "key_points": []any{}, "decisions": []any{map[string]any{"text": fmt.Sprint("d", n), "lines": []int{line}}}})
		return string(b)
	}
	r, err := Write(context.Background(), f, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.prompts) < 3 || !strings.Contains(f.prompts[1], "part 2 of") || !strings.Contains(f.prompts[len(f.prompts)-1], "<parts>") {
		t.Fatalf("%d requests", len(f.prompts))
	}
	if len(r.Summary.Decisions) != 1 || r.Summary.Decisions[0].Refs[0].StartMs != 202000-0 {
		t.Fatalf("%+v", r.Summary.Decisions)
	}
}

func TestExtractiveAndEmpty(t *testing.T) {
	r, err := Write(context.Background(), nil, input())
	if err != nil {
		t.Fatal(err)
	}
	if s := r.Summary; s.Engine != "extractive" || len(s.Decisions) != 1 || len(s.ActionItems) != 1 || len(s.KeyPoints) == 0 {
		t.Fatalf("%+v", s)
	}
	in := input()
	in.Transcript.Segments = nil
	f := &fake{window: 1000, reply: func(int, string) string { t.Error("asked the model about silence"); return "{}" }}
	if r, err = Write(context.Background(), f, in); err != nil || r.Summary.Title != "Budget" || r.Summary.KeyPoints == nil {
		t.Fatalf("%+v %v", r, err)
	}
}
