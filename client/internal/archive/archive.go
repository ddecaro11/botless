// Package archive keeps on this computer, encrypted, the meetings processed
// on the device: transcript, summary and notes.
package archive

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ddecaro11/botless/core/meeting"
)

// Prefix of the ids of local meetings.
const Prefix = "loc_"

// Record is a meeting with everything about it.
type Record struct {
	ID           string                `json:"id"`
	ClientID     string                `json:"client_meeting_id"`
	Title        string                `json:"title"`
	Platform     string                `json:"platform"`
	Template     string                `json:"template"`
	Language     string                `json:"language,omitempty"`
	StartedAt    time.Time             `json:"started_at"`
	EndedAt      time.Time             `json:"ended_at"`
	DurationMs   int64                 `json:"duration_ms"`
	Participants []meeting.Participant `json:"participants"`
	Notes        []meeting.Note        `json:"notes"`
	Summary      meeting.Summary       `json:"summary"`
	Transcript   meeting.Transcript    `json:"transcript"`
	Voices       map[string][]float32  `json:"voices,omitempty"`
	// RemoteID is the copy of the text in the user's account, when synced.
	RemoteID string `json:"remote_id,omitempty"`
	// Pending says that the copy is missing or old.
	Pending bool `json:"pending,omitempty"`
}

// ErrNotFound means that there is no such meeting here.
var ErrNotFound = errors.New("archive: not found")

// Box encrypts what goes to disk.
type Box interface {
	Seal(plain []byte, label string) ([]byte, error)
	Open(sealed []byte, label string) ([]byte, error)
}

// Archive is safe for concurrent use.
type Archive struct {
	dir string
	box Box
	mu  sync.Mutex
	all map[string]*Record
}

// Open loads the archive.
func Open(dir string, box Box) (*Archive, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	a := &Archive{dir: dir, box: box, all: map[string]*Record{}}
	files, err := filepath.Glob(filepath.Join(dir, Prefix+"*.bin"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		id := strings.TrimSuffix(filepath.Base(f), ".bin")
		var r Record
		if b, err = box.Open(b, id); err != nil || json.Unmarshal(b, &r) != nil {
			continue // damaged: leave the file alone, the others still work
		}
		a.all[r.ID] = &r
	}
	return a, nil
}

// Put stores a meeting.
func (a *Archive) Put(r Record) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.put(r)
}

func (a *Archive) put(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if b, err = a.box.Seal(b, r.ID); err != nil {
		return err
	}
	f := filepath.Join(a.dir, r.ID+".bin")
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(f+".tmp", f); err != nil {
		return err
	}
	a.all[r.ID] = &r
	return nil
}

func (a *Archive) find(id string) *Record {
	if r := a.all[id]; r != nil {
		return r
	}
	for _, r := range a.all {
		if id != "" && r.RemoteID == id {
			return r
		}
	}
	return nil
}

// Get finds a meeting by its id here or in the account.
func (a *Archive) Get(id string) (Record, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r := a.find(id); r != nil {
		return copyOf(*r), nil
	}
	return Record{}, ErrNotFound
}

// Update changes a meeting.
func (a *Archive) Update(id string, f func(*Record) error) (Record, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.find(id)
	if r == nil {
		return Record{}, ErrNotFound
	}
	x := copyOf(*r)
	if err := f(&x); err != nil {
		return x, err
	}
	return x, a.put(x)
}

// copyOf protects the stored record from changes to its lists.
func copyOf(r Record) Record {
	b, _ := json.Marshal(r)
	var x Record
	_ = json.Unmarshal(b, &x)
	return x
}

// Delete removes a meeting.
func (a *Archive) Delete(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.find(id)
	if r == nil {
		return nil
	}
	if err := os.Remove(filepath.Join(a.dir, r.ID+".bin")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(a.all, r.ID)
	return nil
}

// List returns the meetings, newest first.
func (a *Archive) List() []Record {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Record, 0, len(a.all))
	for _, r := range a.all {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(x, y Record) int { return y.StartedAt.Compare(x.StartedAt) })
	return out
}

// Hit of a search. The fields match GET /v1/search.
type Hit struct {
	Kind      string    `json:"kind"` // summary | transcript
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	StartedAt time.Time `json:"started_at"`
	StartMs   int64     `json:"start_ms"`
	EndMs     int64     `json:"end_ms"`
	Text      string    `json:"text"`
	score     float64
}

func fold(s string) string {
	return strings.NewReplacer("à", "a", "á", "a", "è", "e", "é", "e", "ì", "i", "í", "i", "ò", "o", "ó", "o", "ù", "u", "ú", "u", "ü", "u", "ö", "o", "ä", "a", "ñ", "n", "ç", "c").Replace(strings.ToLower(s))
}

var stop = map[string]bool{"che": true, "cosa": true, "con": true, "del": true, "della": true, "per": true, "una": true, "uno": true, "gli": true, "sul": true, "sulla": true, "abbiamo": true, "the": true, "and": true, "what": true, "was": true, "did": true, "nel": true, "nella": true, "sono": true, "quando": true, "chi": true}

// Search finds the passages with most of the words of a question. A word also
// matches its other endings, which is enough for Italian plurals and verbs.
func (a *Archive) Search(q string, limit int) []Hit {
	var words []string
	for _, w := range strings.FieldsFunc(fold(q), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) < 3 || stop[w] {
			continue
		}
		if len(w) > 5 {
			w = w[:len(w)-2]
		} else if len(w) > 3 {
			w = w[:len(w)-1]
		}
		words = append(words, w)
	}
	if len(words) == 0 {
		return nil
	}
	score := func(text string) float64 {
		text, n := " "+fold(text), 0.0
		for _, w := range words {
			if strings.Contains(text, " "+w) {
				n += 2
			} else if strings.Contains(text, w) {
				n++
			}
		}
		return n / float64(2*len(words))
	}
	var out []Hit
	for _, r := range a.List() {
		add := func(kind, text string, from, to int64, bonus float64) {
			if s := score(text); s > 0.3 {
				out = append(out, Hit{kind, r.ID, r.Title, r.StartedAt, from, to, text, s + bonus})
			}
		}
		add("summary", r.Title+". "+r.Summary.Overview, 0, 0, 0.1)
		for _, list := range [][]meeting.SummaryItem{r.Summary.KeyPoints, r.Summary.Decisions} {
			for _, i := range list {
				add("summary", i.Text, 0, 0, 0.1)
			}
		}
		for _, i := range r.Summary.ActionItems {
			add("summary", i.Text, 0, 0, 0.1)
		}
		segs := r.Transcript.Segments
		for i := range segs {
			add("transcript", segs[i].Speaker.Name()+": "+segs[i].Text, segs[i].StartMs, segs[i].EndMs, 0)
		}
	}
	slices.SortStableFunc(out, func(x, y Hit) int {
		if x.score > y.score {
			return -1
		} else if x.score < y.score {
			return 1
		}
		return 0
	})
	return out[:min(limit, len(out))]
}
