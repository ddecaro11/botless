package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/ddecaro11/botless/core/wav"
)

// HTTP is a provider that speaks the /audio/transcriptions protocol (OpenAI,
// Groq, self-hosted Whisper servers, ...).
type HTTP struct {
	BaseURL string // e.g. https://api.openai.com/v1
	APIKey  string
	Model   string
	Client  *http.Client
	// MaxSeconds per request; longer tracks are cut at quiet points.
	MaxSeconds int
}

func (h *HTTP) Name() string { return h.Model }

// Transcribe implements Transcriber.
func (h *HTTP) Transcribe(ctx context.Context, pcm []int16, opt Options) ([]Segment, error) {
	max := h.MaxSeconds
	if max == 0 {
		max = 600
	}
	var out []Segment
	for start := 0; start < len(pcm); {
		end := QuietCut(pcm, start, max)
		part := pcm[start:end]
		if wav.RMS(part) > 0.0005 {
			segs, err := h.once(ctx, part, opt)
			if err != nil {
				return nil, err
			}
			off := wav.Ms(start)
			for _, s := range segs {
				s.StartMs += off
				s.EndMs += off
				for i := range s.Words {
					s.Words[i].StartMs += off
					s.Words[i].EndMs += off
				}
				out = append(out, s)
			}
		}
		start = end
		if opt.Progress != nil {
			opt.Progress(float64(start) / float64(len(pcm)))
		}
	}
	return out, nil
}

// QuietCut returns the end of a window of at most maxSeconds starting at
// start, placed at the quietest 100 ms of the window's last quarter.
func QuietCut(pcm []int16, start, maxSeconds int) int {
	limit := start + maxSeconds*wav.Rate
	if limit >= len(pcm) {
		return len(pcm)
	}
	const frame = wav.Rate / 10
	best, level := limit, 2.0
	for p := limit - maxSeconds*wav.Rate/4; p+frame <= limit; p += frame {
		if l := wav.RMS(pcm[p : p+frame]); l < level {
			best, level = p+frame/2, l
		}
	}
	return best
}

func (h *HTTP) once(ctx context.Context, pcm []int16, opt Options) ([]Segment, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
		segs, retry, err := h.post(ctx, pcm, opt)
		if err == nil {
			return segs, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return nil, lastErr
}

func (h *HTTP) post(ctx context.Context, pcm []int16, opt Options) (segs []Segment, retry bool, err error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	f, _ := w.CreateFormFile("file", "audio.wav")
	_, _ = f.Write(wav.Encode(pcm))
	_ = w.WriteField("model", h.Model)
	_ = w.WriteField("response_format", "verbose_json")
	_ = w.WriteField("timestamp_granularities[]", "word")
	_ = w.WriteField("timestamp_granularities[]", "segment")
	if l := opt.Language; l != "" && l != "auto" {
		_ = w.WriteField("language", strings.SplitN(l, "-", 2)[0])
	}
	if len(opt.Hints) > 0 {
		_ = w.WriteField("prompt", strings.Join(opt.Hints, ", "))
	}
	_ = w.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.BaseURL, "/")+"/audio/transcriptions", &body)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	if h.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.APIKey)
	}
	c := h.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, resp.StatusCode == 429 || resp.StatusCode >= 500, fmt.Errorf("stt: %s: %s", resp.Status, b)
	}
	var r struct {
		Text     string
		Language string
		Segments []struct {
			Start, End   float64
			Text         string
			NoSpeechProb float64 `json:"no_speech_prob"`
			AvgLogprob   float64 `json:"avg_logprob"`
		}
		Words []struct {
			Start, End float64
			Word       string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, true, err
	}
	ms := func(s float64) int64 { return int64(s * 1000) }
	if len(r.Segments) == 0 && strings.TrimSpace(r.Text) != "" {
		return []Segment{{EndMs: wav.Ms(len(pcm)), Text: strings.TrimSpace(r.Text), Language: r.Language}}, false, nil
	}
	wi := 0
	for _, s := range r.Segments {
		// Whisper invents text over silence; these two together give it away.
		if s.NoSpeechProb > 0.6 && s.AvgLogprob < -1 {
			continue
		}
		seg := Segment{StartMs: ms(s.Start), EndMs: ms(s.End), Text: strings.TrimSpace(s.Text), Language: r.Language}
		for wi < len(r.Words) && r.Words[wi].Start < s.End {
			if word := r.Words[wi]; word.Start >= s.Start-0.05 {
				seg.Words = append(seg.Words, Word{ms(word.Start), ms(word.End), " " + strings.TrimSpace(word.Word)})
			}
			wi++
		}
		if seg.Text != "" {
			segs = append(segs, seg)
		}
	}
	return segs, false, nil
}
