// Package config holds the client settings, stored as JSON in the user's
// config directory.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Config is the user-editable configuration.
type Config struct {
	BackendURL      string `json:"backend_url"`
	OAuthClientID   string `json:"oauth_client_id"`
	LanguageHint    string `json:"language_hint"` // "auto" or BCP 47
	Template        string `json:"template"`
	ChunkSeconds    int    `json:"chunk_seconds"`
	AutoDetectCalls bool   `json:"auto_detect_calls"`
	// ConsentMessage is pasted into the meeting chat to tell participants.
	ConsentMessage string `json:"consent_message"`

	// Processing: "auto" chooses by the hardware, "local" keeps the audio on
	// this computer, "cloud" sends it to the backend.
	Processing string `json:"processing"`
	// SyncText sends the text of local meetings to the user's account.
	SyncText    bool   `json:"sync_text"`
	ASRModel    string `json:"asr_model"`
	LLM         string `json:"llm"`
	CustomURL   string `json:"custom_llm_url"`
	CustomModel string `json:"custom_llm_model"`

	CancelEcho  bool   `json:"cancel_echo"`
	PostNotice  bool   `json:"post_notice"`  // write ConsentMessage in the call's chat
	AutoStart   bool   `json:"auto_start"`   // open with the computer
	Reminders   bool   `json:"reminders"`    // a minute before the meetings in the calendar
	AutoRecord  bool   `json:"auto_record"`  // record detected calls without asking
	Dictation   bool   `json:"dictation"`    // the global shortcut is on
	DictateKey  string `json:"dictate_key"`  // e.g. CmdOrCtrl+Shift+Space
	DictateTo   string `json:"dictate_to"`   // translate into this language
	MarkdownDir string `json:"markdown_dir"` // copy of every meeting, when set

	// Who uses this computer, when nobody signed in.
	Name          string `json:"name"`
	Email         string `json:"email"`
	SummaryLang   string `json:"summary_language"`
	LocalVoices   bool   `json:"voiceprints"`
	Onboarded     bool   `json:"onboarded"`
	SkippedUpdate string `json:"skipped_update,omitempty"`
}

// Default returns the settings used on first launch.
func Default() Config {
	return Config{
		BackendURL:      "http://127.0.0.1:8787", // the mock backend; set the real one in production builds
		OAuthClientID:   "botless-desktop",
		LanguageHint:    "auto",
		Template:        "general",
		ChunkSeconds:    15,
		AutoDetectCalls: true,
		Processing:      "auto",
		SyncText:        true,
		CancelEcho:      true,
		Reminders:       true,
		DictateKey:      "CmdOrCtrl+Shift+Space",
		ConsentMessage: "Ciao! Per non perdere nulla registro e trascrivo questa riunione con un assistente " +
			"che non entra nella call. Se preferisci di no, dimmelo e interrompo.",
	}
}

// ChunkLength returns ChunkSeconds as a duration.
func (c Config) ChunkLength() time.Duration { return time.Duration(c.ChunkSeconds) * time.Second }

// Dir returns the app's config directory, creating it.
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "Botless")
	return dir, os.MkdirAll(dir, 0o700)
}

// Load reads config.json from dir, falling back to defaults for missing fields.
func Load(dir string) (Config, error) {
	cfg := Default()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return cfg, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := Save(dir, cfg); err != nil {
			return cfg, err
		}
	case err != nil:
		return cfg, err
	default:
		if err := json.Unmarshal(b, &cfg); err != nil {
			return Default(), err
		}
	}
	if v := os.Getenv("BOTLESS_BACKEND_URL"); v != "" {
		cfg.BackendURL = v
	}
	return cfg, nil
}

// Save writes config.json to dir.
func Save(dir string, cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	f := filepath.Join(dir, "config.json")
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(f+".tmp", f)
}
