package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/chunker"
	"botless/client/internal/helper"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/wav"

	"github.com/google/uuid"
)

// chunk of an imported recording.
func chunk(seq, from int, pcm []int16) chunker.Chunk {
	return chunker.Chunk{Track: audio.TrackMic, Seq: seq, StartMs: wav.Ms(from), DurationMs: wav.Ms(len(pcm)), WAV: wav.Encode(pcm)}
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b)) // the proxy may need it again
	r.ContentLength = int64(len(b))
	return b, nil
}

var mediaTypes = []string{"mp3", "m4a", "mp4", "mov", "mkv", "webm", "wav", "ogg", "opus", "flac", "aac", "avi", "m4v", "wma"}

func (d *Desk) mediaRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("POST /local/import", func(w http.ResponseWriter, r *http.Request) error {
		if d.Core.Policy().DisableImport {
			return &Problem{"policy_violation", "La tua azienda ha disattivato le importazioni."}
		}
		var in struct{ Path string }
		_ = decode(r, &in)
		file, err := in.Path, error(nil)
		if file == "" {
			file, err = d.Shell.PickFile("Scegli una registrazione", mediaTypes)
		}
		if err != nil || file == "" {
			return reply(w, map[string]bool{"cancelled": true})
		}
		if err := d.Import(d.context(), file); err != nil {
			return err
		}
		return reply(w, nil)
	})
	h("POST /local/import_notes", func(w http.ResponseWriter, r *http.Request) error {
		file, err := d.Shell.PickFile("Scegli il file esportato", []string{"csv", "json", "md", "txt", "zip"})
		if err != nil || file == "" {
			return reply(w, map[string]bool{"cancelled": true})
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var out json.RawMessage
		if err := d.Core.API.Raw(r.Context(), http.MethodPost, "/v1/imports/notes?source="+url.QueryEscape(r.URL.Query().Get("source")), "text/csv", b, &out); err != nil {
			return err
		}
		go d.library.newNotes(d.context())
		return reply(w, out)
	})
	h("POST /local/pick_folder", func(w http.ResponseWriter, _ *http.Request) error {
		dir, err := d.Shell.PickFolder("Dove salvare le copie in Markdown")
		if err != nil {
			dir = ""
		}
		return reply(w, map[string]string{"path": dir})
	})
	h("POST /local/notice", func(w http.ResponseWriter, _ *http.Request) error {
		st := d.Core.Recorder.Status()
		platform := st.Platform
		if d.mu.Lock(); platform == "" && d.detected != nil {
			platform = d.detected.Platform
		}
		d.mu.Unlock()
		return reply(w, map[string]string{"result": d.postNotice(platform, st.Title, st.MeetingID)})
	})
	h("POST /local/dictate", func(w http.ResponseWriter, _ *http.Request) error {
		if err := d.Dictate(); err != nil {
			return err
		}
		return reply(w, nil)
	})
}

// ---- import ----

// decodeMedia returns the audio of a file at 16 kHz.
func decodeMedia(ctx context.Context, file string) ([]int16, error) {
	if f, err := os.Open(file); err == nil {
		defer f.Close()
		if strings.EqualFold(filepath.Ext(file), ".wav") {
			if b, err := io.ReadAll(io.LimitReader(f, 2<<30)); err == nil {
				if pcm, err := wav.Decode(b); err == nil {
					return pcm, nil
				}
			}
		}
	}
	tmp, err := os.MkdirTemp("", "botless-import-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, "audio.wav")
	var cmd *exec.Cmd
	if ff, err := exec.LookPath("ffmpeg"); err == nil {
		cmd = exec.CommandContext(ctx, ff, "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file,crypto,data", "-i", file, "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", out)
	} else if runtime.GOOS == "darwin" {
		cmd = exec.CommandContext(ctx, "/usr/bin/afconvert", "-f", "WAVE", "-d", "LEI16@16000", "-c", "1", file, out)
	} else {
		return nil, &Problem{"not_configured", "Per leggere questo formato sul computer serve ffmpeg: installalo, oppure usa l'elaborazione nel cloud."}
	}
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, &Problem{"invalid_request", "Non riesco a leggere l'audio di questo file. " + strings.TrimSpace(string(msg[:min(len(msg), 200)]))}
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	return wav.Decode(b)
}

// Import processes a recording made elsewhere, in the same place where a new
// meeting would be.
func (d *Desk) Import(ctx context.Context, file string) error {
	title := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	if !d.Core.Local() {
		return d.upload(ctx, file, title)
	}
	if !d.Core.Engine.Ready() {
		return &Problem{"models_missing", "Scarica prima i modelli dalle impostazioni."}
	}
	pcm, err := decodeMedia(ctx, file)
	if err != nil {
		return err
	}
	if len(pcm) < wav.Rate/2 {
		return &Problem{"invalid_request", "Il file non contiene audio."}
	}
	st, err := os.Stat(file)
	if err != nil {
		return err
	}
	length := time.Duration(wav.Ms(len(pcm))) * time.Millisecond
	cfg := d.Core.Config()
	m := spool.Meeting{ClientID: uuid.NewString(), Title: title, Platform: "other", Detection: "import", LanguageHint: cfg.LanguageHint, Template: cfg.Template, StartedAt: st.ModTime().Add(-length).UTC(),
		EndedAt: st.ModTime().UTC(), DurationMs: wav.Ms(len(pcm)), State: spool.StateRecording, Local: true, LastSeq: map[audio.Track]int{audio.TrackSystem: -1}}
	if err := d.Core.Spool.SaveMeeting(m); err != nil {
		return err
	}
	const step = 30 * wav.Rate
	for i, seq := 0, 0; i < len(pcm); i, seq = i+step, seq+1 {
		part := pcm[i:min(i+step, len(pcm))]
		if err := d.Core.Spool.PutChunk(m.ClientID, chunk(seq, i, part)); err != nil {
			_ = d.Core.Spool.DeleteMeeting(m.ClientID)
			return err
		}
		m.LastSeq[audio.TrackMic] = seq
	}
	if _, err := d.Core.Spool.Update(m.ClientID, func(x *spool.Meeting) error { x.State, x.LastSeq = spool.StateFinalizing, m.LastSeq; return nil }); err != nil {
		return err
	}
	d.Core.Audit.Write("import", m.ClientID, "device")
	d.Core.Processor.Kick()
	d.EmitState()
	return nil
}

func (d *Desk) upload(ctx context.Context, file, title string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	token, err := d.Core.Auth.Token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.Core.API.BaseURL+"/v1/imports?title="+url.QueryEscape(title), f)
	if err != nil {
		return err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", d.Core.API.UserAgent)
	resp, err := (&http.Client{}).Do(req) // no time limit: files are large
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	if resp.StatusCode >= 300 {
		return &Problem{out.Error.Code, out.Error.Message}
	}
	d.Core.Audit.Write("import", "", "cloud")
	d.Shell.Emit(EventLibrary, map[string]string{})
	return nil
}

// ---- notice in the chat of the call ----

// postNotice writes the consent message in the chat of Zoom or Teams. When
// that is not possible it puts it on the clipboard and says so. It returns
// "posted" or "copied".
func (d *Desk) postNotice(platform, title, id string) string {
	msg := d.Core.Config().ConsentMessage
	if platform == "zoom" || platform == "teams" {
		ctx, cancel := context.WithTimeout(d.context(), 40*time.Second)
		defer cancel()
		// The chat opens only once the call has started.
		for i := range 3 {
			out, err := helper.Run(ctx, "meeting-chat", msg, "--post", "--client", platform, "--timeout-ms", "10000")
			var r struct{ Status, Reason string }
			if err == nil && json.Unmarshal(out, &r) == nil && r.Status == "posted" {
				d.Core.Audit.Write("notice.posted", id, platform)
				return "posted"
			}
			d.Log.Info("notice not posted", "platform", platform, "reason", r.Reason, "err", err)
			if err != nil || i == 2 || r.Reason != "" && !strings.Contains(r.Reason, "not_found") {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
	d.Shell.Copy(msg)
	d.Shell.Notify(Notification{Title: "Avvisa i partecipanti", Body: "Il messaggio è negli appunti: incollalo nella chat della riunione."})
	d.Core.Audit.Write("notice.copied", id, "")
	return "copied"
}

// ---- dictation ----

type dictation struct {
	src    audio.Source
	cancel context.CancelFunc
	mu     sync.Mutex
	pcm    []int16
	done   chan struct{}
}

const maxDictation = 5 * 60 * wav.Rate

func (d *Desk) applyShortcut() error {
	cfg := d.Core.Config()
	if !cfg.Dictation || d.Core.Policy().DisableDictate {
		return d.Shell.BindKey("", nil)
	}
	return d.Shell.BindKey(cfg.DictateKey, func() {
		if err := d.Dictate(); err != nil {
			d.Shell.Notify(Notification{Title: "Dettatura", Body: Friendly(err).Message})
		}
	})
}

// Dictate starts listening, or stops and types what it heard.
func (d *Desk) Dictate() error {
	if d.Core.Policy().DisableDictate {
		return &Problem{"policy_violation", "La tua azienda ha disattivato la dettatura."}
	}
	d.mu.Lock()
	x := d.dictation
	d.dictation = nil
	d.mu.Unlock()
	if x != nil {
		x.cancel()
		_ = x.src.Stop()
		<-x.done
		d.EmitState()
		go d.typeOut(x.pcm)
		return nil
	}
	if busy(d) {
		return &Problem{"busy", "La dettatura non è disponibile mentre registri una riunione."}
	}
	src, err := d.Core.Recorder.NewSource()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(d.context())
	frames, err := audio.MicOnly(src).Start(ctx)
	if err != nil {
		cancel()
		return err
	}
	x = &dictation{src: src, cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	d.dictation = x
	d.mu.Unlock()
	go func() {
		defer close(x.done)
		full := false
		for f := range frames {
			if x.pcm = append(x.pcm, f.Samples...); len(x.pcm) >= maxDictation && !full {
				full = true
				go func() { _ = d.Dictate() }() // that is all a request can take
			}
		}
	}()
	d.Shell.Emit(EventDictate, map[string]string{"state": "recording"})
	d.EmitState()
	return nil
}

func (d *Desk) typeOut(pcm []int16) {
	ctx, cancel := context.WithTimeout(d.context(), 2*time.Minute)
	defer cancel()
	d.Shell.Emit(EventDictate, map[string]string{"state": "working"})
	text, err := d.hear(ctx, pcm[:min(len(pcm), maxDictation)])
	if err != nil {
		p := Friendly(err)
		d.Shell.Emit(EventDictate, map[string]string{"state": "error", "text": p.Message})
		d.Shell.Notify(Notification{Title: "Dettatura", Body: p.Message})
		return
	}
	d.Core.Audit.Write("dictation", "", "")
	d.Shell.Emit(EventDictate, map[string]string{"state": "done", "text": text})
	if text == "" {
		return
	}
	d.Shell.Copy(text)
	if _, err := helper.Run(ctx, "fast-paste", ""); err != nil {
		d.Log.Info("paste", "err", err)
		d.Shell.Notify(Notification{Title: "Testo dettato negli appunti", Body: "Incollalo dove ti serve."})
	}
}

// hear turns the dictation into text, here or in the cloud.
func (d *Desk) hear(ctx context.Context, pcm []int16) (string, error) {
	if len(pcm) < wav.Rate/4 {
		return "", nil
	}
	cfg := d.Core.Config()
	if !d.Core.Local() {
		q := url.Values{"clean": {"1"}, "translate": {cfg.DictateTo}}
		if cfg.LanguageHint != "auto" {
			q.Set("language", cfg.LanguageHint)
		}
		var out struct{ Text string }
		err := d.Core.API.Raw(ctx, http.MethodPost, "/v1/dictation?"+q.Encode(), "audio/wav", wav.Encode(pcm), &out)
		return out.Text, err
	}
	sp, err := d.Core.Processor.Speech()
	if err != nil {
		return "", err
	}
	me := d.Core.Personal()
	opt := stt.Options{Language: cfg.LanguageHint}
	for _, w := range me.Dictionary {
		opt.Hints = append(opt.Hints, w.Word)
	}
	segs, err := sp.Transcribe(ctx, pcm, opt)
	if err != nil {
		return "", err
	}
	raw := spoken(segs, me)
	if raw == "" {
		return "", nil
	}
	c, err := d.Core.Processor.LLM()
	if err != nil || c == nil {
		if cfg.DictateTo != "" {
			return "", errNoModel
		}
		return raw, nil
	}
	text, err := summary.Dictate(ctx, c, raw, summary.Languages[cfg.DictateTo])
	if err != nil && cfg.DictateTo == "" {
		return raw, nil // unpolished beats nothing
	}
	return text, err
}

func spoken(segs []stt.Segment, me app.Personal) string {
	var parts []string
	for _, s := range segs {
		parts = append(parts, strings.TrimSpace(s.Text))
	}
	out := []meeting.Segment{{Text: strings.Join(parts, " ")}}
	process.Correct(me.Dictionary, out)
	return out[0].Text
}
