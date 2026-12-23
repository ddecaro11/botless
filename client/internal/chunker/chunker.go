// Package chunker cuts each track into fixed-length WAV chunks that the
// uploader sends while the meeting is still running.
//
// Timeline rules (they are part of the backend contract):
//   - every chunk carries start_ms, measured from the meeting start on a
//     clock shared by both tracks;
//   - seq counts from 0 per track with no holes;
//   - holes in the audio (a device that delivers nothing, dropped frames) are
//     filled with silence, so within a recording segment chunks are contiguous;
//   - a pause ends the current chunk early; after it the next chunk starts at
//     the resume time, so start_ms jumps forward.
package chunker

import (
	"time"

	"botless/client/internal/audio"
)

// Chunk is a finished piece of one track.
type Chunk struct {
	Track      audio.Track `json:"track"`
	Seq        int         `json:"seq"`
	StartMs    int64       `json:"start_ms"`
	DurationMs int64       `json:"duration_ms"`
	WAV        []byte      `json:"-"`
}

// Options configures a Chunker.
type Options struct {
	// ChunkLength is the target length of a chunk; default 30 s.
	ChunkLength time.Duration
	// GapTolerance is the largest hole left as is before it is filled with
	// silence; default 200 ms.
	GapTolerance time.Duration
	// MaxLag is how far a silent track may fall behind the clock before Tick
	// pads it; default 1 s.
	MaxLag time.Duration
}

type trackState struct {
	buf      []int16
	bufStart int64 // sample position of buf[0]
	end      int64 // sample position just after the last sample seen
	seq      int
	resumeAt int64 // position the next segment starts at
}

// Chunker is not safe for concurrent use.
type Chunker struct {
	opts   Options
	size   int64
	emit   func(Chunk)
	tracks map[audio.Track]*trackState
	paused bool
}

// New returns a Chunker that calls emit for every finished chunk.
func New(opts Options, emit func(Chunk)) *Chunker {
	if opts.ChunkLength <= 0 {
		opts.ChunkLength = 30 * time.Second
	}
	if opts.GapTolerance <= 0 {
		opts.GapTolerance = 200 * time.Millisecond
	}
	if opts.MaxLag <= 0 {
		opts.MaxLag = time.Second
	}
	c := &Chunker{opts: opts, size: audio.SamplesFor(opts.ChunkLength), emit: emit, tracks: map[audio.Track]*trackState{}}
	for _, t := range audio.Tracks {
		c.tracks[t] = &trackState{}
	}
	return c
}

// Write adds a frame. Frames that arrive while paused are ignored.
func (c *Chunker) Write(f audio.Frame) {
	if c.paused || len(f.Samples) == 0 {
		return
	}
	st := c.tracks[f.Track]
	if st == nil {
		return
	}
	pos := audio.SamplesFor(f.At)
	samples := f.Samples
	if pos < st.end {
		// Overlap with what we already have (clock jitter, or padding that
		// ran ahead of a late frame): drop the overlapping part.
		skip := st.end - pos
		if skip >= int64(len(samples)) {
			return
		}
		samples = samples[skip:]
		pos = st.end
	}
	if len(st.buf) == 0 && st.end <= st.resumeAt {
		// First audio of a segment: the segment starts at the resume point and
		// any lead-in is silence.
		st.bufStart, st.end = st.resumeAt, st.resumeAt
	}
	if gap := pos - st.end; gap > audio.SamplesFor(c.opts.GapTolerance) {
		c.pad(f.Track, st, gap)
	}
	// A smaller gap is clock jitter: the frame is butted against the previous one.
	st.buf = append(st.buf, samples...)
	st.end += int64(len(samples))
	c.drain(f.Track, st, false)
}

// Tick pads tracks that have fallen silent so chunks keep flowing at a steady
// pace. Call it about once a second with the current clock time.
func (c *Chunker) Tick(now time.Duration) {
	if c.paused {
		return
	}
	target := audio.SamplesFor(now - c.opts.MaxLag/4)
	for _, t := range audio.Tracks {
		st := c.tracks[t]
		if len(st.buf) == 0 && st.end <= st.resumeAt {
			st.bufStart, st.end = st.resumeAt, st.resumeAt
		}
		if audio.SamplesFor(now)-st.end > audio.SamplesFor(c.opts.MaxLag) && target > st.end {
			c.pad(t, st, target-st.end)
			c.drain(t, st, false)
		}
	}
}

// Pause closes the current segment at time at: every track is padded to it
// and its partial chunk is emitted.
func (c *Chunker) Pause(at time.Duration) {
	if c.paused {
		return
	}
	c.closeSegment(at)
	c.paused = true
}

// Resume starts a new segment at time at.
func (c *Chunker) Resume(at time.Duration) {
	if !c.paused {
		return
	}
	pos := audio.SamplesFor(at)
	for _, st := range c.tracks {
		st.resumeAt, st.end, st.bufStart = pos, pos, pos
	}
	c.paused = false
}

// Cut emits what every track holds, without interrupting the recording.
func (c *Chunker) Cut(at time.Duration) {
	if !c.paused {
		c.closeSegment(at)
	}
}

// Flush ends the recording at time at and returns the last seq emitted per
// track (-1 if the track produced no chunk).
func (c *Chunker) Flush(at time.Duration) map[audio.Track]int {
	if !c.paused {
		c.closeSegment(at)
		c.paused = true
	}
	last := map[audio.Track]int{}
	for _, t := range audio.Tracks {
		last[t] = c.tracks[t].seq - 1
	}
	return last
}

func (c *Chunker) closeSegment(at time.Duration) {
	end := audio.SamplesFor(at)
	for _, t := range audio.Tracks {
		st := c.tracks[t]
		if len(st.buf) == 0 && st.end <= st.resumeAt {
			st.bufStart, st.end = st.resumeAt, st.resumeAt
		}
		if end > st.end {
			c.pad(t, st, end-st.end)
		}
		c.drain(t, st, true)
	}
}

func (c *Chunker) pad(_ audio.Track, st *trackState, n int64) {
	if len(st.buf) == 0 {
		st.bufStart = st.end
	}
	st.buf = append(st.buf, make([]int16, n)...)
	st.end += n
}

func (c *Chunker) drain(t audio.Track, st *trackState, all bool) {
	for int64(len(st.buf)) >= c.size || (all && len(st.buf) > 0) {
		n := min(int64(len(st.buf)), c.size)
		c.emit(Chunk{
			Track:      t,
			Seq:        st.seq,
			StartMs:    st.bufStart * 1000 / audio.SampleRate,
			DurationMs: n * 1000 / audio.SampleRate,
			WAV:        EncodeWAV(st.buf[:n], audio.SampleRate),
		})
		st.seq++
		st.bufStart += n
		st.buf = append([]int16(nil), st.buf[n:]...)
	}
	if len(st.buf) == 0 {
		st.bufStart = st.end
	}
}
