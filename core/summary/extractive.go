package summary

import (
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/transcript"
)

var (
	actionRE = regexp.MustCompile(`(?i)\b(mando|invio|preparo|mi occupo|ci penso io|devi|dobbiamo|dovresti|entro (lunedì|martedì|mercoledì|giovedì|venerdì|domani|fine)|i'll|i will|we need to|can you|by (monday|tuesday|wednesday|thursday|friday|tomorrow))\b`)
	decideRE = regexp.MustCompile(`(?i)(abbiamo deciso|decidiamo|siamo d'accordo|allora facciamo|confermato|we decided|we agreed|let's go with)`)
	sentence = regexp.MustCompile(`[^.!?]+[.!?]*`)
)

// extractive picks sentences from the transcript without a language model. It
// keeps the product usable when none is configured, and says so in Engine.
func (in Input) extractive() meeting.Summary {
	type cand struct {
		text  string
		seg   int
		score float64
		order int
	}
	freq := map[string]float64{}
	var all []cand
	for i, s := range in.Transcript.Segments {
		for _, t := range sentence.FindAllString(s.Text, -1) {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			all = append(all, cand{text: t, seg: i, order: len(all)})
			for _, w := range transcript.Words(t) {
				if len(w) > 4 {
					freq[w]++
				}
			}
		}
	}
	a := answer{Language: in.Transcript.Language}
	used := map[int]bool{}
	for i, c := range all {
		w := transcript.Words(c.text)
		if len(w) < 4 {
			continue
		}
		it := item{Text: c.text, Lines: []int{c.seg + 1}}
		if decideRE.MatchString(c.text) && len(a.Decisions) < 10 {
			a.Decisions = append(a.Decisions, it)
			used[i] = true
		} else if actionRE.MatchString(c.text) && len(a.ActionItems) < 15 {
			var x struct {
				item
				Owner   string `json:"owner"`
				DueDate string `json:"due_date"`
			}
			x.item = it
			a.ActionItems = append(a.ActionItems, x)
			used[i] = true
		}
		for _, x := range w {
			all[i].score += freq[x]
		}
		all[i].score /= math.Sqrt(float64(len(w)) + 5)
	}
	best := []cand{}
	for i, c := range all {
		if !used[i] && c.score > 0 {
			best = append(best, c)
		}
	}
	sort.SliceStable(best, func(i, j int) bool { return best[i].score > best[j].score })
	best = best[:min(len(best), 7)]
	sort.Slice(best, func(i, j int) bool { return best[i].order < best[j].order })
	for _, c := range best {
		a.KeyPoints = append(a.KeyPoints, item{Text: c.text, Lines: []int{c.seg + 1}})
	}
	for _, n := range in.Notes {
		a.KeyPoints = append(a.KeyPoints, item{Text: n.Text})
	}
	s := in.finish(a, "extractive")
	return s
}
