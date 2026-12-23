// Package ondevice processes meetings on this computer: it installs models
// from a signed catalogue, runs them, and turns recordings into transcripts
// and summaries without sending the audio anywhere.
package ondevice

import (
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
)

//go:embed catalog.json
var catalogJSON []byte

//go:embed catalog.sig
var catalogSig string

//go:embed catalog.pub
var catalogPub string

// Kinds of catalogue entries.
const (
	KindASR     = "asr"     // speech recognition
	KindSupport = "support" // voice activity, diarization, voiceprints
	KindLLM     = "llm"     // summaries and questions
	KindRuntime = "runtime" // the program that runs the language models
)

// File to download.
type File struct {
	URL    string   `json:"url"`
	SHA256 string   `json:"sha256"`
	Size   int64    `json:"size"`
	To     string   `json:"to"`               // path inside the model's folder
	Unpack string   `json:"unpack,omitempty"` // tar.gz | tar.bz2 | zip
	Keep   []string `json:"keep,omitempty"`   // names to extract; empty for all
}

// Model of the catalogue.
type Model struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	License     string `json:"license"`
	RAM         int    `json:"ram_gb,omitempty"`  // memory the computer needs
	Context     int    `json:"context,omitempty"` // tokens, for language models
	OS          string `json:"os,omitempty"`
	Arch        string `json:"arch,omitempty"`
	Files       []File `json:"files"`
}

// Size of the download.
func (m Model) Size() (n int64) {
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Catalog of models.
type Catalog struct {
	Version int     `json:"version"`
	Models  []Model `json:"models"`
}

// ErrSignature means that the catalogue is not the one we published.
var ErrSignature = errors.New("ondevice: the model catalogue is not authentic")

// ParseCatalog checks the signature and decodes the catalogue.
func ParseCatalog(body []byte, sig, pub string) (*Catalog, error) {
	k, err1 := base64.StdEncoding.DecodeString(strings.TrimSpace(pub))
	g, err2 := base64.StdEncoding.DecodeString(strings.TrimSpace(sig))
	if err1 != nil || err2 != nil || len(k) != ed25519.PublicKeySize || !ed25519.Verify(k, body, g) {
		return nil, ErrSignature
	}
	var c Catalog
	return &c, json.Unmarshal(body, &c)
}

// BuiltIn is the catalogue shipped with this version.
func BuiltIn() (*Catalog, error) { return ParseCatalog(catalogJSON, catalogSig, catalogPub) }

// Here lists the entries usable on this computer.
func (c *Catalog) Here(kind string) []Model {
	var out []Model
	for _, m := range c.Models {
		if m.Kind == kind && (m.OS == "" || m.OS == runtime.GOOS) && (m.Arch == "" || m.Arch == runtime.GOARCH) {
			out = append(out, m)
		}
	}
	return out
}

// Find an entry by id.
func (c *Catalog) Find(id string) (Model, bool) {
	for _, m := range c.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}
