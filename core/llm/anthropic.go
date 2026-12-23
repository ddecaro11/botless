package llm

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// DefaultClaude is used when no model is configured.
const DefaultClaude = "claude-opus-5-6"

// Claude is the Anthropic provider, on Anthropic's API or, through the options
// of NewClaude, on a cloud platform.
type Claude struct {
	c     anthropic.Client
	model string
	// fallback re-serves a refused request on another model. It exists only on
	// Anthropic's own API.
	fallback bool
}

// NewClaude builds a client. Without options credentials come from the
// environment, as the SDK documents. direct says the requests go to
// Anthropic's own API rather than to a cloud platform.
func NewClaude(model string, direct bool, opts ...option.RequestOption) *Claude {
	if model == "" {
		model = DefaultClaude
	}
	return &Claude{c: anthropic.NewClient(opts...), model: model, fallback: direct}
}

// Name implements Client.
func (c *Claude) Name() string { return c.model }

// Window implements Client.
func (c *Claude) Window() int { return 400_000 }

func (c *Claude) params(system string, maxTokens int, deep bool) anthropic.BetaMessageNewParams {
	if maxTokens == 0 {
		maxTokens = 32000
	}
	p := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: int64(maxTokens),
	}
	p.OutputConfig.Effort = anthropic.BetaOutputConfigEffortLow
	if deep {
		p.OutputConfig.Effort = anthropic.BetaOutputConfigEffortMedium
	}
	if system != "" {
		p.System = []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}}
	}
	if c.fallback {
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	return p
}

func (c *Claude) stream(ctx context.Context, p anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error) {
	s := c.c.Beta.Messages.NewStreaming(ctx, p)
	defer s.Close()
	var m anthropic.BetaMessage
	for s.Next() {
		ev := s.Current()
		if err := m.Accumulate(ev); err != nil {
			return nil, err
		}
		if onText != nil && ev.Type == "content_block_delta" && ev.Delta.Text != "" {
			onText(ev.Delta.Text)
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	switch m.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return nil, fmt.Errorf("%w (%s)", ErrRefused, m.StopDetails.Category)
	case anthropic.BetaStopReasonMaxTokens:
		return nil, ErrTruncated
	case "schema_enforcement_failed":
		return nil, ErrBadOutput
	}
	return &m, nil
}

func text(m *anthropic.BetaMessage) string {
	out := ""
	for _, b := range m.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			out += t.Text
		}
	}
	return out
}

// Complete implements Client.
func (c *Claude) Complete(ctx context.Context, r Request) (string, error) {
	p := c.params(r.System, r.MaxTokens, r.Deep)
	p.Messages = []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(r.Prompt))}
	if r.Schema != nil {
		p.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: r.Schema}
	}
	for attempt := 0; ; attempt++ {
		m, err := c.stream(ctx, p, r.OnText)
		if err != nil {
			if err == ErrBadOutput && attempt == 0 {
				continue // asking again can succeed
			}
			return "", err
		}
		out := text(m)
		if r.Schema != nil && !json.Valid([]byte(out)) {
			if attempt == 0 {
				continue
			}
			return "", ErrBadOutput
		}
		return out, nil
	}
}

// Chat implements Client.
func (c *Claude) Chat(ctx context.Context, system string, history []Message, tools []Tool, onText func(string)) (string, error) {
	p := c.params(system, 0, true)
	p.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
	for _, m := range history {
		b := anthropic.NewBetaTextBlock(m.Text)
		if m.Role == "assistant" {
			p.Messages = append(p.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: []anthropic.BetaContentBlockParamUnion{b}}})
		} else {
			p.Messages = append(p.Messages, anthropic.NewBetaUserMessage(b))
		}
	}
	for _, t := range tools {
		props, _ := t.Schema["properties"].(map[string]any)
		req, _ := t.Schema["required"].([]string)
		p.Tools = append(p.Tools, anthropic.BetaToolUnionParam{OfTool: &anthropic.BetaToolParam{
			Name: t.Name, Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: props, Required: req, ExtraFields: map[string]any{"additionalProperties": false}},
			Strict:      anthropic.Bool(true),
		}})
	}
	for range maxRounds {
		m, err := c.stream(ctx, p, onText)
		if err != nil {
			return "", err
		}
		if m.StopReason != anthropic.BetaStopReasonToolUse {
			return text(m), nil
		}
		p.Messages = append(p.Messages, m.ToParam())
		var results []anthropic.BetaContentBlockParamUnion
		for _, b := range m.Content {
			if u, ok := b.AsAny().(anthropic.BetaToolUseBlock); ok {
				out, err := runTool(ctx, tools, u.Name, json.RawMessage(u.JSON.Input.Raw()))
				if err != nil {
					out = err.Error()
				}
				results = append(results, anthropic.NewBetaToolResultBlock(u.ID, out, err != nil))
			}
		}
		p.Messages = append(p.Messages, anthropic.NewBetaUserMessage(results...))
	}
	return "", fmt.Errorf("llm: no final answer after %d rounds of tools", maxRounds)
}
