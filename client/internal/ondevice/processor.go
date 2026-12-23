package ondevice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"botless/client/internal/archive"
	"botless/client/internal/audio"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/summary"
	"github.com/ddecaro11/botless/core/transcript"
	"github.com/ddecaro11/botless/core/wav"
)

// Personal is what the user has taught Botless.
type Personal struct {
	Me              meeting.Participant `json:"me"`
	Dictionary      []process.Entry     `json:"dictionary"`
	Templates       []summary.Template  `json:"templates"`
	Voices          []process.Voice     `json:"voices"`
	KeepVoices      bool                `json:"keep_voices"`
	SummaryLanguage string              `json:"summary_language"`
}

// Template finds a template by id.
func (p Personal) Template(id string) summary.Template {
	for _, t := range p.Templates {
		if t.ID == id {
			return t
		}
	}
	return summary.Find(id)
}

// Processor turns the local meetings of the spool into archive records. It
// listens during the recording, so little is left to do at the end.
type Processor struct {
	Spool    *spool.Spool
	Archive  *archive.Archive
	Speech   func() (Speech, error)
	LLM      func() (llm.Client, error)
	Personal func() Personal
	// Sync tells whether the text goes to the account too.
	Sync func() bool
	// OnUpdate is called when a meeting changes state or progress.
	OnUpdate func(spool.Meeting)
	// OnHeard is called when new words were recognized.
	OnHeard func(clientID string)
	Log     *slog.Logger

	once sync.Once
	kick chan struct{}
}

type state struct {
	Tracks map[string]*heard `json:"tracks"`
}

type heard struct {
	Next     int           `json:"next"` // chunk to read
	PosMs    int64         `json:"pos_ms"`
	Segments []stt.Segment `json:"segments"`
}

func (p *Processor) init() { p.once.Do(func() { p.kick = make(chan struct{}, 1) }) }

// Kick wakes the worker.
func (p *Processor) Kick() {
	p.init()
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Run works until ctx is cancelled.
func (p *Processor) Run(ctx context.Context) {
	p.init()
	for ctx.Err() == nil {
		list, err := p.Spool.Meetings()
		if err != nil {
			p.Log.Error("ondevice: list", "err", err)
		}
		// The meeting being recorded comes first: its text is on screen.
		for _, now := range []spool.State{spool.StateRecording, spool.StateFinalizing} {
			for _, m := range list {
				if m.Local && m.State == now && ctx.Err() == nil {
					if err := p.step(ctx, m); err != nil && ctx.Err() == nil {
						p.failed(m, err)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-p.kick:
		case <-time.After(30 * time.Second):
		}
	}
}

func (p *Processor) failed(m spool.Meeting, err error) {
	if errors.Is(err, ErrNotInstalled) {
		if m.State == spool.StateFinalizing && m.Error == "" {
			p.update(m.ClientID, func(x *spool.Meeting) { x.Error = "In attesa dei modelli: scaricali dalle impostazioni." })
		}
		return // tried again when a model is installed
	}
	p.Log.Error("ondevice: processing", "meeting", m.ClientID, "err", err)
	if m.State == spool.StateFinalizing {
		p.update(m.ClientID, func(x *spool.Meeting) {
			x.State, x.Error = spool.StateFailed, "Non è stato possibile elaborare la riunione sul computer. L'audio è conservato: puoi riprovare."
		})
	}
}

func (p *Processor) update(id string, f func(*spool.Meeting)) {
	m, err := p.Spool.Update(id, func(x *spool.Meeting) error { f(x); return nil })
	if err == nil && p.OnUpdate != nil {
		p.OnUpdate(m)
	}
}

func (p *Processor) step(ctx context.Context, m spool.Meeting) error {
	sp, err := p.Speech()
	if err != nil {
		return err
	}
	st := state{}
	if err := p.Spool.State(m.ClientID, &st); err != nil {
		p.Log.Warn("ondevice: start over", "meeting", m.ClientID, "err", err)
		st = state{}
	}
	if st.Tracks == nil {
		st.Tracks = map[string]*heard{}
	}
	final := m.State == spool.StateFinalizing
	personal := p.Personal()
	opt := stt.Options{Language: m.LanguageHint}
	for _, w := range personal.Dictionary {
		opt.Hints = append(opt.Hints, w.Word)
	}
	for _, x := range m.Participants {
		if x.Name != "" {
			opt.Hints = append(opt.Hints, x.Name)
		}
	}
	for i, track := range audio.Tracks {
		if err := p.listen(ctx, m, sp, &st, string(track), opt, final, func(ms int64) {
			if final && m.DurationMs > 0 {
				p.percent(m.ClientID, 25*i+int(25*min(ms, m.DurationMs)/m.DurationMs))
			}
		}); err != nil {
			return err
		}
	}
	if !final {
		return nil
	}
	return p.finish(ctx, m, sp, st, personal)
}

func (p *Processor) percent(id string, n int) {
	p.update(id, func(x *spool.Meeting) { x.Percent, x.Error = n, "" })
}

const maxPass = 5 * 60 * wav.Rate

// load reads contiguous audio from pos. more says that something follows.
func (p *Processor) load(id, track string, refs []spool.ChunkRef, next int, pos int64) (r process.Run, after int, more bool, err error) {
	after = next
	for _, ref := range refs {
		if string(ref.Track) != track || ref.Seq < next {
			continue
		}
		c, err := p.Spool.ReadChunk(ref)
		if err != nil {
			return r, 0, false, err
		}
		if len(r.PCM) > 0 && (c.StartMs-r.EndMs() > 50 || len(r.PCM) >= maxPass) {
			return r, after, true, nil
		}
		after = ref.Seq + 1
		pcm, err := wav.Decode(c.WAV)
		if err != nil {
			return r, 0, false, err
		}
		start := c.StartMs
		if skip := wav.Samples(pos - start); skip > 0 {
			if skip >= len(pcm) {
				continue
			}
			pcm, start = pcm[skip:], pos
		}
		if len(r.PCM) == 0 {
			r.StartMs = start
		}
		r.PCM = append(r.PCM, pcm...)
	}
	return r, after, false, nil
}

func (p *Processor) listen(ctx context.Context, m spool.Meeting, sp Speech, st *state, track string, opt stt.Options, final bool, progress func(int64)) error {
	h := st.Tracks[track]
	if h == nil {
		h = &heard{}
		st.Tracks[track] = h
	}
	for {
		refs, err := p.Spool.PendingChunks(m.ClientID)
		if err != nil {
			return err
		}
		r, after, more, err := p.load(m.ClientID, track, refs, h.Next, h.PosMs)
		if err != nil {
			return err
		}
		if len(r.PCM) == 0 {
			return nil
		}
		cut := len(r.PCM)
		if !more && !final {
			if cut < 6*wav.Rate {
				return nil
			}
			cut = process.QuietPoint(r.PCM)
		}
		segs, err := sp.Transcribe(ctx, r.PCM[:cut], opt)
		if err != nil {
			return err
		}
		process.Shift(segs, r.StartMs)
		h.PosMs = r.StartMs + wav.Ms(cut)
		if cut == len(r.PCM) {
			h.Next = after
		} else {
			for _, ref := range refs { // the chunk where the next pass starts
				if string(ref.Track) != track || ref.Seq < h.Next {
					continue
				}
				c, err := p.Spool.ReadChunk(ref)
				if err != nil {
					return err
				}
				if c.StartMs > h.PosMs {
					break
				}
				h.Next = ref.Seq
			}
		}
		h.Segments = append(h.Segments, segs...)
		if err := p.Spool.PutState(m.ClientID, st); err != nil {
			return err
		}
		if len(segs) > 0 && p.OnHeard != nil {
			p.OnHeard(m.ClientID)
		}
		progress(h.PosMs)
		if !more && !final {
			return nil
		}
	}
}

// Live returns what has been said so far in a meeting being recorded.
func (p *Processor) Live(id string) ([]meeting.Segment, error) {
	m, err := p.Spool.Meeting(id)
	if err != nil {
		return nil, err
	}
	var st state
	if err := p.Spool.State(id, &st); err != nil {
		return nil, err
	}
	in := transcript.Input{InPerson: oneTrack(m)}
	if h := st.Tracks["mic"]; h != nil {
		in.Mic = process.Forget(h.Segments, m.Forgotten)
	}
	if h := st.Tracks["system"]; h != nil {
		in.System = process.Forget(h.Segments, m.Forgotten)
	}
	return transcript.Build(in), nil
}

// oneTrack says that everybody is on the microphone track: meetings in person
// and imported recordings.
func oneTrack(m spool.Meeting) bool { return m.Platform == "in_person" || m.Detection == "import" }

func (p *Processor) finish(ctx context.Context, m spool.Meeting, sp Speech, st state, me Personal) error {
	p.percent(m.ClientID, 50)
	inPerson := oneTrack(m)
	in := transcript.Input{Mic: process.Forget(st.Tracks["mic"].Segments, m.Forgotten), System: process.Forget(st.Tracks["system"].Segments, m.Forgotten), InPerson: inPerson}
	voices := map[string][]float32{}
	track, said := "system", in.System
	if inPerson {
		track, said = "mic", in.Mic
	}
	if len(said) > 0 {
		refs, err := p.Spool.PendingChunks(m.ClientID)
		if err != nil {
			return err
		}
		var tl process.Timeline
		for next, more := 0, true; more; {
			var r process.Run
			if r, next, more, err = p.load(m.ClientID, track, refs, next, 0); err != nil {
				return err
			}
			if len(r.PCM) > 0 {
				tl.Add(r)
			}
		}
		turns, err := sp.Diarize(ctx, tl.PCM, 0)
		if err != nil {
			return fmt.Errorf("diarize: %w", err)
		}
		turns = transcript.Clean(turns)
		if me.KeepVoices {
			voices = process.Voices(sp, tl.PCM, turns)
		}
		for i := range turns {
			turns[i].StartMs, turns[i].EndMs = tl.Real(turns[i].StartMs), tl.Real(turns[i].EndMs)
		}
		if inPerson {
			in.MicTurns = turns
		} else {
			in.SystemTurns = turns
		}
	}
	p.percent(m.ClientID, 70)
	tr := process.Finish(in, m.LanguageHint)
	process.Correct(me.Dictionary, tr.Segments)
	process.Identify(tr.Segments, process.Who{Participants: m.Participants, Me: me.Me, InPerson: inPerson, Voices: voices, Known: me.Voices})
	rec := archive.Record{
		ID: archive.Prefix + m.ClientID, ClientID: m.ClientID, Title: m.Title, Platform: m.Platform, Template: m.Template, StartedAt: m.StartedAt, EndedAt: m.EndedAt,
		DurationMs: m.DurationMs, Participants: m.Participants, Notes: m.Notes, Transcript: tr, Voices: voices, Pending: p.Sync(),
	}
	if err := p.summarize(ctx, &rec, me, func(f float64) { p.percent(m.ClientID, 70+int(28*f)) }); err != nil {
		return err
	}
	if AutoTitle(rec.Title) && rec.Summary.Title != "" {
		rec.Title = rec.Summary.Title
	}
	rec.Summary.Title = rec.Title // what is exported carries the title people chose
	if err := p.Archive.Put(rec); err != nil {
		return err
	}
	p.update(m.ClientID, func(x *spool.Meeting) {
		x.State, x.ServerID, x.Title, x.Error = spool.StateReady, rec.ID, rec.Title, ""
	})
	return p.Spool.DeleteMeeting(m.ClientID)
}

// AutoTitle says whether nobody chose the title.
func AutoTitle(t string) bool { return strings.HasPrefix(t, "Riunione del ") }

func (p *Processor) summarize(ctx context.Context, r *archive.Record, me Personal, progress func(float64)) error {
	c, err := p.LLM()
	if err != nil {
		p.Log.Warn("ondevice: no language model", "err", err)
		c = nil
	}
	in := summary.Input{MeetingID: r.ID, Title: r.Title, StartedAt: r.StartedAt, Transcript: r.Transcript, Participants: r.Participants, Me: &me.Me,
		Notes: r.Notes, Template: me.Template(r.Template), Language: me.SummaryLanguage, Progress: progress}
	res, err := summary.Write(ctx, c, in)
	if err != nil && c != nil && ctx.Err() == nil {
		// The transcript is good: a simpler summary beats none.
		p.Log.Warn("ondevice: summary", "err", err)
		res, err = summary.Write(ctx, nil, in)
	}
	if err != nil {
		return err
	}
	for i := range r.Transcript.Segments {
		s := &r.Transcript.Segments[i].Speaker
		if who, ok := res.Speakers[s.Label]; ok && s.Participant == nil {
			s.Participant = &who
		}
	}
	r.Summary = res.Summary
	r.Summary.MeetingID, r.Transcript.MeetingID = r.ID, r.ID
	if r.Language = r.Transcript.Language; r.Language == "" {
		r.Language = res.Summary.Language
	}
	return nil
}

// Rewrite makes the summary of an archived meeting again.
func (p *Processor) Rewrite(ctx context.Context, id, template string) (archive.Record, error) {
	r, err := p.Archive.Get(id)
	if err != nil {
		return r, err
	}
	if template != "" {
		r.Template = template
	}
	if err := p.summarize(ctx, &r, p.Personal(), nil); err != nil {
		return r, err
	}
	return p.Archive.Update(id, func(x *archive.Record) error {
		x.Template, x.Summary, x.Pending = r.Template, r.Summary, p.Sync()
		return nil
	})
}
