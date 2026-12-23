//go:build !darwin && !windows

package policy

import (
	"encoding/json"
	"os"
)

// Managed reads /etc/botless/policy.json.
func Managed() Policy {
	b, err := os.ReadFile("/etc/botless/policy.json")
	m := map[string]any{}
	if err != nil || json.Unmarshal(b, &m) != nil {
		return Policy{}
	}
	return parse(m)
}
