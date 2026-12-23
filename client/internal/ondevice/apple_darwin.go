package ondevice

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"

	"botless/client/internal/helper"

	"github.com/ddecaro11/botless/core/llm"
)

// AppleAvailable says whether the model of Apple Intelligence can be used:
// it needs macOS 26, Apple Silicon and the feature turned on.
func AppleAvailable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := helper.Run(ctx, "apple-model", "", "--probe")
	return err == nil && strings.TrimSpace(string(out)) == "available"
}

func appleModel() llm.Client { return apple{} }

// apple uses the helper written in Swift.
type apple struct{}

func (apple) Name() string { return "apple-intelligence" }

// Window leaves room for the answer in the 4096 tokens of the model.
func (apple) Window() int { return 2400 }

func (a apple) Complete(ctx context.Context, r llm.Request) (string, error) {
	return a.run(ctx, map[string]any{"system": r.System, "messages": []llm.Message{{Role: "user", Text: r.Prompt}}, "schema": r.Schema}, r.OnText)
}

// Chat runs the first tool on the question, since the model is too small to
// decide on its own what to look for.
func (a apple) Chat(ctx context.Context, system string, history []llm.Message, tools []llm.Tool, onText func(string)) (string, error) {
	history = append([]llm.Message(nil), history...)
	last := &history[len(history)-1]
	if len(tools) > 0 && !strings.Contains(last.Text, "<meeting ") {
		in, _ := json.Marshal(map[string]string{"query": last.Text})
		if found, err := tools[0].Run(ctx, in); err == nil {
			if len(found) > 5000 {
				found = strings.ToValidUTF8(found[:5000], "")
			}
			last.Text = "<found>\n" + found + "\n</found>\n\n" + last.Text
		}
	}
	if len(history) > 3 {
		history = history[len(history)-3:]
	}
	return a.run(ctx, map[string]any{"system": system, "messages": history}, onText)
}

func (apple) run(ctx context.Context, in map[string]any, onText func(string)) (string, error) {
	p, err := helper.Path("apple-model")
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, p)
	cmd.Stdin = strings.NewReader(string(b))
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() { _ = cmd.Wait() }()
	var text strings.Builder
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var x struct {
			Text, Error string
			Done        bool
		}
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			return "", err
		}
		switch {
		case x.Error == "refused":
			return "", llm.ErrRefused
		case x.Error == "too_long":
			return "", llm.ErrTruncated
		case x.Error != "":
			return "", errors.New("apple model: " + x.Error)
		case x.Done:
			return text.String(), nil
		}
		text.WriteString(x.Text)
		if onText != nil {
			onText(x.Text)
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("apple model: no answer")
}
