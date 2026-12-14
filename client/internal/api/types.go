// Package api is the typed client of the backend contract described in
// docs/backend-api.md. Keep the two in sync: every type here mirrors a JSON
// object of the contract.
package api

import "time"

// Meeting statuses as the backend reports them.
const (
	StatusRecording  = "recording"
	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
)

// Me is GET /v1/me.
type Me struct {
	ID       string     `json:"id"`
	Email    string     `json:"email"`
	Name     string     `json:"name"`
	Plan     string     `json:"plan"` // free | pro | team
	Limits   Limits     `json:"limits"`
	Settings MeSettings `json:"settings"`
}

type Limits struct {
	MonthlyMinutes    int `json:"monthly_minutes"` // 0 = unlimited
	UsedMinutes       int `json:"used_minutes"`
	MaxMeetingMinutes int `json:"max_meeting_minutes"`
}

type MeSettings struct {
	DefaultLanguage string `json:"default_language"` // "auto" or BCP 47
	DefaultTemplate string `json:"default_template"`
}

// Participant of a meeting, usually from the calendar.
type Participant struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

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

// Note typed by the user during the meeting.
type Note struct {
	OffsetMs int64  `json:"offset_ms"`
	Text     string `json:"text"`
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

// TimeRef points at a span of the transcript.
type TimeRef struct {
	StartMs int64 `json:"start_ms"`
	EndMs   int64 `json:"end_ms"`
}

// SummaryItem is a key point or a decision.
type SummaryItem struct {
	Text string    `json:"text"`
	Refs []TimeRef `json:"refs"`
}

// ActionItem is a task that came out of the meeting.
type ActionItem struct {
	Text    string       `json:"text"`
	Owner   *Participant `json:"owner,omitempty"`
	DueDate string       `json:"due_date,omitempty"` // YYYY-MM-DD
	Refs    []TimeRef    `json:"refs"`
}

// FollowUpEmail is a draft the user can send.
type FollowUpEmail struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// Summary is GET /v1/meetings/{id}/summary.
type Summary struct {
	MeetingID     string         `json:"meeting_id"`
	Language      string         `json:"language"`
	Template      string         `json:"template"`
	Title         string         `json:"title"`
	Overview      string         `json:"overview"`
	KeyPoints     []SummaryItem  `json:"key_points"`
	Decisions     []SummaryItem  `json:"decisions"`
	ActionItems   []ActionItem   `json:"action_items"`
	FollowUpEmail *FollowUpEmail `json:"follow_up_email,omitempty"`
	GeneratedAt   time.Time      `json:"generated_at"`
}

// Speaker of a transcript segment.
type Speaker struct {
	Label       string       `json:"label"` // "me", "speaker_1", ...
	Track       string       `json:"track"`
	Participant *Participant `json:"participant,omitempty"`
}

// Segment of the transcript.
type Segment struct {
	Speaker Speaker `json:"speaker"`
	StartMs int64   `json:"start_ms"`
	EndMs   int64   `json:"end_ms"`
	Text    string  `json:"text"`
}

// Transcript is GET /v1/meetings/{id}/transcript.
type Transcript struct {
	MeetingID string    `json:"meeting_id"`
	Language  string    `json:"language"`
	Segments  []Segment `json:"segments"`
}

// ErrorBody is the "error" object of every error response.
type ErrorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}
