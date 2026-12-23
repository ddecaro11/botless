// Package meeting holds the JSON types shared by the client, the backend and
// the on-device pipeline. They mirror docs/backend-api.md.
package meeting

import "time"

// Participant of a meeting, usually from the calendar.
type Participant struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// Note typed by the user during the meeting.
type Note struct {
	OffsetMs int64  `json:"offset_ms"`
	Text     string `json:"text"`
}

// TimeRef points at a span of the transcript.
type TimeRef struct {
	StartMs int64 `json:"start_ms"`
	EndMs   int64 `json:"end_ms"`
}

// SummaryItem is a key point, a decision or an entry of a custom section.
type SummaryItem struct {
	Text string    `json:"text"`
	Refs []TimeRef `json:"refs"`
}

// ActionItem is a task that came out of the meeting.
type ActionItem struct {
	Text    string       `json:"text"`
	Owner   *Participant `json:"owner,omitempty"`
	DueDate string       `json:"due_date,omitempty"` // YYYY-MM-DD
	Done    bool         `json:"done,omitempty"`
	Refs    []TimeRef    `json:"refs"`
}

// FollowUpEmail is a draft the user can send.
type FollowUpEmail struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// Section is an extra part of the summary asked for by the template.
type Section struct {
	Title string        `json:"title"`
	Items []SummaryItem `json:"items"`
}

// Summary of a meeting.
type Summary struct {
	MeetingID     string         `json:"meeting_id"`
	Language      string         `json:"language"`
	Template      string         `json:"template"`
	Title         string         `json:"title"`
	Overview      string         `json:"overview"`
	KeyPoints     []SummaryItem  `json:"key_points"`
	Decisions     []SummaryItem  `json:"decisions"`
	ActionItems   []ActionItem   `json:"action_items"`
	Sections      []Section      `json:"sections,omitempty"`
	FollowUpEmail *FollowUpEmail `json:"follow_up_email,omitempty"`
	GeneratedAt   time.Time      `json:"generated_at"`
	// Engine says what wrote the summary: a model id, or "extractive" when no
	// language model was available.
	Engine string `json:"engine,omitempty"`
}

// Speaker of a transcript segment.
type Speaker struct {
	Label       string       `json:"label"` // "me", "speaker_1", ...
	Track       string       `json:"track"`
	Participant *Participant `json:"participant,omitempty"`
}

// Name returns the best human label of the speaker.
func (s Speaker) Name() string {
	if s.Participant != nil {
		if s.Participant.Name != "" {
			return s.Participant.Name
		}
		if s.Participant.Email != "" {
			return s.Participant.Email
		}
	}
	if s.Label == "me" {
		return "Io"
	}
	if n, ok := cutPrefix(s.Label, "speaker_"); ok {
		return "Partecipante " + n
	}
	return s.Label
}

func cutPrefix(s, p string) (string, bool) {
	if len(s) > len(p) && s[:len(p)] == p {
		return s[len(p):], true
	}
	return s, false
}

// Segment of the transcript.
type Segment struct {
	Speaker Speaker `json:"speaker"`
	StartMs int64   `json:"start_ms"`
	EndMs   int64   `json:"end_ms"`
	Text    string  `json:"text"`
}

// Transcript of a meeting.
type Transcript struct {
	MeetingID string    `json:"meeting_id"`
	Language  string    `json:"language"`
	Segments  []Segment `json:"segments"`
}
