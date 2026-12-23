package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/wav"
)

// Range of time the user asked to forget.
type Range struct {
	From int64 `json:"from_ms"`
	To   int64 `json:"to_ms"`
}

type chunk struct {
	Seq     int
	StartMs int64
	Dur     int64
	Key     string
}

// run is a stretch of audio without holes.
type run struct {
	startMs int64
	pcm     []int16
}

func (r run) endMs() int64 { return r.startMs + wav.Ms(len(r.pcm)) }

// maxPass bounds how much audio one step transcribes, so that progress is
// saved often and a restart loses little.
const maxPass = 10 * 60 * wav.Rate

// Silence overwrites with zeros the part of a chunk inside the ranges and
// reports whether anything changed.
func Silence(pcm []int16, startMs int64, rs []Range) bool {
	changed := false
	for _, r := range rs {
		a := max(0, wav.Samples(r.From-startMs))
		b := min(len(pcm), wav.Samples(r.To-startMs))
		if a < b {
			clear(pcm[a:b])
			changed = true
		}
	}
	return changed
}

// Forget drops what was said inside the ranges.
func Forget(segs []stt.Segment, rs []Range) []stt.Segment {
	for _, r := range rs {
		out := []stt.Segment{}
		for _, s := range segs {
			if s.EndMs <= r.From || s.StartMs >= r.To {
				out = append(out, s)
				continue
			}
			var before, after []stt.Word
			for _, w := range s.Words {
				if w.EndMs <= r.From {
					before = append(before, w)
				} else if w.StartMs >= r.To {
					after = append(after, w)
				}
			}
			for _, ws := range [][]stt.Word{before, after} {
				if len(ws) == 0 {
					continue
				}
				var b strings.Builder
				for _, w := range ws {
					b.WriteString(w.Text)
				}
				out = append(out, stt.Segment{StartMs: ws[0].StartMs, EndMs: ws[len(ws)-1].EndMs, Text: strings.TrimSpace(b.String()), Words: ws, Language: s.Language})
			}
		}
		segs = out
	}
	return segs
}

func (p *Pipeline) asrJob(ctx context.Context, key string, _ bool) error {
	meeting, track, _ := strings.Cut(key, "/")
	return p.transcribe(ctx, meeting, track, false, nil)
}

// transcribe advances the recognition of a track. With final it goes to the
// end; otherwise it stops at a quiet point near the end and leaves the rest
// for when more audio arrives.
func (p *Pipeline) transcribe(ctx context.Context, meeting, track string, final bool, progress func(ms int64)) error {
	var hint, status string
	var participants, words []byte
	err := p.DB.QueryRow(ctx, `SELECT m.language_hint, m.status, m.participants,
		(SELECT coalesce(json_agg(word), '[]') FROM dictionary d WHERE d.user_id = m.user_id OR d.workspace_id = (SELECT workspace_id FROM users WHERE id = m.user_id)) FROM meetings m WHERE id = $1`, meeting).Scan(&hint, &status, &participants, &words)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !final && status != "recording" {
		return nil
	}
	opt := stt.Options{Language: hint}
	_ = json.Unmarshal(words, &opt.Hints)
	var people []struct{ Name string }
	_ = json.Unmarshal(participants, &people)
	for _, x := range people {
		if x.Name != "" {
			opt.Hints = append(opt.Hints, x.Name)
		}
	}
	if _, err := p.DB.Exec(ctx, `INSERT INTO tracks (meeting_id, track) VALUES ($1,$2) ON CONFLICT DO NOTHING`, meeting, track); err != nil {
		return err
	}
	for {
		var next int
		var pos int64
		if err := p.DB.QueryRow(ctx, `SELECT next_seq, pos_ms FROM tracks WHERE meeting_id=$1 AND track=$2`, meeting, track).Scan(&next, &pos); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		r, nextSeq, more, err := p.load(ctx, meeting, track, next, pos)
		if err != nil {
			return err
		}
		if len(r.pcm) == 0 {
			return nil
		}
		cut := len(r.pcm)
		if !more && !final {
			if cut < 6*wav.Rate {
				return nil
			}
			cut = quietPoint(r.pcm)
		}
		segs, err := p.STT.Transcribe(ctx, r.pcm[:cut], opt)
		if err != nil {
			return fmt.Errorf("transcribe %s: %w", track, err)
		}
		for i := range segs {
			segs[i].StartMs += r.startMs
			segs[i].EndMs += r.startMs
			for j := range segs[i].Words {
				segs[i].Words[j].StartMs += r.startMs
				segs[i].Words[j].EndMs += r.startMs
			}
		}
		newPos := r.startMs + wav.Ms(cut)
		if cut < len(r.pcm) {
			nextSeq, err = p.seqAt(ctx, meeting, track, newPos)
			if err != nil {
				return err
			}
		}
		if err := p.save(ctx, meeting, track, next, pos, nextSeq, newPos, segs); err != nil {
			return err
		}
		if progress != nil {
			progress(newPos)
		}
		if !more && !final {
			return nil
		}
	}
}

// load reads contiguous audio starting at pos. more says that something
// follows: a pause, or the pass was full.
func (p *Pipeline) load(ctx context.Context, meeting, track string, next int, pos int64) (r run, nextSeq int, more bool, err error) {
	rows, err := p.DB.Query(ctx, `SELECT seq, start_ms, duration_ms, blob_key FROM chunks WHERE meeting_id=$1 AND track=$2 AND seq >= $3 ORDER BY seq`, meeting, track, next)
	if err != nil {
		return r, 0, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[chunk])
	if err != nil {
		return r, 0, false, err
	}
	nextSeq = next
	for _, c := range list {
		if c.Seq != nextSeq {
			return r, nextSeq, false, nil // a chunk is late
		}
		if len(r.pcm) > 0 && (c.StartMs-r.endMs() > 50 || len(r.pcm) >= maxPass) {
			return r, nextSeq, true, nil
		}
		nextSeq++
		if c.Key == "" {
			continue
		}
		b, err := p.DB.Blobs.Get(ctx, c.Key)
		if err != nil {
			return r, 0, false, err
		}
		pcm, err := wav.Decode(b)
		if err != nil {
			return r, 0, false, Permanent{err}
		}
		start := c.StartMs
		if skip := wav.Samples(pos - start); skip > 0 {
			if skip >= len(pcm) {
				continue
			}
			pcm, start = pcm[skip:], pos
		}
		if len(r.pcm) == 0 {
			r.startMs = start
		}
		r.pcm = append(r.pcm, pcm...)
	}
	return r, nextSeq, false, nil
}

func (p *Pipeline) seqAt(ctx context.Context, meeting, track string, ms int64) (int, error) {
	var seq int
	err := p.DB.QueryRow(ctx, `SELECT seq FROM chunks WHERE meeting_id=$1 AND track=$2 AND start_ms <= $3 ORDER BY seq DESC LIMIT 1`, meeting, track, ms).Scan(&seq)
	return seq, err
}

// quietPoint finds where to cut without splitting a word: the quietest moment
// of the last eight seconds.
func quietPoint(pcm []int16) int {
	const frame = wav.Rate / 5
	best, level := len(pcm), 2.0
	for a := max(wav.Rate, len(pcm)-8*wav.Rate); a+frame <= len(pcm); a += frame / 2 {
		if l := wav.RMS(pcm[a : a+frame]); l <= level {
			best, level = a+frame/2, l
		}
	}
	return best
}

// save stores new segments unless somebody else advanced the track meanwhile.
func (p *Pipeline) save(ctx context.Context, meeting, track string, oldSeq int, oldPos int64, seq int, pos int64, segs []stt.Segment) error {
	return pgx.BeginFunc(ctx, p.DB.Pool, func(tx pgx.Tx) error {
		var red []Range
		err := tx.QueryRow(ctx, `SELECT redactions FROM meetings WHERE id=$1 FOR UPDATE`, meeting).Scan(&red)
		if errors.Is(err, pgx.ErrNoRows) {
			return Permanent{errors.New("meeting deleted")}
		}
		if err != nil {
			return err
		}
		if segs = Forget(segs, red); segs == nil {
			segs = []stt.Segment{}
		}
		if _, err := tx.Exec(ctx, `UPDATE tracks SET next_seq=$5, pos_ms=$6, segments = segments || $7::jsonb
			WHERE meeting_id=$1 AND track=$2 AND next_seq=$3 AND pos_ms=$4`, meeting, track, oldSeq, oldPos, seq, pos, segs); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT pg_notify('meeting', $1)`, meeting)
		return err
	})
}

// Heard returns what has been recognized so far on a track.
func (p *Pipeline) Heard(ctx context.Context, meeting, track string) ([]stt.Segment, error) {
	var segs []stt.Segment
	err := p.DB.QueryRow(ctx, `SELECT segments FROM tracks WHERE meeting_id=$1 AND track=$2`, meeting, track).Scan(&segs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return segs, err
}
