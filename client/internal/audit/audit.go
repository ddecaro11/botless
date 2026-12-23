// Package audit writes a local record of what the client did, for the
// company's security team: events and times, never titles, names or words.
package audit

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Log appends to one file a month in Dir and keeps the last twelve.
type Log struct {
	Dir string
	mu  sync.Mutex
}

// Entry of the log.
type Entry struct {
	At      time.Time `json:"at"`
	Event   string    `json:"event"`
	Meeting string    `json:"meeting,omitempty"` // id
	Detail  string    `json:"detail,omitempty"`  // a fixed word, never content
}

// Write records an event.
func (l *Log) Write(event, meeting, detail string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if os.MkdirAll(l.Dir, 0o700) != nil {
		return
	}
	now := time.Now().UTC()
	name := filepath.Join(l.Dir, now.Format("2006-01")+".jsonl")
	_, err := os.Stat(name)
	fresh := os.IsNotExist(err)
	f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(Entry{now, event, meeting, detail})
	_, _ = f.Write(append(b, '\n'))
	if fresh {
		old, _ := filepath.Glob(filepath.Join(l.Dir, "*.jsonl"))
		slices.Sort(old)
		for len(old) > 12 {
			_ = os.Remove(old[0])
			old = old[1:]
		}
	}
}

// Copy writes the whole log to w.
func (l *Log) Copy(w io.Writer) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	files, _ := filepath.Glob(filepath.Join(l.Dir, "*.jsonl"))
	slices.Sort(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return nil
}
