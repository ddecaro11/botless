// Package policy holds the rules a company sets for the client. They come
// from two places: the team's settings on the backend, and the device
// management of the company (a macOS configuration profile, the Windows
// registry). Where both speak, the stricter rule wins.
package policy

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Policy of the company. Field names are those of the backend and of the keys
// in the profile and in the registry.
type Policy struct {
	Processing     string   `json:"processing,omitempty"` // local | cloud
	Models         []string `json:"models,omitempty"`     // language models allowed
	RequireNotice  bool     `json:"require_notice,omitempty"`
	BlockExternal  bool     `json:"block_external,omitempty"`
	RetentionDays  int      `json:"retention_days,omitempty"`
	MinimumVersion string   `json:"minimum_version,omitempty"`
	DisableUpdates bool     `json:"disable_updates,omitempty"`
	DisableDictate bool     `json:"disable_dictation,omitempty"`
	DisableVoices  bool     `json:"disable_voiceprints,omitempty"`

	// Only from device management.
	BackendURL     string `json:"backend_url,omitempty"`
	DisableSync    bool   `json:"disable_sync,omitempty"`       // local meetings stay on the computer
	DisableCustom  bool   `json:"disable_custom_llm,omitempty"` // no Ollama and similar
	DisableDetect  bool   `json:"disable_call_detection,omitempty"`
	DisableImport  bool   `json:"disable_import,omitempty"`
	DisableFolders bool   `json:"disable_markdown_folder,omitempty"`
	OwnDomains     string `json:"own_domains,omitempty"` // for block_external, separated by commas
}

// Merge combines two policies.
func Merge(a, b Policy) Policy {
	out := a
	if out.Processing == "" || b.Processing == "local" {
		if b.Processing != "" {
			out.Processing = b.Processing
		}
	}
	switch {
	case len(a.Models) == 0:
		out.Models = b.Models
	case len(b.Models) > 0:
		out.Models = []string{"-"} // nothing is allowed by both, unless found below
		for _, m := range a.Models {
			if slices.Contains(b.Models, m) {
				out.Models = append(out.Models, m)
			}
		}
	}
	out.RequireNotice = a.RequireNotice || b.RequireNotice
	out.BlockExternal = a.BlockExternal || b.BlockExternal
	if out.RetentionDays == 0 || b.RetentionDays > 0 && b.RetentionDays < out.RetentionDays {
		out.RetentionDays = b.RetentionDays
	}
	if Older(a.MinimumVersion, b.MinimumVersion) {
		out.MinimumVersion = b.MinimumVersion
	}
	out.DisableUpdates = a.DisableUpdates || b.DisableUpdates
	out.DisableDictate = a.DisableDictate || b.DisableDictate
	out.DisableVoices = a.DisableVoices || b.DisableVoices
	out.DisableSync = a.DisableSync || b.DisableSync
	out.DisableCustom = a.DisableCustom || b.DisableCustom
	out.DisableDetect = a.DisableDetect || b.DisableDetect
	out.DisableImport = a.DisableImport || b.DisableImport
	out.DisableFolders = a.DisableFolders || b.DisableFolders
	if out.BackendURL == "" {
		out.BackendURL = b.BackendURL
	}
	if out.OwnDomains == "" {
		out.OwnDomains = b.OwnDomains
	}
	return out
}

// Older compares versions like 1.10.2.
func Older(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		var p, q int
		if i < len(x) {
			p, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			q, _ = strconv.Atoi(y[i])
		}
		if p != q {
			return p < q
		}
	}
	return false
}

// AllowsModel says whether a language model may be used.
func (p Policy) AllowsModel(id string) bool {
	return len(p.Models) == 0 || slices.Contains(p.Models, id)
}

// External says whether somebody outside the company is among the addresses.
// own is the address of the user.
func (p Policy) External(own string, emails []string) bool {
	domains := strings.FieldsFunc(strings.ToLower(p.OwnDomains), func(r rune) bool { return r == ',' || r == ' ' })
	if _, d, ok := strings.Cut(strings.ToLower(own), "@"); ok {
		domains = append(domains, d)
	}
	for _, e := range emails {
		if _, d, ok := strings.Cut(strings.ToLower(e), "@"); ok && !slices.Contains(domains, d) {
			return true
		}
	}
	return false
}

// parse reads the JSON the platforms produce, where numbers and booleans may
// be written as strings.
func parse(m map[string]any) Policy {
	yes := []string{"disable_", "require_", "block_"}
	for k, v := range m {
		if s, ok := v.(string); ok {
			switch {
			case k == "models":
				m[k] = strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
			case k == "retention_days":
				m[k], _ = strconv.Atoi(s)
			case slices.ContainsFunc(yes, func(p string) bool { return strings.HasPrefix(k, p) }):
				m[k] = s == "1" || strings.EqualFold(s, "true")
			}
		}
		if n, ok := v.(float64); ok && slices.ContainsFunc(yes, func(p string) bool { return strings.HasPrefix(k, p) }) {
			m[k] = n != 0
		}
	}
	b, _ := json.Marshal(m)
	var p Policy
	_ = json.Unmarshal(b, &p)
	return p
}
