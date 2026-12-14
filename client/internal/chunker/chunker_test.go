package chunker

import (
	"testing"
	"time"

	"botless/client/internal/audio"
)

func frame(tr audio.Track, at time.Duration, d time.Duration, v int16) audio.Frame {
	s := make([]int16, audio.SamplesFor(d))
	for i := range s {
		s[i] = v
	}
	return audio.Frame{Track: tr, At: at, Samples: s}
}

func collect() (*[]Chunk, func(Chunk)) {
	var out []Chunk
	return &out, func(c Chunk) { out = append(out, c) }
}

func TestContiguousChunks(t *testing.T) {
	out, emit := collect()
	c := New(Options{ChunkLength: time.Second}, emit)
	for at := time.Duration(0); at < 2500*time.Millisecond; at += 100 * time.Millisecond {
		c.Write(frame(audio.TrackMic, at, 100*time.Millisecond, 1))
	}
	last := c.Flush(2500 * time.Millisecond)
	var mic []Chunk
	for _, ch := range *out {
		if ch.Track == audio.TrackMic {
			mic = append(mic, ch)
		}
	}
	if len(mic) != 3 || last[audio.TrackMic] != 2 {
		t.Fatalf("got %d mic chunks, last %v", len(mic), last)
	}
	want := []struct{ start, dur int64 }{{0, 1000}, {1000, 1000}, {2000, 500}}
	for i, w := range want {
		if mic[i].Seq != i || mic[i].StartMs != w.start || mic[i].DurationMs != w.dur {
			t.Errorf("chunk %d = seq %d start %d dur %d, want %d/%d", i, mic[i].Seq, mic[i].StartMs, mic[i].DurationMs, w.start, w.dur)
		}
		samples, rate, err := DecodeWAV(mic[i].WAV)
		if err != nil || rate != audio.SampleRate || int64(len(samples)) != w.dur*16 {
			t.Errorf("chunk %d WAV: %d samples at %d Hz, err %v", i, len(samples), rate, err)
		}
	}
}

func TestGapIsFilledWithSilence(t *testing.T) {
	out, emit := collect()
	c := New(Options{ChunkLength: time.Second}, emit)
	c.Write(frame(audio.TrackSystem, 0, 200*time.Millisecond, 7))
	c.Write(frame(audio.TrackSystem, 700*time.Millisecond, 300*time.Millisecond, 7)) // 500 ms hole
	c.Flush(time.Second)
	var ch Chunk
	for _, x := range *out {
		if x.Track == audio.TrackSystem {
			ch = x
		}
	}
	if ch.DurationMs != 1000 {
		t.Fatalf("system chunk: seq %d start %d dur %d", ch.Seq, ch.StartMs, ch.DurationMs)
	}
	s, _, _ := DecodeWAV(ch.WAV)
	if s[100] != 7 || s[audio.SamplesFor(400*time.Millisecond)] != 0 || s[audio.SamplesFor(800*time.Millisecond)] != 7 {
		t.Fatal("hole not filled with silence at the right place")
	}
}

func TestSilentTrackKeepsPaceOnTick(t *testing.T) {
	out, emit := collect()
	c := New(Options{ChunkLength: time.Second, MaxLag: time.Second}, emit)
	// Only the mic delivers audio; the system track never does.
	for at := time.Duration(0); at < 3*time.Second; at += 100 * time.Millisecond {
		c.Write(frame(audio.TrackMic, at, 100*time.Millisecond, 1))
		c.Tick(at + 100*time.Millisecond)
	}
	n := 0
	for _, ch := range *out {
		if ch.Track == audio.TrackSystem {
			if ch.StartMs != int64(n)*1000 {
				t.Errorf("system chunk %d starts at %d", n, ch.StartMs)
			}
			n++
		}
	}
	if n < 1 {
		t.Fatal("silent system track produced no chunk while the meeting ran")
	}
}

func TestPauseResume(t *testing.T) {
	out, emit := collect()
	c := New(Options{ChunkLength: time.Second}, emit)
	c.Write(frame(audio.TrackMic, 0, 600*time.Millisecond, 1))
	c.Pause(600 * time.Millisecond)
	c.Write(frame(audio.TrackMic, 700*time.Millisecond, 100*time.Millisecond, 1)) // ignored
	c.Resume(5 * time.Second)
	c.Write(frame(audio.TrackMic, 5*time.Second, 1000*time.Millisecond, 1))
	last := c.Flush(6 * time.Second)

	var mic []Chunk
	for _, ch := range *out {
		if ch.Track == audio.TrackMic {
			mic = append(mic, ch)
		}
	}
	if len(mic) != 2 || last[audio.TrackMic] != 1 {
		t.Fatalf("got %d mic chunks", len(mic))
	}
	if mic[0].StartMs != 0 || mic[0].DurationMs != 600 || mic[1].StartMs != 5000 || mic[1].DurationMs != 1000 {
		t.Fatalf("bad timeline: %d+%d, %d+%d", mic[0].StartMs, mic[0].DurationMs, mic[1].StartMs, mic[1].DurationMs)
	}
	// Seq has no holes across the pause.
	if mic[1].Seq != mic[0].Seq+1 {
		t.Fatal("seq skipped across the pause")
	}
}

func TestLateFrameOverlapIsTrimmed(t *testing.T) {
	out, emit := collect()
	c := New(Options{ChunkLength: time.Second}, emit)
	c.Write(frame(audio.TrackMic, 0, 500*time.Millisecond, 1))
	c.Write(frame(audio.TrackMic, 400*time.Millisecond, 200*time.Millisecond, 2)) // 100 ms overlap
	c.Flush(600 * time.Millisecond)
	if (*out)[0].DurationMs != 600 {
		t.Fatalf("duration %d, want 600", (*out)[0].DurationMs)
	}
}
