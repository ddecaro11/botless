// Package spool persists meetings and their audio chunks on disk until the
// backend has acknowledged them, so a dropped connection or a crash never
// loses audio. Chunk files are encrypted with AES-256-GCM; the key lives in
// the OS credential store.
package spool

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"botless/client/internal/audio"
	"botless/client/internal/chunker"
	"botless/client/internal/keystore"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/wav"
)

// State is where a meeting is in its local lifecycle.
type State string

const (
	StateRecording  State = "recording"  // audio is being captured
	StateFinalizing State = "finalizing" // capture ended; chunks and finalize still to send
	StateProcessing State = "processing" // backend accepted finalize; waiting for the summary
	StateReady      State = "ready"      // summary available
	StateFailed     State = "failed"     // backend reported a permanent failure
)

// Note is a note the user typed during the meeting.
type Note = meeting.Note

// Participant comes from the calendar event, if any.
type Participant = meeting.Participant

// Meeting is the local record of a meeting.
type Meeting struct {
	ClientID        string              `json:"client_meeting_id"`
	ServerID        string              `json:"server_id,omitempty"`
	Title           string              `json:"title"`
	Platform        string              `json:"platform"`
	Detection       string              `json:"detection"`
	LanguageHint    string              `json:"language_hint"`
	Template        string              `json:"template"`
	CalendarEventID string              `json:"calendar_event_id,omitempty"`
	Participants    []Participant       `json:"participants,omitempty"`
	StartedAt       time.Time           `json:"started_at"`
	EndedAt         time.Time           `json:"ended_at,omitzero"`
	DurationMs      int64               `json:"duration_ms"`
	LastSeq         map[audio.Track]int `json:"last_seq,omitempty"`
	Notes           []Note              `json:"notes,omitempty"`
	State           State               `json:"state"`
	Error           string              `json:"error,omitempty"`
	// Local meetings are processed on this computer and never uploaded.
	Local   bool `json:"local,omitempty"`
	Percent int  `json:"percent,omitempty"` // of the processing on the device
	// Forgotten are the spans the user deleted; the first Told of them have
	// already been deleted from the backend too.
	Forgotten []process.Range `json:"forgotten,omitempty"`
	Told      int             `json:"told,omitempty"`
}

// ChunkRef identifies a chunk waiting in the spool.
type ChunkRef struct {
	MeetingID string
	Track     audio.Track
	Seq       int
}

// Spool is safe for concurrent use.
type Spool struct {
	dir  string
	aead cipher.AEAD
	mu   sync.Mutex
}

const keyName = "spool-key"

// Open opens (or creates) a spool in dir. The encryption key is loaded from
// store, or generated and saved there on first use.
func Open(dir string, store keystore.Store) (*Spool, error) {
	key, err := loadKey(store)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Spool{dir: dir, aead: aead}, nil
}

func loadKey(store keystore.Store) ([]byte, error) {
	v, err := store.Get(keyName)
	if err == nil {
		key, err := base64.StdEncoding.DecodeString(v)
		if err == nil && len(key) == 32 {
			return key, nil
		}
		return nil, errors.New("spool: stored key is corrupt")
	}
	if !errors.Is(err, keystore.ErrNotFound) {
		return nil, fmt.Errorf("spool: read key: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := store.Set(keyName, base64.StdEncoding.EncodeToString(key)); err != nil {
		return nil, fmt.Errorf("spool: save key: %w", err)
	}
	return key, nil
}

func (s *Spool) meetingDir(id string) string { return filepath.Join(s.dir, id) }

func (s *Spool) chunkPath(ref ChunkRef) string {
	return filepath.Join(s.meetingDir(ref.MeetingID), "chunks", fmt.Sprintf("%s-%06d.bin", ref.Track, ref.Seq))
}

// SaveMeeting writes the meeting record atomically.
func (s *Spool) SaveMeeting(m Meeting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.meetingDir(m.ClientID)
	if err := os.MkdirAll(filepath.Join(dir, "chunks"), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, "meeting.json"), b)
}

// Meeting loads one meeting record.
func (s *Spool) Meeting(id string) (Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readMeeting(id)
}

func (s *Spool) readMeeting(id string) (Meeting, error) {
	var m Meeting
	b, err := os.ReadFile(filepath.Join(s.meetingDir(id), "meeting.json"))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// Meetings lists every meeting in the spool, oldest first.
func (s *Spool) Meetings() ([]Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []Meeting
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		m, err := s.readMeeting(e.Name())
		if err != nil {
			continue // a half-created directory: ignore it
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out, nil
}

// PutChunk encrypts and stores a chunk.
func (s *Spool) PutChunk(meetingID string, c chunker.Chunk) error {
	return s.putChunk(meetingID, c, false)
}

func (s *Spool) putChunk(meetingID string, c chunker.Chunk, onlyReplace bool) error {
	meta, err := json.Marshal(c)
	if err != nil {
		return err
	}
	plain := make([]byte, 4, 4+len(meta)+len(c.WAV))
	binary.BigEndian.PutUint32(plain, uint32(len(meta)))
	plain = append(append(plain, meta...), c.WAV...)

	ref := ChunkRef{MeetingID: meetingID, Track: c.Track, Seq: c.Seq}
	sealed, err := s.Seal(plain, ref.aad())
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if onlyReplace {
		if _, err := os.Stat(s.chunkPath(ref)); err != nil {
			return err
		}
	} else if err := os.MkdirAll(filepath.Dir(s.chunkPath(ref)), 0o700); err != nil {
		return err
	}
	return writeAtomic(s.chunkPath(ref), sealed)
}

func (r ChunkRef) aad() string { return fmt.Sprintf("%s/%s/%d", r.MeetingID, r.Track, r.Seq) }

// ReadChunk decrypts a stored chunk.
func (s *Spool) ReadChunk(ref ChunkRef) (chunker.Chunk, error) {
	var c chunker.Chunk
	s.mu.Lock()
	sealed, err := os.ReadFile(s.chunkPath(ref))
	s.mu.Unlock()
	if err != nil {
		return c, err
	}
	plain, err := s.Open(sealed, ref.aad())
	if err != nil {
		return c, fmt.Errorf("spool: decrypt %s: %w", ref.aad(), err)
	}
	if len(plain) < 4 {
		return c, errors.New("spool: chunk payload too short")
	}
	n := int(binary.BigEndian.Uint32(plain))
	if 4+n > len(plain) {
		return c, errors.New("spool: chunk header truncated")
	}
	if err := json.Unmarshal(plain[4:4+n], &c); err != nil {
		return c, err
	}
	c.WAV = plain[4+n:]
	return c, nil
}

// PendingChunks lists the chunks of a meeting not yet acknowledged, in
// upload order: by seq, mic before system.
func (s *Spool) PendingChunks(meetingID string) ([]ChunkRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.meetingDir(meetingID), "chunks"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var refs []ChunkRef
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".bin")
		if !ok {
			continue
		}
		track, seq, ok := strings.Cut(name, "-")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(seq)
		if err != nil {
			continue
		}
		refs = append(refs, ChunkRef{MeetingID: meetingID, Track: audio.Track(track), Seq: n})
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Seq != refs[j].Seq {
			return refs[i].Seq < refs[j].Seq
		}
		return refs[i].Track < refs[j].Track
	})
	return refs, nil
}

// DeleteChunk removes an acknowledged chunk.
func (s *Spool) DeleteChunk(ref ChunkRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.chunkPath(ref))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DeleteMeeting removes a meeting and all its chunks.
func (s *Spool) DeleteMeeting(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.RemoveAll(s.meetingDir(id))
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Update applies fn to a meeting record under the spool lock and saves it, so
// the recorder and the uploader never overwrite each other's changes.
func (s *Spool) Update(id string, fn func(*Meeting) error) (Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readMeeting(id)
	if err != nil {
		return m, err
	}
	if err := fn(&m); err != nil {
		return m, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	return m, writeAtomic(filepath.Join(s.meetingDir(id), "meeting.json"), b)
}

// Seal encrypts data; label ties it to its place.
func (s *Spool) Seal(plain []byte, label string) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, plain, []byte(label)), nil
}

// Open decrypts what Seal produced.
func (s *Spool) Open(sealed []byte, label string) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("spool: file too short")
	}
	return s.aead.Open(nil, sealed[:n], sealed[n:], []byte(label))
}

// PutState saves the progress of the processing next to the meeting.
func (s *Spool) PutState(id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if b, err = s.Seal(b, id+"/state"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeAtomic(filepath.Join(s.meetingDir(id), "state.bin"), b)
}

// State reads what PutState saved; nothing saved is not an error.
func (s *Spool) State(id string, v any) error {
	s.mu.Lock()
	b, err := os.ReadFile(filepath.Join(s.meetingDir(id), "state.bin"))
	s.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if b, err = s.Open(b, id+"/state"); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Forget silences a span of a meeting in the chunks still here and remembers
// it for the ones already sent.
func (s *Spool) Forget(id string, r process.Range) error {
	if _, err := s.Update(id, func(m *Meeting) error {
		m.Forgotten = append(m.Forgotten, r)
		var notes []Note
		for _, n := range m.Notes {
			if n.OffsetMs < r.From || n.OffsetMs > r.To {
				notes = append(notes, n)
			}
		}
		m.Notes = notes
		return nil
	}); err != nil {
		return err
	}
	refs, err := s.PendingChunks(id)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		c, err := s.ReadChunk(ref)
		if errors.Is(err, os.ErrNotExist) {
			continue // sent meanwhile
		}
		if err != nil {
			return err
		}
		if c.StartMs >= r.To || c.StartMs+c.DurationMs <= r.From {
			continue
		}
		pcm, err := wav.Decode(c.WAV)
		if err != nil {
			return err
		}
		if process.Silence(pcm, c.StartMs, []process.Range{r}) {
			c.WAV = wav.Encode(pcm)
			if err := s.putChunk(id, c, true); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
