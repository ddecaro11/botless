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
}

// Default returns the settings used on first launch.
func Default() Config {
	return Config{
		BackendURL:      "http://127.0.0.1:8787", // the mock backend; set the real one in production builds
		OAuthClientID:   "botless-desktop",
		LanguageHint:    "auto",
		Template:        "general",
		ChunkSeconds:    30,
		AutoDetectCalls: true,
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
	return os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600)
}
