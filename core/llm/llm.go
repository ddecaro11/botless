// Package llm is the small surface Botless needs from language models: answer
// in JSON following a schema, answer in text, call tools.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
)

// Errors every provider maps its failures to.
var (
	ErrRefused   = errors.New("llm: the model declined the request")
	ErrTruncated = errors.New("llm: the answer was cut off")
	ErrBadOutput = errors.New("llm: the answer does not follow the schema")
)

// Request is one question to a model.
type Request struct {
	System string
	Prompt string
	// Schema, when set, is a JSON schema the answer must follow.
	Schema    map[string]any
	MaxTokens int
	// Deep asks for more reasoning; summaries use it, quick answers do not.
	Deep bool
	// OnText receives the answer as it is written (text answers only).
	OnText func(string)
}

// Tool the model may call.
type Tool struct {
	Name, Description string
	Schema            map[string]any // JSON schema of an object
	Run               func(ctx context.Context, input json.RawMessage) (string, error)
}

// Message of a conversation.
type Message struct {
	Role string `json:"role"` // user | assistant
	Text string `json:"text"`
}

// Client talks to a model.
type Client interface {
	Name() string
	// Window is how many tokens of input fit comfortably in one request.
	Window() int
	Complete(ctx context.Context, r Request) (string, error)
	// Chat continues a conversation, running tools until the final answer.
	Chat(ctx context.Context, system string, history []Message, tools []Tool, onText func(string)) (string, error)
}

// maxRounds bounds the tool loop of Chat.
const maxRounds = 12

// Prop is a named property of an object.
type Prop struct {
	Name   string
	Schema any
}

// P is a shorthand for a Prop.
func P(name string, schema any) Prop { return Prop{Name: name, Schema: schema} }

// Props keeps the order in the JSON: models write the fields in that order, and
// small ones do better when, say, an action comes before its owner.
type Props []Prop

// MarshalJSON implements json.Marshaler.
func (p Props) MarshalJSON() ([]byte, error) {
	b := []byte{'{'}
	for i, x := range p {
		if i > 0 {
			b = append(b, ',')
		}
		k, err := json.Marshal(x.Name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(x.Schema)
		if err != nil {
			return nil, err
		}
		b = append(append(append(b, k...), ':'), v...)
	}
	return append(b, '}'), nil
}

// Ordered is Object with the properties in the given order.
func Ordered(props Props) map[string]any {
	req := make([]string, len(props))
	for i, p := range props {
		req[i] = p.Name
	}
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

// Object builds the schema of an object whose properties are all required.
func Object(props map[string]any) map[string]any {
	req := make([]string, 0, len(props))
	for k := range props {
		req = append(req, k)
	}
	sort.Strings(req)
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

// Array of items.
func Array(items any) map[string]any { return map[string]any{"type": "array", "items": items} }

// Str is a described string.
func Str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// Int is a described integer.
func Int(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

// Tokens estimates how many tokens a text takes. It errs on the high side,
// which is what splitting needs.
func Tokens(s string) int { return len(s)/3 + 1 }

func runTool(ctx context.Context, tools []Tool, name string, input json.RawMessage) (string, error) {
	for _, t := range tools {
		if t.Name == name {
			if !json.Valid(input) {
				return "", errors.New("INVALID_JSON: the input is not valid JSON")
			}
			return t.Run(ctx, input)
		}
	}
	return "", errors.New("unknown tool " + name)
}
