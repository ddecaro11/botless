// Package transcript turns the output of the speech engines into the final
// transcript: who said what, on which track, without the echo of the speakers.
package transcript

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/stt"
)

// Input of Build. Turns may be nil when diarization did not run.
type Input struct {
	Mic, System           []stt.Segment
	MicTurns, SystemTurns []stt.Turn
	// InPerson meetings have everyone on the microphone, so nobody is "me".
	InPerson bool
}

// Build merges both tracks in time order.
func Build(in Input) []meeting.Segment {
	system := Attribute(in.System, Clean(in.SystemTurns), "system", 0)
	var mic []meeting.Segment
	if in.InPerson {
		mic = Attribute(in.Mic, Clean(in.MicTurns), "mic", 0)
	} else {
		for _, s := range in.Mic {
			mic = append(mic, meeting.Segment{Speaker: meeting.Speaker{Label: "me", Track: "mic"}, StartMs: s.StartMs, EndMs: s.EndMs, Text: strings.TrimSpace(s.Text)})
		}
		mic = DropEcho(mic, system)
	}
	all := append(mic, system...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].StartMs < all[j].StartMs })
	return Join(all)
}

// Clean drops voices heard for less than a second in total, which are nearly
// always noise, and renumbers the others in order of appearance.
func Clean(turns []stt.Turn) []stt.Turn {
	total := map[int]int64{}
	for _, t := range turns {
		total[t.Speaker] += t.EndMs - t.StartMs
	}
	id := map[int]int{}
	var out []stt.Turn
	for _, t := range turns {
		if total[t.Speaker] < 1000 && len(total) > 1 {
			continue
		}
		if _, ok := id[t.Speaker]; !ok {
			id[t.Speaker] = len(id)
		}
		t.Speaker = id[t.Speaker]
		out = append(out, t)
	}
	return out
}

// speakerAt returns the voice overlapping [a,b] the most, or the nearest one.
func speakerAt(turns []stt.Turn, a, b int64) int {
	best, bestOverlap, near, nearDist := -1, int64(0), 0, int64(1<<62)
	for _, t := range turns {
		if o := min(b, t.EndMs) - max(a, t.StartMs); o > bestOverlap {
			best, bestOverlap = t.Speaker, o
		}
		if d := max(t.StartMs-b, a-t.EndMs, 0); d < nearDist {
			near, nearDist = t.Speaker, d
		}
	}
	if best >= 0 {
		return best
	}
	return near
}

// Attribute gives each segment a speaker, splitting it where the voice changes
// if the engine reported word times.
func Attribute(segs []stt.Segment, turns []stt.Turn, track string, first int) []meeting.Segment {
	label := func(n int) meeting.Speaker {
		return meeting.Speaker{Label: fmt.Sprintf("speaker_%d", first+n+1), Track: track}
	}
	var out []meeting.Segment
	for _, s := range segs {
		if len(turns) == 0 || len(s.Words) == 0 {
			n := 0
			if len(turns) > 0 {
				n = speakerAt(turns, s.StartMs, s.EndMs)
			}
			out = append(out, meeting.Segment{Speaker: label(n), StartMs: s.StartMs, EndMs: s.EndMs, Text: strings.TrimSpace(s.Text)})
			continue
		}
		who := make([]int, len(s.Words))
		for i, w := range s.Words {
			who[i] = speakerAt(turns, w.StartMs, w.EndMs)
		}
		smooth(who)
		for i := 0; i < len(who); {
			j := i
			var b strings.Builder
			for ; j < len(who) && who[j] == who[i]; j++ {
				b.WriteString(s.Words[j].Text)
			}
			seg := meeting.Segment{Speaker: label(who[i]), StartMs: s.Words[i].StartMs, EndMs: s.Words[j-1].EndMs, Text: strings.TrimSpace(b.String())}
			if i == 0 {
				seg.StartMs = s.StartMs
			}
			if j == len(who) {
				seg.EndMs = s.EndMs
			} else {
				seg.EndMs = max(seg.EndMs, s.Words[j].StartMs)
			}
			if seg.Text != "" {
				out = append(out, seg)
			}
			i = j
		}
	}
	return out
}

// smooth removes one-word flips between two stretches of the same voice.
func smooth(who []int) {
	for i := 1; i+1 < len(who); i++ {
		if who[i] != who[i-1] && who[i-1] == who[i+1] {
			who[i] = who[i-1]
		}
	}
}

// Words splits text in lower-case words without punctuation.
func Words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// DropEcho removes from the microphone what the loudspeakers played: text that
// is also on the system track at about the same time.
func DropEcho(mic, system []meeting.Segment) []meeting.Segment {
	var out []meeting.Segment
	for _, m := range mic {
		w := Words(m.Text)
		heard := map[string]int{}
		for _, s := range system {
			if s.StartMs < m.EndMs+1500 && s.EndMs > m.StartMs-1500 {
				for _, x := range Words(s.Text) {
					heard[x]++
				}
			}
		}
		same := 0
		for _, x := range w {
			if heard[x] > 0 {
				heard[x]--
				same++
			}
		}
		// Short answers ("sì", "ok") may legitimately repeat; keep them.
		if len(w) >= 3 && float64(same) >= 0.75*float64(len(w)) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// Join merges neighbouring segments of one speaker into readable paragraphs.
func Join(segs []meeting.Segment) []meeting.Segment {
	var out []meeting.Segment
	for _, s := range segs {
		if s.Text == "" {
			continue
		}
		if n := len(out); n > 0 {
			p := &out[n-1]
			if p.Speaker.Label == s.Speaker.Label && s.StartMs-p.EndMs < 1500 && s.EndMs-p.StartMs < 45000 {
				p.Text += " " + s.Text
				p.EndMs = max(p.EndMs, s.EndMs)
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// Language returns the most spoken language, by amount of text.
func Language(segs ...[]stt.Segment) string {
	n := map[string]int{}
	for _, list := range segs {
		for _, s := range list {
			if s.Language != "" {
				n[normLang(s.Language)] += len(s.Text)
			}
		}
	}
	best := ""
	for l, c := range n {
		if best == "" || c > n[best] || c == n[best] && l < best {
			best = l
		}
	}
	return best
}

func normLang(l string) string {
	l = strings.ToLower(l)
	for name, code := range map[string]string{"italian": "it", "english": "en", "spanish": "es", "french": "fr", "german": "de", "portuguese": "pt", "dutch": "nl"} {
		if l == name {
			return code
		}
	}
	return strings.SplitN(l, "-", 2)[0]
}

var stop = map[string]string{
	"it": "il lo la gli che di è non per una sono con del della anche questo ho abbiamo però quindi perché",
	"en": "the and is you that of to it we this have for are not with but so what be",
	"es": "el los las que es no una por con para pero está esto tenemos muy porque y como más lo",
	"fr": "le les des est que je vous nous pas une pour dans c'est et avec mais ce sur qui ça",
	"de": "der die das und ist nicht wir ich ein eine zu auf mit haben auch für aber es sind dass",
}

// Guess recognizes the language from common words, for engines that do not say
// it. It returns "" when the text is too short to tell.
func Guess(segs []meeting.Segment) string {
	freq := map[string]int{}
	total := 0
	for _, s := range segs {
		for _, w := range Words(s.Text) {
			freq[w]++
			total++
		}
	}
	best, score := "", 0
	for _, l := range []string{"it", "en", "es", "fr", "de"} {
		n := 0
		for _, w := range strings.Fields(stop[l]) {
			n += freq[w]
		}
		if n > score {
			best, score = l, n
		}
	}
	if score < 2 || score*25 < total {
		return ""
	}
	return best
}
