//go:build cgo

package speech

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/transcript"
	"github.com/ddecaro11/botless/core/wav"
)

// TestCall runs the real models on a synthetic call: "me" on the microphone,
// two voices on the system track. It needs the models of the catalogue.
func TestCall(t *testing.T) {
	dir := os.Getenv("BOTLESS_MODELS")
	if dir == "" {
		t.Skip("BOTLESS_MODELS not set")
	}
	e, err := New(FromDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	load := func(n string) []int16 {
		b, err := os.ReadFile("../../testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		pcm, err := wav.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		return pcm
	}
	mic, sys := load("mic.wav"), load("system.wav")
	ctx := context.Background()
	m, err := e.Transcribe(ctx, mic, stt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.Transcribe(ctx, sys, stt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	turns, err := e.Diarize(ctx, sys, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range turns {
		t.Logf("turn %d-%d voice %d", x.StartMs, x.EndMs, x.Speaker)
	}
	segs := transcript.Build(transcript.Input{Mic: m, System: s, SystemTurns: turns})
	voices := map[string]bool{}
	all := ""
	for _, x := range segs {
		t.Logf("%s %s: %s", transcript.Clock(x.StartMs), x.Speaker.Label, x.Text)
		voices[x.Speaker.Label] = true
		all += strings.ToLower(x.Text) + " "
	}
	if len(voices) != 3 {
		t.Errorf("voices: %v", voices)
	}
	for _, w := range []string{"budget", "traduzione", "fornitore", "venerdì", "direzione"} {
		if !strings.Contains(all, w) {
			t.Errorf("missing %q", w)
		}
	}
	if l := transcript.Guess(segs); l != "it" {
		t.Errorf("language %q", l)
	}
	owner := map[string]string{}
	for _, x := range segs {
		owner[x.Text] = x.Speaker.Label
	}
	luca, contract := "a", "b"
	for text, who := range owner {
		if strings.Contains(text, "Luca") {
			luca = who
		}
		if strings.Contains(text, "contratto") {
			contract = who
		}
	}
	if luca != contract {
		t.Errorf("the same voice got two labels: %s, %s", luca, contract)
	}
	// A voiceprint can be computed.
	a, _ := e.Embed(sys[:wav.Rate*13])
	if len(a) == 0 {
		t.Error("no voiceprint")
	}
}
