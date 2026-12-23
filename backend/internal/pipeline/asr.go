package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/stt"
	"github.com/ddecaro11/botless/core/wav"
)

type chunk struct {
	Seq     int
	StartMs int64
	Dur     int64
	Key     string
}

// maxPass bounds how much audio one step transcribes, so that progress is
// saved often and a restart loses little.
const maxPass = 10 * 60 * wav.Rate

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
		segs, err := p.STT.Transcribe(ctx, r.PCM[:cut], opt)
		if err != nil {
			return fmt.Errorf("transcribe %s: %w", track, err)
		}
		process.Shift(segs, r.StartMs)
		newPos := r.StartMs + wav.Ms(cut)
		if cut < len(r.PCM) {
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
func (p *Pipeline) load(ctx context.Context, meeting, track string, next int, pos int64) (r process.Run, nextSeq int, more bool, err error) {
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
		if len(r.PCM) > 0 && (c.StartMs-r.EndMs() > 50 || len(r.PCM) >= maxPass) {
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
		if len(r.PCM) == 0 {
			r.StartMs = start
		}
		r.PCM = append(r.PCM, pcm...)
	}
	return r, nextSeq, false, nil
}

func (p *Pipeline) seqAt(ctx context.Context, meeting, track string, ms int64) (int, error) {
	var seq int
	err := p.DB.QueryRow(ctx, `SELECT seq FROM chunks WHERE meeting_id=$1 AND track=$2 AND start_ms <= $3 ORDER BY seq DESC LIMIT 1`, meeting, track, ms).Scan(&seq)
	return seq, err
}

// save stores new segments unless somebody else advanced the track meanwhile.
func (p *Pipeline) save(ctx context.Context, meeting, track string, oldSeq int, oldPos int64, seq int, pos int64, segs []stt.Segment) error {
	return pgx.BeginFunc(ctx, p.DB.Pool, func(tx pgx.Tx) error {
		var red []process.Range
		err := tx.QueryRow(ctx, `SELECT redactions FROM meetings WHERE id=$1 FOR UPDATE`, meeting).Scan(&red)
		if errors.Is(err, pgx.ErrNoRows) {
			return Permanent{errors.New("meeting deleted")}
		}
		if err != nil {
			return err
		}
		if segs = process.Forget(segs, red); segs == nil {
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
