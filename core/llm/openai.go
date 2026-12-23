package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// OpenAI is any server speaking the chat completions protocol: OpenAI, Azure
// OpenAI, Mistral, Groq, Ollama, LM Studio, llama-server on this machine.
type OpenAI struct {
	BaseURL string // up to and excluding /chat/completions
	APIKey  string
	Model   string
	Context int // tokens that fit in one request
	// Token, when set, returns a short-lived bearer token (identity federation).
	Token  func(ctx context.Context) (string, error)
	Header http.Header
	Client *http.Client
	// Azure puts the API version in the query string and the key in api-key.
	AzureVersion string
}

// Name implements Client.
func (o *OpenAI) Name() string { return o.Model }

// Window implements Client.
func (o *OpenAI) Window() int {
	if o.Context == 0 {
		return 100_000
	}
	return o.Context
}

type oaMessage struct {
	Role       string   `json:"role"`
	Content    string   `json:"content"`
	ToolCalls  []oaCall `json:"tool_calls,omitempty"`
	ToolCallID string   `json:"tool_call_id,omitempty"`
}

type oaCall struct {
	Index    int    `json:"index,omitempty"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Complete implements Client.
func (o *OpenAI) Complete(ctx context.Context, r Request) (string, error) {
	body := map[string]any{"messages": []oaMessage{{Role: "system", Content: r.System}, {Role: "user", Content: r.Prompt}}}
	if r.System == "" {
		body["messages"] = []oaMessage{{Role: "user", Content: r.Prompt}}
	}
	if r.MaxTokens > 0 {
		body["max_completion_tokens"] = r.MaxTokens
	}
	if r.Schema != nil {
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "strict": true, "schema": r.Schema}}
	}
	for attempt := 0; ; attempt++ {
		m, err := o.stream(ctx, body, r.OnText)
		if err != nil {
			return "", err
		}
		out := m.Content
		if r.Schema != nil {
			out = trimFence(out)
			if !json.Valid([]byte(out)) {
				if attempt == 0 {
					continue
				}
				return "", ErrBadOutput
			}
		}
		return out, nil
	}
}

func trimFence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = strings.TrimSpace(s[i+len("</think>"):])
	}
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i > 0 {
			s = s[i+1:]
		}
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
	}
	return s
}

// Chat implements Client.
func (o *OpenAI) Chat(ctx context.Context, system string, history []Message, tools []Tool, onText func(string)) (string, error) {
	msgs := []oaMessage{{Role: "system", Content: system}}
	for _, m := range history {
		msgs = append(msgs, oaMessage{Role: m.Role, Content: m.Text})
	}
	body := map[string]any{}
	if len(tools) > 0 {
		var ts []any
		for _, t := range tools {
			ts = append(ts, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
		}
		body["tools"] = ts
	}
	for range maxRounds {
		body["messages"] = msgs
		m, err := o.stream(ctx, body, onText)
		if err != nil {
			return "", err
		}
		if len(m.ToolCalls) == 0 {
			return m.Content, nil
		}
		msgs = append(msgs, *m)
		for _, c := range m.ToolCalls {
			out, err := runTool(ctx, tools, c.Function.Name, json.RawMessage(c.Function.Arguments))
			if err != nil {
				out = "error: " + err.Error()
			}
			msgs = append(msgs, oaMessage{Role: "tool", ToolCallID: c.ID, Content: out})
		}
	}
	return "", fmt.Errorf("llm: no final answer after %d rounds of tools", maxRounds)
}

func (o *OpenAI) post(ctx context.Context, path string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(o.BaseURL, "/") + path
	if o.AzureVersion != "" {
		url += "?api-version=" + o.AzureVersion
	}
	c := o.Client
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Minute}
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		for k, v := range o.Header {
			req.Header[k] = v
		}
		req.Header.Set("Content-Type", "application/json")
		switch {
		case o.Token != nil:
			t, err := o.Token(ctx)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+t)
		case o.APIKey != "" && o.AzureVersion != "":
			req.Header.Set("api-key", o.APIKey)
		case o.APIKey != "":
			req.Header.Set("Authorization", "Bearer "+o.APIKey)
		}
		resp, err := c.Do(req)
		retry := false
		if err == nil {
			if resp.StatusCode == http.StatusOK {
				return resp, nil
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 600))
			resp.Body.Close()
			err = fmt.Errorf("llm: %s: %s", resp.Status, msg)
			retry = resp.StatusCode == 429 || resp.StatusCode >= 500
		} else {
			retry = ctx.Err() == nil
		}
		if !retry || attempt == 3 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		}
	}
}

func (o *OpenAI) stream(ctx context.Context, body map[string]any, onText func(string)) (*oaMessage, error) {
	body["model"] = o.Model
	body["stream"] = true
	resp, err := o.post(ctx, "/chat/completions", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := &oaMessage{Role: "assistant"}
	calls := map[int]*oaCall{}
	finish := ""
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var ev struct {
			Error   *struct{ Message string }
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string
					Refusal   string
					ToolCalls []oaCall `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, fmt.Errorf("llm: %w", err)
		}
		if ev.Error != nil {
			return nil, errors.New("llm: " + ev.Error.Message)
		}
		for _, c := range ev.Choices {
			if c.Delta.Refusal != "" {
				return nil, ErrRefused
			}
			if c.Delta.Content != "" {
				out.Content += c.Delta.Content
				if onText != nil {
					onText(c.Delta.Content)
				}
			}
			for _, d := range c.Delta.ToolCalls {
				t := calls[d.Index]
				if t == nil {
					t = &oaCall{Index: d.Index, Type: "function"}
					calls[d.Index] = t
				}
				if d.ID != "" {
					t.ID = d.ID
				}
				t.Function.Name += d.Function.Name
				t.Function.Arguments += d.Function.Arguments
			}
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	switch finish {
	case "length":
		return nil, ErrTruncated
	case "content_filter":
		return nil, ErrRefused
	case "":
		return nil, errors.New("llm: the connection closed before the answer ended")
	}
	for _, c := range calls {
		out.ToolCalls = append(out.ToolCalls, *c)
	}
	sort.Slice(out.ToolCalls, func(i, j int) bool { return out.ToolCalls[i].Index < out.ToolCalls[j].Index })
	return out, nil
}

// Embed computes the vectors of some texts with an /embeddings endpoint.
func (o *OpenAI) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	resp, err := o.post(ctx, "/embeddings", map[string]any{"model": o.Model, "input": texts})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Data []struct {
			Index     int
			Embedding []float32
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for _, d := range r.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for _, v := range out {
		if v == nil {
			return nil, errors.New("llm: missing embeddings in the answer")
		}
	}
	return out, nil
}
