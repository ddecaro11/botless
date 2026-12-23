package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		var t struct{ Type string }
		_ = json.Unmarshal([]byte(e), &t)
		if t.Type != "" {
			fmt.Fprintf(w, "event: %s\n", t.Type)
		}
		fmt.Fprintf(w, "data: %s\n\n", e)
	}
}

func claudeReply(w http.ResponseWriter, block, delta, stop string) {
	sse(w, `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":`+block+`}`,
		`{"type":"content_block_delta","index":0,"delta":`+delta+`}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"`+stop+`"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`)
}

func echoTool() Tool {
	return Tool{Name: "echo", Description: "d", Schema: Object(map[string]any{"q": Str("q")}), Run: func(_ context.Context, in json.RawMessage) (string, error) {
		var x struct{ Q string }
		_ = json.Unmarshal(in, &x)
		if x.Q == "bad" {
			return "", errors.New("no")
		}
		return "got " + x.Q, nil
	}}
}

func TestClaude(t *testing.T) {
	var bodies []map[string]any
	mode := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		switch {
		case mode == "tools" && len(bodies) == 1:
			claudeReply(w, `{"type":"tool_use","id":"t1","name":"echo","input":{}}`, `{"type":"input_json_delta","partial_json":"{\"q\":\"hi\"}"}`, "tool_use")
		case mode == "refuse":
			claudeReply(w, `{"type":"text","text":""}`, `{"type":"text_delta","text":""}`, "refusal")
		default:
			claudeReply(w, `{"type":"text","text":""}`, `{"type":"text_delta","text":"{\"a\":1}"}`, "end_turn")
		}
	}))
	defer srv.Close()
	c := NewClaude("", true, option.WithBaseURL(srv.URL), option.WithAPIKey("k"))
	out, err := c.Complete(context.Background(), Request{System: "s", Prompt: "p", Schema: Ordered(Props{P("a", Int("n"))}), Deep: true})
	if err != nil || out != `{"a":1}` {
		t.Fatal(out, err)
	}
	b := bodies[0]
	oc, _ := b["output_config"].(map[string]any)
	if b["model"] != DefaultClaude || b["fallbacks"] != "default" || oc["effort"] != "medium" || oc["format"] == nil {
		t.Fatalf("request %v", b)
	}
	if f, _ := json.Marshal(oc["format"]); !strings.Contains(string(f), `"properties":{"a":{"`) {
		t.Fatalf("schema %s", f)
	}
	bodies, mode = nil, "tools"
	var streamed strings.Builder
	out, err = c.Chat(context.Background(), "s", []Message{{"user", "a"}, {"assistant", "b"}, {"user", "c"}}, []Tool{echoTool()}, func(s string) { streamed.WriteString(s) })
	if err != nil || out != `{"a":1}` || streamed.String() != out {
		t.Fatal(out, err, streamed.String())
	}
	msgs := bodies[1]["messages"].([]any)
	if s, _ := json.Marshal(msgs[len(msgs)-1]); !strings.Contains(string(s), "got hi") {
		t.Fatalf("tool result %s", s)
	}
	mode = "refuse"
	if _, err = c.Complete(context.Background(), Request{Prompt: "p"}); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
}

func TestOpenAI(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if r.URL.Path == "/embeddings" {
			_, _ = io.WriteString(w, `{"data":[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), "json_schema"):
			sse(w, "{\"choices\":[{\"delta\":{\"content\":\"```json\\n{\\\"a\\\":1}\\n```\"}}]}", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
		case strings.Contains(string(b), `"role":"tool"`):
			if !strings.Contains(string(b), "error: no") || !strings.Contains(string(b), "got hi") {
				t.Errorf("tool results: %s", b)
			}
			sse(w, `{"choices":[{"delta":{"content":"fine"},"finish_reason":"stop"}]}`, "[DONE]")
		case strings.Contains(string(b), `"tools"`):
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"1","function":{"name":"echo","arguments":"{\"q\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"hi\"}"}},{"index":1,"id":"2","function":{"name":"echo","arguments":"{\"q\":\"bad\"}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]")
		default:
			sse(w, `{"choices":[{"delta":{"content":"half"},"finish_reason":"length"}]}`, "[DONE]")
		}
	}))
	defer srv.Close()
	o := &OpenAI{BaseURL: srv.URL, Model: "m"}
	ctx := context.Background()
	if out, err := o.Complete(ctx, Request{Prompt: "p", Schema: Object(map[string]any{})}); err != nil || out != `{"a":1}` {
		t.Fatal(out, err)
	}
	if out, err := o.Chat(ctx, "s", []Message{{"user", "c"}}, []Tool{echoTool()}, nil); err != nil || out != "fine" {
		t.Fatal(out, err)
	}
	if _, err := o.Complete(ctx, Request{Prompt: "p"}); !errors.Is(err, ErrTruncated) {
		t.Fatal(err)
	}
	if v, err := o.Embed(ctx, []string{"a", "b"}); err != nil || v[0][0] != 1 || v[1][0] != 2 {
		t.Fatal(v, err)
	}
}
