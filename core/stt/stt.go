// Package stt defines how Botless turns audio into words, whatever the engine:
// a model on this machine (package speech) or an HTTP provider.
package stt

import "context"

// Word is a piece of text with its position in the track.
type Word struct {
	StartMs, EndMs int64
	Text           string // includes its leading space when it starts a word
}

// Segment is a stretch of speech without long pauses.
type Segment struct {
	StartMs, EndMs int64
	Text           string
	Words          []Word // empty when the engine gives no word timings
	Language       string
}

// Options for a transcription.
type Options struct {
	Language string   // "", "auto" or BCP 47
	Hints    []string // names and jargon from the user's dictionary
	Progress func(done float64)
}

// Transcriber turns 16 kHz mono samples into text.
type Transcriber interface {
	Transcribe(ctx context.Context, pcm []int16, opt Options) ([]Segment, error)
	Name() string
}

// Turn is a stretch of audio spoken by one voice.
type Turn struct {
	StartMs, EndMs int64
	Speaker        int
}

// Diarizer tells voices apart.
type Diarizer interface {
	Diarize(ctx context.Context, pcm []int16, speakers int) ([]Turn, error)
}

// Embedder computes a voiceprint.
type Embedder interface {
	Embed(pcm []int16) ([]float32, error)
}
