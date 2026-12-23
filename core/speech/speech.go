//go:build cgo

// Package speech runs speech models on this machine with sherpa-onnx: speech
// recognition, voice activity, diarization and voiceprints. The desktop client
// uses it for on-device processing, the backend when no external provider is
// configured.
package speech

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"

	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/wav"
)

// Models lists where the model files are. ASR is a directory with a NeMo
// transducer (encoder/decoder/joiner) or a Whisper export (encoder/decoder).
type Models struct {
	ASR          string
	VAD          string
	Segmentation string
	Embedding    string
	Threads      int
}

// FromDir finds the models in dir, laid out as the catalogue installs them:
// asr/, vad/, segmentation/, embedding/.
func FromDir(dir string) Models {
	one := func(sub string) string {
		m, _ := filepath.Glob(filepath.Join(dir, sub, "*.onnx"))
		sort.Strings(m)
		if len(m) == 0 {
			return ""
		}
		return m[0]
	}
	return Models{ASR: filepath.Join(dir, "asr"), VAD: one("vad"), Segmentation: one("segmentation"), Embedding: one("embedding")}
}

// Engine implements stt.Transcriber, stt.Diarizer and stt.Embedder. Methods
// are safe for concurrent use but run one at a time per model.
type Engine struct {
	m       Models
	threads int
	whisper bool

	asrMu sync.Mutex
	asr   *sherpa.OfflineRecognizer
	lang  string

	embMu sync.Mutex
	emb   *sherpa.SpeakerEmbeddingExtractor
}

var (
	_ stt.Transcriber = (*Engine)(nil)
	_ stt.Diarizer    = (*Engine)(nil)
	_ stt.Embedder    = (*Engine)(nil)
)

// New checks that the files exist; models are loaded on first use.
func New(m Models) (*Engine, error) {
	e := &Engine{m: m, threads: m.Threads}
	if e.threads <= 0 {
		e.threads = min(4, max(1, runtime.NumCPU()-1))
	}
	if pick(m.ASR, "encoder") == "" || pick(m.ASR, "decoder") == "" || pick(m.ASR, "tokens") == "" {
		return nil, fmt.Errorf("speech: no recognition model in %q", m.ASR)
	}
	if _, err := os.Stat(m.VAD); err != nil {
		return nil, fmt.Errorf("speech: voice activity model: %w", err)
	}
	e.whisper = pick(m.ASR, "joiner") == ""
	return e, nil
}

// pick returns the file of dir whose name contains part, preferring the
// quantized version.
func pick(dir, part string) string {
	ents, _ := os.ReadDir(dir)
	found := ""
	for _, d := range ents {
		n := d.Name()
		if d.IsDir() || !strings.Contains(n, part) || !(strings.HasSuffix(n, ".onnx") || strings.HasSuffix(n, ".txt")) {
			continue
		}
		if found == "" || strings.Contains(n, "int8") {
			found = filepath.Join(dir, n)
		}
	}
	return found
}

// Name implements stt.Transcriber.
func (e *Engine) Name() string {
	if e.whisper {
		return "whisper-local"
	}
	return "parakeet-local"
}

// Close frees the models.
func (e *Engine) Close() {
	e.asrMu.Lock()
	if e.asr != nil {
		sherpa.DeleteOfflineRecognizer(e.asr)
		e.asr = nil
	}
	e.asrMu.Unlock()
	e.embMu.Lock()
	if e.emb != nil {
		sherpa.DeleteSpeakerEmbeddingExtractor(e.emb)
		e.emb = nil
	}
	e.embMu.Unlock()
}

func (e *Engine) recognizer(lang string) (*sherpa.OfflineRecognizer, error) {
	if lang == "auto" || !e.whisper {
		lang = ""
	}
	lang = strings.SplitN(lang, "-", 2)[0]
	if e.asr != nil && e.lang == lang {
		return e.asr, nil
	}
	if e.asr != nil {
		sherpa.DeleteOfflineRecognizer(e.asr)
		e.asr = nil
	}
	c := sherpa.OfflineRecognizerConfig{DecodingMethod: "greedy_search"}
	c.FeatConfig = sherpa.FeatureConfig{SampleRate: wav.Rate, FeatureDim: 80}
	c.ModelConfig.Tokens = pick(e.m.ASR, "tokens")
	c.ModelConfig.NumThreads = e.threads
	c.ModelConfig.Provider = "cpu"
	if e.whisper {
		c.ModelConfig.Whisper = sherpa.OfflineWhisperModelConfig{
			Encoder: pick(e.m.ASR, "encoder"), Decoder: pick(e.m.ASR, "decoder"),
			Language: lang, Task: "transcribe", TailPaddings: -1,
		}
	} else {
		c.ModelConfig.Transducer = sherpa.OfflineTransducerModelConfig{
			Encoder: pick(e.m.ASR, "encoder"), Decoder: pick(e.m.ASR, "decoder"), Joiner: pick(e.m.ASR, "joiner"),
		}
		c.ModelConfig.ModelType = "nemo_transducer"
	}
	e.asr = sherpa.NewOfflineRecognizer(&c)
	if e.asr == nil {
		return nil, errors.New("speech: cannot load the recognition model")
	}
	e.lang = lang
	return e.asr, nil
}

type span struct{ start, end int }

// speechSpans finds where somebody talks.
func (e *Engine) speechSpans(ctx context.Context, pcm []int16) ([]span, error) {
	c := sherpa.VadModelConfig{SampleRate: wav.Rate, NumThreads: 1, Provider: "cpu"}
	c.SileroVad = sherpa.SileroVadModelConfig{
		Model: e.m.VAD, Threshold: 0.4, MinSilenceDuration: 0.5, MinSpeechDuration: 0.2, WindowSize: 512, MaxSpeechDuration: 20,
	}
	vad := sherpa.NewVoiceActivityDetector(&c, 60)
	if vad == nil {
		return nil, errors.New("speech: cannot load the voice activity model")
	}
	defer sherpa.DeleteVoiceActivityDetector(vad)
	var out []span
	drain := func() {
		for !vad.IsEmpty() {
			s := vad.Front()
			vad.Pop()
			// A little context on both sides keeps first and last phonemes.
			a, b := max(0, s.Start-wav.Rate/10), min(len(pcm), s.Start+len(s.Samples)+wav.Rate/10)
			if n := len(out); n > 0 && a < out[n-1].end {
				a = out[n-1].end
			}
			if b > a {
				out = append(out, span{a, b})
			}
		}
	}
	for i := 0; i+512 <= len(pcm); i += 512 {
		if i%(512*200) == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		vad.AcceptWaveform(wav.Float(pcm[i : i+512]))
		drain()
	}
	vad.Flush()
	drain()
	return out, nil
}

// Transcribe implements stt.Transcriber.
func (e *Engine) Transcribe(ctx context.Context, pcm []int16, opt stt.Options) ([]stt.Segment, error) {
	spans, err := e.speechSpans(ctx, pcm)
	if err != nil {
		return nil, err
	}
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	rec, err := e.recognizer(opt.Language)
	if err != nil {
		return nil, err
	}
	var out []stt.Segment
	for i, sp := range spans {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s := sherpa.NewOfflineStream(rec)
		s.AcceptWaveform(wav.Rate, wav.Float(pcm[sp.start:sp.end]))
		rec.Decode(s)
		r := s.GetResult()
		sherpa.DeleteOfflineStream(s)
		if text := strings.TrimSpace(r.Text); text != "" && !looped(text) {
			seg := stt.Segment{StartMs: wav.Ms(sp.start), EndMs: wav.Ms(sp.end), Text: text, Language: strings.Trim(r.Lang, "<|>")}
			seg.Words = words(r, seg)
			out = append(out, seg)
		}
		if opt.Progress != nil {
			opt.Progress(float64(i+1) / float64(len(spans)))
		}
	}
	return out, nil
}

// words joins sub-word tokens; a token starting with a space opens a word.
func words(r *sherpa.OfflineRecognizerResult, seg stt.Segment) []stt.Word {
	if len(r.Timestamps) != len(r.Tokens) || len(r.Tokens) == 0 {
		return nil
	}
	var out []stt.Word
	for i, t := range r.Tokens {
		t = strings.ReplaceAll(t, "▁", " ")
		at := seg.StartMs + int64(r.Timestamps[i]*1000)
		if n := len(out); n > 0 && !strings.HasPrefix(t, " ") {
			out[n-1].Text += t
			out[n-1].EndMs = min(at+80, seg.EndMs)
			continue
		}
		out = append(out, stt.Word{StartMs: at, EndMs: min(at+80, seg.EndMs), Text: t})
	}
	return out
}

// looped spots the decoder repeating itself, a typical failure on noise.
func looped(text string) bool {
	f := strings.Fields(text)
	if len(f) < 12 {
		return false
	}
	seen := map[string]bool{}
	for _, w := range f {
		seen[w] = true
	}
	return float64(len(seen))/float64(len(f)) < 0.2
}

// Diarize implements stt.Diarizer. speakers is 0 when unknown.
func (e *Engine) Diarize(ctx context.Context, pcm []int16, speakers int) ([]stt.Turn, error) {
	if e.m.Segmentation == "" || e.m.Embedding == "" {
		return nil, errors.New("speech: diarization models missing")
	}
	if len(pcm) < wav.Rate {
		return nil, nil
	}
	threshold := mergeThreshold(float64(len(pcm)) / wav.Rate / 60)
	c := sherpa.OfflineSpeakerDiarizationConfig{MinDurationOn: 0.3, MinDurationOff: 0.5}
	c.Segmentation.Pyannote.Model = e.m.Segmentation
	c.Segmentation.NumThreads = e.threads
	c.Segmentation.Provider = "cpu"
	c.Embedding = sherpa.SpeakerEmbeddingExtractorConfig{Model: e.m.Embedding, NumThreads: e.threads, Provider: "cpu"}
	c.Clustering = sherpa.FastClusteringConfig{NumClusters: -1, Threshold: float32(threshold)}
	if speakers > 0 {
		c.Clustering.NumClusters = speakers
	}
	sd := sherpa.NewOfflineSpeakerDiarization(&c)
	if sd == nil {
		return nil, errors.New("speech: cannot load the diarization models")
	}
	defer sherpa.DeleteOfflineSpeakerDiarization(sd)
	segs := sd.Process(wav.Float(pcm))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	turns := make([]stt.Turn, 0, len(segs))
	for _, s := range segs {
		turns = append(turns, stt.Turn{StartMs: int64(s.Start * 1000), EndMs: int64(s.End * 1000), Speaker: s.Speaker})
	}
	sort.Slice(turns, func(i, j int) bool { return turns[i].StartMs < turns[j].StartMs })
	return turns, nil
}

// mergeThreshold grows with the length of the meeting: long ones give
// clustering more chances to split one voice in two, short ones hold too
// little audio per voice and tend to merge people.
func mergeThreshold(minutes float64) float64 {
	switch {
	case minutes <= 5:
		return 0.5
	case minutes <= 15:
		return 0.5 + 0.1*(minutes-5)/10
	}
	return 0.6 + 0.1*math.Min(1, (minutes-15)/45)
}

// Embed implements stt.Embedder.
func (e *Engine) Embed(pcm []int16) ([]float32, error) {
	if len(pcm) < wav.Rate {
		return nil, errors.New("speech: too little audio for a voiceprint")
	}
	e.embMu.Lock()
	defer e.embMu.Unlock()
	if e.emb == nil {
		e.emb = sherpa.NewSpeakerEmbeddingExtractor(&sherpa.SpeakerEmbeddingExtractorConfig{Model: e.m.Embedding, NumThreads: e.threads, Provider: "cpu"})
		if e.emb == nil {
			return nil, errors.New("speech: cannot load the voiceprint model")
		}
	}
	s := e.emb.CreateStream()
	defer sherpa.DeleteOnlineStream(s)
	s.AcceptWaveform(wav.Rate, wav.Float(pcm))
	s.InputFinished()
	if !e.emb.IsReady(s) {
		return nil, errors.New("speech: too little audio for a voiceprint")
	}
	return e.emb.Compute(s), nil
}
