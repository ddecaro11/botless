// Package helper runs the small native programs shipped next to the client:
// writing in the chat of a call and pasting into the active window. They come
// from OpenWhispr (MIT): see native/third_party/openwhispr.
package helper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ErrMissing means that this build has no such program.
var ErrMissing = errors.New("helper: not available on this system")

// Path finds a helper: next to the program, or in the Resources of the
// macOS bundle.
func Path(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	file := "botless-" + name
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	for _, dir := range []string{filepath.Dir(exe), filepath.Join(filepath.Dir(exe), "..", "Helpers"), filepath.Join(filepath.Dir(exe), "..", "lib", "botless")} {
		p := filepath.Join(dir, file)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", ErrMissing
}

// Run gives input to a helper and returns what it prints.
func Run(ctx context.Context, name, input string, args ...string) ([]byte, error) {
	p, err := Path(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, p, args...)
	c.Stdin = strings.NewReader(input)
	hide(c)
	return c.Output()
}
