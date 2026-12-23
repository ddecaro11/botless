package ondevice

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/speech"
	"github.com/ddecaro11/botless/core/stt"
)

// Choice of models made in the settings.
type Choice struct {
	ASR string // id from the catalogue; "" for the first one installed
	// LLM is an id from the catalogue, "apple", "custom" or "none"; "" takes
	// the best one available.
	LLM string
	// Custom is a server on this computer or network: Ollama, LM Studio.
	CustomURL, CustomModel, CustomKey string
}

// Speech is what processing needs from the speech models.
type Speech interface {
	stt.Transcriber
	stt.Diarizer
	stt.Embedder
}

// ErrNotInstalled means that a model has to be downloaded first.
var ErrNotInstalled = errors.New("ondevice: models not installed")

// Engine loads the models when they are needed.
type Engine struct {
	Store   *Store
	Catalog *Catalog
	HW      Hardware
	Choose  func() Choice

	mu       sync.Mutex
	speech   *speech.Engine
	speechID string
	server   *llama
}

func (e *Engine) asr() (Model, bool) {
	want := e.Choose().ASR
	for _, m := range e.Catalog.Here(KindASR) {
		if (want == "" || m.ID == want) && e.Store.Installed(m) {
			return m, true
		}
	}
	return Model{}, false
}

func (e *Engine) support() Model { return e.Catalog.Here(KindSupport)[0] }

// Ready says whether a meeting can be transcribed here now.
func (e *Engine) Ready() bool {
	_, ok := e.asr()
	return ok && e.Store.Installed(e.support())
}

// Speech returns the speech models, loading them at the first call.
func (e *Engine) Speech() (Speech, error) {
	m, ok := e.asr()
	if !ok {
		return nil, ErrNotInstalled
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.speech != nil && e.speechID == m.ID {
		return e.speech, nil
	}
	voices, err := e.Store.Open(e.support())
	if err != nil {
		return nil, errors.Join(ErrNotInstalled, err)
	}
	dir, err := e.Store.Open(m)
	if err != nil {
		return nil, errors.Join(ErrNotInstalled, err)
	}
	files := speech.FromDir(voices)
	files.ASR = filepath.Join(dir, "asr")
	s, err := speech.New(files)
	if err != nil {
		return nil, err
	}
	if e.speech != nil {
		e.speech.Close()
	}
	e.speech, e.speechID = s, m.ID
	return s, nil
}

// language finds the model to use and the program that runs it.
func (e *Engine) language(want string) (m, runtime Model, ok bool) {
	rt := e.Catalog.Here(KindRuntime)
	if len(rt) == 0 || !e.Store.Installed(rt[0]) {
		return m, runtime, false
	}
	var have []Model
	for _, x := range e.Catalog.Here(KindLLM) {
		if e.Store.Installed(x) && (want == "" || x.ID == want) {
			have = append(have, x)
		}
	}
	if len(have) == 0 {
		return m, runtime, false
	}
	if m, ok = e.HW.Recommend(have); !ok {
		m = have[0]
	}
	return m, rt[0], true
}

// LLM returns the language model, or nil when there is none: summaries are
// then made of the most relevant sentences.
func (e *Engine) LLM() (llm.Client, error) {
	c := e.Choose()
	switch c.LLM {
	case "none":
		return nil, nil
	case "custom":
		if c.CustomURL == "" || c.CustomModel == "" {
			return nil, nil
		}
		return &llm.OpenAI{BaseURL: c.CustomURL, Model: c.CustomModel, APIKey: c.CustomKey, Context: 16000}, nil
	case "apple":
		if e.HW.AppleModel {
			return appleModel(), nil
		}
		return nil, nil
	}
	m, rt, ok := e.language(c.LLM)
	if !ok {
		if c.LLM == "" && e.HW.AppleModel {
			return appleModel(), nil
		}
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.server != nil && e.server.name == m.ID {
		return e.server, nil
	}
	bin, err := e.Store.Open(rt)
	if err != nil {
		return nil, err
	}
	dir, err := e.Store.Open(m)
	if err != nil {
		return nil, err
	}
	if e.server != nil {
		e.server.Close()
	}
	bin = filepath.Join(bin, "llama")
	if _, err := os.Stat(filepath.Join(bin, "build", "bin")); err == nil {
		bin = filepath.Join(bin, "build", "bin")
	}
	window := 16384
	if e.HW.RAM >= 30 {
		window = 32768
	}
	e.server = &llama{dir: bin, model: filepath.Join(dir, filepath.FromSlash(m.Files[0].To)), name: m.ID, context: min(window, max(m.Context, 8192)), idle: 5 * time.Minute}
	return e.server, nil
}

// Close frees models and programs.
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.speech != nil {
		e.speech.Close()
		e.speech = nil
	}
	if e.server != nil {
		e.server.Close()
		e.server = nil
	}
}
