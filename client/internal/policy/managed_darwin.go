package policy

import (
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
)

// Managed reads the configuration profile installed by device management for
// the domain eu.botless.desktop. Only administrators can write these files.
func Managed() Policy {
	dirs := []string{"/Library/Managed Preferences"}
	if u, err := user.Current(); err == nil {
		dirs = append(dirs, filepath.Join(dirs[0], u.Username))
	}
	var p Policy
	for _, d := range dirs {
		f := filepath.Join(d, "eu.botless.desktop.plist")
		if _, err := os.Stat(f); err != nil {
			continue
		}
		b, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", f).Output()
		m := map[string]any{}
		if err == nil && json.Unmarshal(b, &m) == nil {
			p = Merge(p, parse(m))
		}
	}
	return p
}
