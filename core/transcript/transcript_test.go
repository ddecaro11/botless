package transcript

import (
	"strings"
	"testing"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/stt"
)

func TestBuildSplitsAtSpeakerChangeAndDropsEcho(t *testing.T) {
	word := func(at int64, s string) stt.Word { return stt.Word{StartMs: at, EndMs: at + 300, Text: " " + s} }
	in := Input{
		System: []stt.Segment{{StartMs: 0, EndMs: 4000, Text: "partiamo dal budget va bene sono d'accordo", Words: []stt.Word{
			word(0, "partiamo"), word(500, "dal"), word(900, "budget"), word(2100, "va"), word(2400, "bene"), word(2800, "sono"), word(3300, "d'accordo")}}},
		SystemTurns: []stt.Turn{{StartMs: 0, EndMs: 1500, Speaker: 4}, {StartMs: 2000, EndMs: 4000, Speaker: 1}, {StartMs: 1600, EndMs: 1700, Speaker: 9}},
		Mic: []stt.Segment{
			{StartMs: 100, EndMs: 1400, Text: "Partiamo dal budget."}, // the loudspeakers
			{StartMs: 5000, EndMs: 7000, Text: "Allora procediamo così."},
		},
	}
	got := Build(in)
	var s []string
	for _, g := range got {
		s = append(s, g.Speaker.Label+": "+g.Text)
	}
	want := "speaker_1: partiamo dal budget|speaker_2: va bene sono d'accordo|me: Allora procediamo così."
	if strings.Join(s, "|") != want {
		t.Fatalf("got %q", s)
	}
}

func TestInPersonHasNoMe(t *testing.T) {
	got := Build(Input{InPerson: true, Mic: []stt.Segment{{EndMs: 900, Text: "ciao"}}})
	if len(got) != 1 || got[0].Speaker.Label != "speaker_1" || got[0].Speaker.Track != "mic" {
		t.Fatalf("got %+v", got)
	}
}

func TestExports(t *testing.T) {
	tr := meeting.Transcript{Segments: []meeting.Segment{{Speaker: meeting.Speaker{Label: "speaker_1"}, StartMs: 3723004, EndMs: 3724000, Text: "a < b"}}}
	if s := SRT(tr); !strings.Contains(s, "01:02:03,004 --> 01:02:04,000\nPartecipante 1: a < b") {
		t.Error(s)
	}
	if s := VTT(tr); !strings.Contains(s, "<v Partecipante 1>a &lt; b") {
		t.Error(s)
	}
	if s := Text(tr); !strings.HasPrefix(s, "[1:02:03]") {
		t.Error(s)
	}
}

func TestGuess(t *testing.T) {
	g := func(s string) string { return Guess([]meeting.Segment{{Text: s}}) }
	if l := g("allora il budget che abbiamo non è quello della riunione"); l != "it" {
		t.Error(l)
	}
	if l := g("so the budget that we have is not what you said"); l != "en" {
		t.Error(l)
	}
	if l := g("ok"); l != "" {
		t.Error(l)
	}
}
