// Package process holds the steps between audio and summary that are the same
// on the server and on the device: where to cut, what to forget, who spoke.
package process

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/transcript"
	"github.com/ddecaro11/botless/core/wav"
)

// Range of time the user asked to forget.
type Range struct {
	From int64 `json:"from_ms"`
	To   int64 `json:"to_ms"`
}

// Run is a stretch of audio without holes.
type Run struct {
	StartMs int64
	PCM     []int16
}

// EndMs is where the audio ends.
func (r Run) EndMs() int64 { return r.StartMs + wav.Ms(len(r.PCM)) }

// Silence overwrites with zeros the part of a chunk inside the ranges and
// reports whether anything changed.
func Silence(pcm []int16, startMs int64, rs []Range) bool {
	changed := false
	for _, r := range rs {
		a := max(0, wav.Samples(r.From-startMs))
		b := min(len(pcm), wav.Samples(r.To-startMs))
		if a < b {
			clear(pcm[a:b])
			changed = true
		}
	}
	return changed
}

// Forget drops what was said inside the ranges.
func Forget(segs []stt.Segment, rs []Range) []stt.Segment {
	for _, r := range rs {
		out := []stt.Segment{}
		for _, s := range segs {
			if s.EndMs <= r.From || s.StartMs >= r.To {
				out = append(out, s)
				continue
			}
			var before, after []stt.Word
			for _, w := range s.Words {
				if w.EndMs <= r.From {
					before = append(before, w)
				} else if w.StartMs >= r.To {
					after = append(after, w)
				}
			}
			for _, ws := range [][]stt.Word{before, after} {
				if len(ws) == 0 {
					continue
				}
				var b strings.Builder
				for _, w := range ws {
					b.WriteString(w.Text)
				}
				out = append(out, stt.Segment{StartMs: ws[0].StartMs, EndMs: ws[len(ws)-1].EndMs, Text: strings.TrimSpace(b.String()), Words: ws, Language: s.Language})
			}
		}
		segs = out
	}
	return segs
}

// Shift moves segments later by ms.
func Shift(segs []stt.Segment, ms int64) {
	for i := range segs {
		segs[i].StartMs += ms
		segs[i].EndMs += ms
		for j := range segs[i].Words {
			segs[i].Words[j].StartMs += ms
			segs[i].Words[j].EndMs += ms
		}
	}
}

// QuietPoint finds where to cut without splitting a word: the quietest moment
// of the last eight seconds.
func QuietPoint(pcm []int16) int {
	const frame = wav.Rate / 5
	best, level := len(pcm), 2.0
	for a := max(wav.Rate, len(pcm)-8*wav.Rate); a+frame <= len(pcm); a += frame / 2 {
		if l := wav.RMS(pcm[a : a+frame]); l <= level {
			best, level = a+frame/2, l
		}
	}
	return best
}

// Timeline is a whole track without its pauses, with the way back to real time.
type Timeline struct {
	PCM    []int16
	pieces []piece
}

type piece struct{ atMs, startMs int64 }

// Add appends a run of audio.
func (t *Timeline) Add(r Run) {
	t.pieces = append(t.pieces, piece{wav.Ms(len(t.PCM)), r.StartMs})
	t.PCM = append(t.PCM, r.PCM...)
}

// Real converts a position in PCM to the time of the meeting.
func (t Timeline) Real(ms int64) int64 {
	i := sort.Search(len(t.pieces), func(i int) bool { return t.pieces[i].atMs > ms }) - 1
	if i < 0 {
		return ms
	}
	return t.pieces[i].startMs + ms - t.pieces[i].atMs
}

// Voices computes a voiceprint per speaker from up to 20 s of their longest turns.
func Voices(e stt.Embedder, pcm []int16, turns []stt.Turn) map[string][]float32 {
	by := map[int][]stt.Turn{}
	for _, t := range turns {
		by[t.Speaker] = append(by[t.Speaker], t)
	}
	out := map[string][]float32{}
	for s, ts := range by {
		sort.Slice(ts, func(i, j int) bool { return ts[i].EndMs-ts[i].StartMs > ts[j].EndMs-ts[j].StartMs })
		var clip []int16
		for _, t := range ts {
			a, b := wav.Samples(t.StartMs), min(wav.Samples(t.EndMs), len(pcm))
			if a < b {
				clip = append(clip, pcm[a:b]...)
			}
			if len(clip) > 20*wav.Rate {
				break
			}
		}
		if len(clip) < 3*wav.Rate {
			continue
		}
		if v, err := e.Embed(clip); err == nil {
			out[fmt.Sprintf("speaker_%d", s+1)] = v
		}
	}
	return out
}

// Cosine similarity.
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return ab / math.Sqrt(aa*bb)
}

// Voice of a known person.
type Voice struct {
	Name, Email string
	Embedding   []float32
}

// Who is what is known about the people of a meeting.
type Who struct {
	Participants []meeting.Participant
	Me           meeting.Participant
	InPerson     bool                           // or imported: the user's voice is among the speakers
	Fixed        map[string]meeting.Participant // names given by the user, by label
	Voices       map[string][]float32           // heard in this meeting, by label
	Known        []Voice
}

// Identify names the speakers it is sure about: the user's corrections first,
// then voices heard in other meetings, then the only possible participant.
func Identify(segs []meeting.Segment, w Who) {
	names := map[string]meeting.Participant{}
	labels := map[string]bool{}
	for _, s := range segs {
		if s.Speaker.Label != "me" {
			labels[s.Speaker.Label] = true
		}
	}
	for l, who := range w.Fixed {
		names[l] = who
	}
	invited := map[string]bool{}
	for _, x := range w.Participants {
		invited[strings.ToLower(x.Email)] = true
		invited[strings.ToLower(x.Name)] = true
	}
	delete(invited, "")
	taken := map[string]bool{}
	order := make([]string, 0, len(w.Voices))
	for l := range w.Voices {
		order = append(order, l)
	}
	sort.Strings(order)
	for _, label := range order {
		if _, ok := names[label]; ok {
			continue
		}
		best, second, who := 0.0, 0.0, Voice{}
		for _, k := range w.Known {
			// With a guest list, only the guests are candidates.
			if len(w.Participants) > 0 && !invited[strings.ToLower(k.Email)] && !invited[strings.ToLower(k.Name)] {
				continue
			}
			if c := Cosine(w.Voices[label], k.Embedding); c > best {
				best, second, who = c, best, k
			} else if c > second {
				second = c
			}
		}
		if best >= 0.6 && best-second >= 0.03 && !taken[who.Name] {
			taken[who.Name] = true
			names[label] = meeting.Participant{Name: who.Name, Email: who.Email}
		}
	}
	var others []meeting.Participant
	for _, x := range w.Participants {
		if !strings.EqualFold(x.Email, w.Me.Email) || x.Email == "" {
			others = append(others, x)
		}
	}
	if len(others) == 1 && len(labels) == 1 && !w.InPerson {
		for l := range labels {
			if _, ok := names[l]; !ok {
				names[l] = others[0]
			}
		}
	}
	for i := range segs {
		s := &segs[i].Speaker
		if who, ok := names[s.Label]; ok {
			s.Participant = &who
		}
	}
}

// Entry of the dictionary: a word and the ways it gets misheard.
type Entry struct {
	Word     string   `json:"word"`
	Replaces []string `json:"replaces"`
}

// Correct applies the spellings of the dictionary.
func Correct(list []Entry, segs []meeting.Segment) {
	for _, e := range list {
		wrong := []string{regexp.QuoteMeta(e.Word)}
		for _, w := range e.Replaces {
			if w = strings.TrimSpace(w); w != "" {
				wrong = append(wrong, regexp.QuoteMeta(w))
			}
		}
		re, err := regexp.Compile(`(?i)(^|[^\p{L}\p{N}])(` + strings.Join(wrong, "|") + `)($|[^\p{L}\p{N}])`)
		if err != nil {
			continue
		}
		for i := range segs {
			segs[i].Text = re.ReplaceAllString(segs[i].Text, "${1}"+strings.ReplaceAll(e.Word, "$", "$$")+"${3}")
		}
	}
}

// Finish builds the transcript from what was recognized and who was heard.
func Finish(in transcript.Input, hint string) meeting.Transcript {
	t := meeting.Transcript{Segments: transcript.Build(in), Language: transcript.Language(in.Mic, in.System)}
	if t.Segments == nil {
		t.Segments = []meeting.Segment{}
	}
	if t.Language == "" {
		t.Language = transcript.Guess(t.Segments)
	}
	if t.Language == "" && hint != "auto" {
		t.Language = hint
	}
	return t
}
