package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// TokenSource supplies access tokens.
type TokenSource interface {
	// Token returns a valid access token, refreshing it if it is about to expire.
	Token(ctx context.Context) (string, error)
	// Refresh forces a refresh after the backend rejected the current token.
	Refresh(ctx context.Context) (string, error)
}

// Error is a non-2xx response.
type Error struct {
	Status     int
	Body       ErrorBody
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	return fmt.Sprintf("api: %d %s: %s", e.Status, e.Body.Code, e.Body.Message)
}

// Retryable reports whether the same request may succeed later.
func (e *Error) Retryable() bool {
	return e.Body.Retryable || e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// IsCode reports whether err is an API error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Body.Code == code
}

// Client talks to the backend.
type Client struct {
	BaseURL   string // e.g. https://api.example.eu
	HTTP      *http.Client
	Tokens    TokenSource
	UserAgent string
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

type request struct {
	method      string
	path        string
	body        []byte
	contentType string
	header      http.Header
}

func (c *Client) do(ctx context.Context, r request, out any) (int, error) {
	status, err := c.once(ctx, r, out, false)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized && c.Tokens != nil {
		return c.once(ctx, r, out, true)
	}
	return status, err
}

func (c *Client) once(ctx context.Context, r request, out any, refresh bool) (int, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, c.BaseURL+r.path, bytes.NewReader(r.body))
	if err != nil {
		return 0, err
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	req.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if c.Tokens != nil {
		var tok string
		if refresh {
			tok, err = c.Tokens.Refresh(ctx)
		} else {
			tok, err = c.Tokens.Token(ctx)
		}
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		var envelope struct {
			Error ErrorBody `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code != "" {
			e.Body = envelope.Error
		} else {
			e.Body = ErrorBody{Code: "http_" + strconv.Itoa(resp.StatusCode), Message: http.StatusText(resp.StatusCode)}
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		return resp.StatusCode, e
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = body
		return resp.StatusCode, nil
	}
	if out != nil && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("api: decode %s %s: %w", r.method, r.path, err)
		}
	}
	return resp.StatusCode, nil
}

func jsonRequest(method, path string, in any) (request, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return request{}, err
	}
	return request{method: method, path: path, body: b, contentType: "application/json"}, nil
}

// Me returns the signed-in user.
func (c *Client) Me(ctx context.Context) (*Me, error) {
	var out Me
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/v1/me"}, &out)
	return &out, err
}

// CreateMeeting registers a meeting. It is idempotent on ClientMeetingID:
// repeating it returns the meeting created the first time.
func (c *Client) CreateMeeting(ctx context.Context, in CreateMeetingRequest) (*Meeting, error) {
	r, err := jsonRequest(http.MethodPost, "/v1/meetings", in)
	if err != nil {
		return nil, err
	}
	var out Meeting
	_, err = c.do(ctx, r, &out)
	return &out, err
}

// UploadChunk sends one chunk. It is idempotent on (meeting, track, seq).
func (c *Client) UploadChunk(ctx context.Context, meetingID, track string, seq int, startMs, durationMs int64, wav []byte) (*ChunkAck, error) {
	sum := sha256.Sum256(wav)
	h := http.Header{}
	h.Set("X-Chunk-Start-Ms", strconv.FormatInt(startMs, 10))
	h.Set("X-Chunk-Duration-Ms", strconv.FormatInt(durationMs, 10))
	h.Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
	path := fmt.Sprintf("/v1/meetings/%s/tracks/%s/chunks/%d", url.PathEscape(meetingID), url.PathEscape(track), seq)
	var out ChunkAck
	_, err := c.do(ctx, request{method: http.MethodPut, path: path, body: wav, contentType: "audio/wav", header: h}, &out)
	return &out, err
}

// Finalize declares the recording complete.
func (c *Client) Finalize(ctx context.Context, meetingID string, in FinalizeRequest) (*Meeting, error) {
	r, err := jsonRequest(http.MethodPost, "/v1/meetings/"+url.PathEscape(meetingID)+"/finalize", in)
	if err != nil {
		return nil, err
	}
	var out Meeting
	_, err = c.do(ctx, r, &out)
	return &out, err
}

// GetMeeting returns the meeting and its processing status.
func (c *Client) GetMeeting(ctx context.Context, meetingID string) (*Meeting, error) {
	var out Meeting
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/v1/meetings/" + url.PathEscape(meetingID)}, &out)
	return &out, err
}

// ListMeetings returns the user's meetings, newest first.
func (c *Client) ListMeetings(ctx context.Context, limit int, cursor string) (*MeetingList, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	path := "/v1/meetings"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out MeetingList
	_, err := c.do(ctx, request{method: http.MethodGet, path: path}, &out)
	return &out, err
}

// GetSummary returns the summary of a ready meeting.
func (c *Client) GetSummary(ctx context.Context, meetingID string) (*Summary, error) {
	var out Summary
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/v1/meetings/" + url.PathEscape(meetingID) + "/summary"}, &out)
	return &out, err
}

// GetTranscript returns the transcript of a ready meeting.
func (c *Client) GetTranscript(ctx context.Context, meetingID string) (*Transcript, error) {
	var out Transcript
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/v1/meetings/" + url.PathEscape(meetingID) + "/transcript"}, &out)
	return &out, err
}

// DeleteMeeting deletes the meeting with its audio, transcript and summary.
func (c *Client) DeleteMeeting(ctx context.Context, meetingID string) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: "/v1/meetings/" + url.PathEscape(meetingID)}, nil)
	return err
}

// Redact deletes a span of a meeting.
func (c *Client) Redact(ctx context.Context, meetingID string, fromMs, toMs int64) error {
	r, err := jsonRequest(http.MethodPost, "/v1/meetings/"+url.PathEscape(meetingID)+"/redact", map[string]int64{"from_ms": fromMs, "to_ms": toMs})
	if err == nil {
		_, err = c.do(ctx, r, nil)
	}
	return err
}

// Do makes any other call of the API; in and out may be nil. An out of type
// *[]byte receives the body as it is.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	r := request{method: method, path: path}
	if in != nil {
		var err error
		if r, err = jsonRequest(method, path, in); err != nil {
			return err
		}
	}
	_, err := c.do(ctx, r, out)
	return err
}

// Raw sends a body of another type.
func (c *Client) Raw(ctx context.Context, method, path, contentType string, body []byte, out any) error {
	_, err := c.do(ctx, request{method: method, path: path, body: body, contentType: contentType}, out)
	return err
}
