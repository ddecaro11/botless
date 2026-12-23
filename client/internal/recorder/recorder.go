// Package recorder runs a recording session: it reads frames from an audio
// source, cuts them into chunks and stores them in the spool, where the
// uploader picks them up while the meeting is still going on.
package recorder

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"botless/client/internal/audio"
	"botless/client/internal/chunker"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/process"
)

// Recording states.
const (
	StateIdle      = "idle"
	StateRecording = "recording"
	StatePaused    = "paused"
)

var (
	ErrBusy       = errors.New("recorder: a recording is already running")
	ErrNoneActive = errors.New("recorder: no recording is running")
)

// StartOptions describes the meeting being recorded.
type StartOptions struct {
	Title           string
	Platform        string // zoom | google_meet | teams | webex | slack | in_person | other
	Detection       string // auto | manual
	LanguageHint    string // "auto" or BCP 47
	Template        string
	CalendarEventID string
	Participants    []spool.Participant
	Local           bool // process on this computer
}

// Status is a snapshot for the UI.
type Status struct {
	State     string    `json:"state"`
	MeetingID string    `json:"meeting_id,omitempty"`
	Title     string    `json:"title,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	ElapsedMs int64     `json:"elapsed_ms"`
	Platform  string    `json:"platform,omitempty"`
	Local     bool      `json:"local,omitempty"`
}

// Levels are the recent RMS levels of both tracks, 0..1, for a VU meter.
type Levels struct {
	Mic    float64 `json:"mic"`
	System float64 `json:"system"`
}

// Recorder runs at most one session at a time.
type Recorder struct {
	Spool       *spool.Spool
	NewSource   func() (audio.Source, error)
	Clock       audio.Clock   // optional; a wall clock started with each session by default
	ChunkLength time.Duration // default 30 s
	OnChunk     func()        // called after each chunk is stored (wake the uploader)
	OnLevels    func(Levels)  // called about 4 times a second while recording
	Log         *slog.Logger

	mu  sync.Mutex
	cur *session
}

type session struct {
	meeting spool.Meeting
	src     audio.Source
	clock   audio.Clock
	cancel  context.CancelFunc
	done    chan struct{}

	mu     sync.Mutex // guards ch, paused, err
	ch     *chunker.Chunker
	paused bool
	err    error

	lastSystemSound atomic.Int64 // Unix ms: when the others were last heard
}

// soundLevel is the VU level above which a track counts as "someone is
// talking" (about -46 dBFS RMS).
const soundLevel = 0.02

func (r *Recorder) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// Start begins a new recording.
func (r *Recorder) Start(opts StartOptions) (spool.Meeting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		return spool.Meeting{}, ErrBusy
	}
	if opts.Platform == "" {
		opts.Platform = "other"
	}
	if opts.Detection == "" {
		opts.Detection = "manual"
	}
	if opts.LanguageHint == "" {
		opts.LanguageHint = "auto"
	}
	if opts.Template == "" {
		opts.Template = "general"
	}
	m := spool.Meeting{
		ClientID:        uuid.NewString(),
		Title:           opts.Title,
		Platform:        opts.Platform,
		Detection:       opts.Detection,
		LanguageHint:    opts.LanguageHint,
		Template:        opts.Template,
		CalendarEventID: opts.CalendarEventID,
		Participants:    opts.Participants,
		StartedAt:       time.Now().UTC(),
		State:           spool.StateRecording,
		Local:           opts.Local,
	}
	if m.Title == "" {
		m.Title = "Riunione del " + time.Now().Format("02/01/2006 15:04")
	}
	if err := r.Spool.SaveMeeting(m); err != nil {
		return m, err
	}

	src, err := r.NewSource()
	if err != nil {
		_ = r.Spool.DeleteMeeting(m.ClientID)
		return m, err
	}
	if opts.Platform == "in_person" {
		src = audio.MicOnly(src)
	}
	clock := r.Clock
	if clock == nil {
		clock = audio.NewWallClock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	frames, err := src.Start(ctx)
	if err != nil {
		cancel()
		_ = r.Spool.DeleteMeeting(m.ClientID)
		return m, err
	}
	s := &session{meeting: m, src: src, clock: clock, cancel: cancel, done: make(chan struct{})}
	s.ch = chunker.New(chunker.Options{ChunkLength: r.ChunkLength}, func(c chunker.Chunk) {
		if err := r.Spool.PutChunk(m.ClientID, c); err != nil {
			r.log().Error("recorder: store chunk", "err", err)
			s.err = err
			return
		}
		// Keep progress in the record so a crash can be recovered exactly.
		if _, err := r.Spool.Update(m.ClientID, func(x *spool.Meeting) error {
			if x.LastSeq == nil {
				x.LastSeq = map[audio.Track]int{}
			}
			x.LastSeq[c.Track] = c.Seq
			x.DurationMs = max(x.DurationMs, c.StartMs+c.DurationMs)
			return nil
		}); err != nil {
			r.log().Error("recorder: update meeting", "err", err)
		}
		if r.OnChunk != nil {
			r.OnChunk()
		}
	})
	r.cur = s
	go r.loop(ctx, s, frames)
	r.log().Info("recording started", "meeting", m.ClientID)
	return m, nil
}

func (r *Recorder) loop(ctx context.Context, s *session, frames <-chan audio.Frame) {
	defer close(s.done)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	var sumSq [2]float64
	var count [2]int
	n := 0
	for {
		select {
		case <-ctx.Done():
			// Drain what the source already delivered so the tail is kept.
			for f := range frames {
				s.mu.Lock()
				s.ch.Write(f)
				s.mu.Unlock()
			}
			return
		case f, ok := <-frames:
			if !ok {
				return
			}
			s.mu.Lock()
			s.ch.Write(f)
			paused := s.paused
			s.mu.Unlock()
			if !paused {
				i := 0
				if f.Track == audio.TrackSystem {
					i = 1
				}
				for _, v := range f.Samples {
					x := float64(v) / 32768
					sumSq[i] += x * x
				}
				count[i] += len(f.Samples)
			}
		case <-tick.C:
			n++
			if n%4 == 0 {
				s.mu.Lock()
				s.ch.Tick(s.clock())
				s.mu.Unlock()
			}
			var lv [2]float64
			for i := range lv {
				if count[i] > 0 {
					lv[i] = math.Min(1, 4*math.Sqrt(sumSq[i]/float64(count[i])))
				}
			}
			if lv[1] > soundLevel {
				s.lastSystemSound.Store(time.Now().UnixMilli())
			}
			if r.OnLevels != nil {
				r.OnLevels(Levels{Mic: lv[0], System: lv[1]})
			}
			sumSq, count = [2]float64{}, [2]int{}
		}
	}
}

// Status returns the current state.
func (r *Recorder) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cur
	if s == nil {
		return Status{State: StateIdle}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := StateRecording
	if s.paused {
		st = StatePaused
	}
	return Status{
		State: st, MeetingID: s.meeting.ClientID, Title: s.meeting.Title,
		StartedAt: s.meeting.StartedAt, ElapsedMs: s.clock().Milliseconds(), Platform: s.meeting.Platform, Local: s.meeting.Local,
	}
}

// SystemQuietFor tells how long the other participants have been silent in
// the current recording. Without a recording it returns 0.
func (r *Recorder) SystemQuietFor() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return 0
	}
	last := time.UnixMilli(r.cur.lastSystemSound.Load())
	if last.Before(r.cur.meeting.StartedAt) {
		last = r.cur.meeting.StartedAt
	}
	return time.Since(last)
}

// Pause stops keeping audio until Resume. Time keeps running, so the next
// chunk's start_ms reflects the pause.
func (r *Recorder) Pause() error {
	return r.withSession(func(s *session) {
		if !s.paused {
			s.ch.Pause(s.clock())
			s.paused = true
		}
	})
}

// Resume continues after Pause.
func (r *Recorder) Resume() error {
	return r.withSession(func(s *session) {
		if s.paused {
			s.ch.Resume(s.clock())
			s.paused = false
		}
	})
}

func (r *Recorder) withSession(fn func(*session)) error {
	r.mu.Lock()
	s := r.cur
	r.mu.Unlock()
	if s == nil {
		return ErrNoneActive
	}
	s.mu.Lock()
	fn(s)
	s.mu.Unlock()
	return nil
}

// AddNote stores a note at the current position of the recording.
func (r *Recorder) AddNote(text string) error {
	r.mu.Lock()
	s := r.cur
	r.mu.Unlock()
	if s == nil {
		return ErrNoneActive
	}
	offset := s.clock().Milliseconds()
	_, err := r.Spool.Update(s.meeting.ClientID, func(m *spool.Meeting) error {
		m.Notes = append(m.Notes, spool.Note{OffsetMs: offset, Text: text})
		return nil
	})
	return err
}

// Forget deletes the last part of the recording, here and, through the
// uploader, on the backend.
func (r *Recorder) Forget(last time.Duration) error {
	r.mu.Lock()
	s := r.cur
	r.mu.Unlock()
	if s == nil {
		return ErrNoneActive
	}
	s.mu.Lock()
	now := s.clock()
	if !s.paused {
		s.ch.Cut(now) // what is still in memory goes to disk, to be silenced there
	}
	s.mu.Unlock()
	to := now.Milliseconds() + 1
	if err := r.Spool.Forget(s.meeting.ClientID, process.Range{From: max(0, to-last.Milliseconds()), To: to}); err != nil {
		return err
	}
	if r.OnChunk != nil {
		r.OnChunk()
	}
	return nil
}

// Stop ends the recording and hands the meeting to the uploader.
func (r *Recorder) Stop() (spool.Meeting, error) {
	s, err := r.end()
	if err != nil {
		return spool.Meeting{}, err
	}
	end := s.clock()
	s.mu.Lock()
	last := s.ch.Flush(end)
	chunkErr := s.err
	s.mu.Unlock()
	m, err := r.Spool.Update(s.meeting.ClientID, func(m *spool.Meeting) error {
		m.State = spool.StateFinalizing
		m.EndedAt = time.Now().UTC()
		m.DurationMs = end.Milliseconds()
		m.LastSeq = last
		return nil
	})
	if err != nil {
		return m, err
	}
	if r.OnChunk != nil {
		r.OnChunk()
	}
	r.log().Info("recording stopped", "meeting", m.ClientID, "duration_ms", m.DurationMs)
	return m, chunkErr
}

// Discard ends the recording and deletes everything recorded locally. If
// chunks were already uploaded, the caller must also delete the meeting on
// the backend.
func (r *Recorder) Discard() (spool.Meeting, error) {
	s, err := r.end()
	if err != nil {
		return spool.Meeting{}, err
	}
	m, _ := r.Spool.Meeting(s.meeting.ClientID)
	return m, r.Spool.DeleteMeeting(s.meeting.ClientID)
}

func (r *Recorder) end() (*session, error) {
	r.mu.Lock()
	s := r.cur
	r.cur = nil
	r.mu.Unlock()
	if s == nil {
		return nil, ErrNoneActive
	}
	_ = s.src.Stop()
	s.cancel()
	<-s.done
	return s, nil
}
