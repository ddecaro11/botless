package ondevice

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/ddecaro11/botless/core/llm"
)

// llama runs llama-server for the time it is needed: a language model takes
// gigabytes of memory, so it leaves after a few idle minutes.
type llama struct {
	dir, model string // folder of the program, file of the model
	name       string
	context    int
	idle       time.Duration

	mu     sync.Mutex
	cmd    *exec.Cmd
	client *llm.OpenAI
	users  int
	timer  *time.Timer
	died   chan struct{}
}

func (l *llama) start(ctx context.Context) (*llm.OpenAI, error) {
	if l.cmd != nil {
		select {
		case <-l.died:
			l.cmd = nil
		default:
			return l.client, nil
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	key := hex.EncodeToString(secret)
	bin := filepath.Join(l.dir, "llama-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command(bin, "--model", l.model, "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--ctx-size", strconv.Itoa(l.context), "--parallel", "1", "--n-gpu-layers", "99", "--jinja", "--reasoning-budget", "0", "--no-webui",
		"--temp", "0.3", "--predict", "6144") // small models can repeat themselves for ever
	cmd.Env = append(os.Environ(), "LLAMA_API_KEY="+key) // not on the command line, where others can read it
	var log tail
	cmd.Stdout, cmd.Stderr = &log, &log
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ondevice: start the language model: %w", err)
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	deadline := time.After(3 * time.Minute)
	for {
		if resp, err := http.Get(base + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-died:
			return nil, fmt.Errorf("ondevice: the language model stopped: %s", log.String())
		case <-deadline:
			_ = cmd.Process.Kill()
			return nil, errors.New("ondevice: the language model does not start")
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	l.cmd, l.died = cmd, died
	l.client = &llm.OpenAI{BaseURL: base + "/v1", APIKey: key, Model: l.name, Context: l.context * 3 / 4, Client: &http.Client{}}
	return l.client, nil
}

func (l *llama) use(ctx context.Context, f func(*llm.OpenAI) (string, error)) (string, error) {
	l.mu.Lock()
	c, err := l.start(ctx)
	if err != nil {
		l.mu.Unlock()
		return "", err
	}
	l.users++
	if l.timer != nil {
		l.timer.Stop()
	}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.users--; l.users == 0 {
			l.timer = time.AfterFunc(l.idle, func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				if l.users == 0 {
					l.kill()
				}
			})
		}
	}()
	return f(c)
}

func (l *llama) kill() {
	if l.cmd != nil {
		_ = l.cmd.Process.Kill()
		<-l.died
		l.cmd = nil
	}
}

// Close stops the program.
func (l *llama) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kill()
}

// Name implements llm.Client.
func (l *llama) Name() string { return l.name }

// Window implements llm.Client.
func (l *llama) Window() int { return l.context * 3 / 4 }

// Complete implements llm.Client.
func (l *llama) Complete(ctx context.Context, r llm.Request) (string, error) {
	return l.use(ctx, func(c *llm.OpenAI) (string, error) { return c.Complete(ctx, r) })
}

// Chat implements llm.Client.
func (l *llama) Chat(ctx context.Context, system string, history []llm.Message, tools []llm.Tool, onText func(string)) (string, error) {
	return l.use(ctx, func(c *llm.OpenAI) (string, error) { return c.Chat(ctx, system, history, tools, onText) })
}

// tail remembers the last lines of a log.
type tail struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b.Write(p)
	if n := t.b.Len(); n > 8192 {
		t.b.Next(n - 4096)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.b.String()
	return s[max(0, len(s)-600):]
}
