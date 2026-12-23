// Package api is the typed client of the backend contract described in
// docs/backend-api.md. Keep the two in sync: every type here mirrors a JSON
// object of the contract.
package api

import (
	"time"

	"botless/client/internal/policy"

	"github.com/ddecaro11/botless/core/meeting"
)

// Meeting statuses as the backend reports them.
const (
	StatusRecording  = "recording"
	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
)

// Me is GET /v1/me.
type Me struct {
	ID        string        `json:"id"`
	Email     string        `json:"email"`
	Name      string        `json:"name"`
	Plan      string        `json:"plan"` // free | pro | team
	Limits    Limits        `json:"limits"`
	Workspace *Workspace    `json:"workspace,omitempty"`
	Policy    policy.Policy `json:"policy"`
	Settings  MeSettings    `json:"settings"`
}

// Workspace is the team of the user.
type Workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type Limits struct {
	MonthlyMinutes    int `json:"monthly_minutes"` // 0 = unlimited
	UsedMinutes       int `json:"used_minutes"`
	MaxMeetingMinutes int `json:"max_meeting_minutes"`
}

type MeSettings struct {
	DefaultLanguage string `json:"default_language"` // "auto" or BCP 47
	DefaultTemplate string `json:"default_template"`
	SummaryLanguage string `json:"summary_language"`
	Voiceprints     bool   `json:"voiceprints"`
}

// Types shared with the backend.
type (
	Participant = meeting.Participant
	Note        = meeting.Note
	Summary     = meeting.Summary
	Transcript  = meeting.Transcript
)

// AudioFormat declares what the chunks will contain.
type AudioFormat struct {
	Codec      string   `json:"codec"`     // "pcm_s16le"
	Container  string   `json:"container"` // "wav"
	SampleRate int      `json:"sample_rate"`
	Channels   int      `json:"channels"`
	Tracks     []string `json:"tracks"` // ["mic","system"]
}

// CreateMeetingRequest is POST /v1/meetings.
type CreateMeetingRequest struct {
	ClientMeetingID string        `json:"client_meeting_id"`
	Title           string        `json:"title"`
	StartedAt       time.Time     `json:"started_at"`
	Platform        string        `json:"platform"`  // zoom | google_meet | teams | webex | slack | in_person | other
	Detection       string        `json:"detection"` // auto | manual
	LanguageHint    string        `json:"language_hint"`
	Template        string        `json:"template"`
	CalendarEventID string        `json:"calendar_event_id,omitempty"`
	Participants    []Participant `json:"participants,omitempty"`
	Audio           AudioFormat   `json:"audio"`
}

// UploadPolicy tells the client how to send chunks.
type UploadPolicy struct {
	ChunkSeconds  int   `json:"chunk_seconds"`
	MaxChunkBytes int64 `json:"max_chunk_bytes"`
}

// Meeting is the backend's view of a meeting.
type Meeting struct {
	ID              string        `json:"id"`
	ClientMeetingID string        `json:"client_meeting_id"`
	Title           string        `json:"title"`
	Status          string        `json:"status"`
	Platform        string        `json:"platform"`
	Language        string        `json:"language,omitempty"`
	StartedAt       time.Time     `json:"started_at"`
	EndedAt         *time.Time    `json:"ended_at,omitempty"`
	DurationMs      int64         `json:"duration_ms"`
	Progress        *Progress     `json:"progress,omitempty"`
	Upload          *UploadPolicy `json:"upload,omitempty"`
	Error           *ErrorBody    `json:"error,omitempty"`
}

// Progress is reported while status is "processing".
type Progress struct {
	Stage   string `json:"stage"`   // waiting_for_chunks | transcribing | summarizing
	Percent int    `json:"percent"` // 0-100, best effort
}

// ChunkAck is the response to a chunk upload.
type ChunkAck struct {
	Track     string `json:"track"`
	Seq       int    `json:"seq"`
	Duplicate bool   `json:"duplicate"`
}

// FinalizeRequest is POST /v1/meetings/{id}/finalize.
type FinalizeRequest struct {
	EndedAt    time.Time      `json:"ended_at"`
	DurationMs int64          `json:"duration_ms"`
	LastSeq    map[string]int `json:"last_seq"`
	Notes      []Note         `json:"notes,omitempty"`
}

// MeetingList is GET /v1/meetings.
type MeetingList struct {
	Items      []Meeting `json:"items"`
	NextCursor string    `json:"next_cursor,omitempty"`
}

// ErrorBody is the "error" object of every error response.
type ErrorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}
