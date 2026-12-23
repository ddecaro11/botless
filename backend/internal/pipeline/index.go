package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/summary"
)

type passage struct {
	kind       string
	start, end int64
	text       string
}

// indexJob rebuilds what search sees of a meeting or a note. The key is
// "meeting/<id>" or "note/<id>".
func (p *Pipeline) indexJob(ctx context.Context, key string, _ bool) error {
	what, id, _ := strings.Cut(key, "/")
	var user string
	var list []passage
	column := "meeting_id"
	if what == "note" {
		column = "note_id"
		var title, body string
		err := p.DB.QueryRow(ctx, `SELECT user_id, title, body FROM notes WHERE id=$1`, id).Scan(&user, &title, &body)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, t := range pieces(title + "\n" + body) {
			list = append(list, passage{kind: "note", text: t})
		}
	} else {
		var title string
		var started time.Time
		var tr *meeting.Transcript
		var sum *meeting.Summary
		err := p.DB.QueryRow(ctx, `SELECT user_id, title, started_at, transcript, summary FROM meetings WHERE id=$1`, id).Scan(&user, &title, &started, &tr, &sum)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if sum != nil {
			for _, t := range pieces(title + "\n" + summary.Markdown(*sum, started)) {
				list = append(list, passage{kind: "summary", text: t})
			}
		}
		if tr != nil {
			list = append(list, passages(tr.Segments)...)
		}
	}
	var vecs [][]float32
	if p.Embeddings != nil {
		for i := 0; i < len(list); i += 64 {
			var texts []string
			for _, x := range list[i:min(i+64, len(list))] {
				texts = append(texts, x.text)
			}
			v, err := p.Embeddings.Embed(ctx, texts)
			if err != nil {
				slog.Warn("embeddings", "err", err) // words alone still work
				vecs = nil
				break
			}
			vecs = append(vecs, v...)
		}
	}
	return pgx.BeginFunc(ctx, p.DB.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM passages WHERE %s=$1`, column), id); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for i, x := range list {
			var v []float32
			if i < len(vecs) {
				v = vecs[i]
			}
			b.Queue(fmt.Sprintf(`INSERT INTO passages (user_id, %s, kind, start_ms, end_ms, text, embedding) VALUES ($1,$2,$3,$4,$5,$6,$7)`, column),
				user, id, x.kind, x.start, x.end, x.text, v)
		}
		return tx.SendBatch(ctx, b).Close()
	})
}

const passageSize = 900

// passages groups consecutive segments, repeating the last one of each group
// so that an answer across the border is not lost.
func passages(segs []meeting.Segment) []passage {
	var out []passage
	for i := 0; i < len(segs); {
		var b strings.Builder
		j := i
		for ; j < len(segs) && (j == i || b.Len()+len(segs[j].Text) < passageSize); j++ {
			fmt.Fprintf(&b, "%s: %s\n", segs[j].Speaker.Name(), segs[j].Text)
		}
		out = append(out, passage{"transcript", segs[i].StartMs, segs[j-1].EndMs, b.String()})
		if j < len(segs) && j-i > 1 {
			j--
		}
		i = j
	}
	return out
}

func pieces(text string) []string {
	var out []string
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if b.Len() > 0 && b.Len()+len(line) > passageSize {
			out = append(out, b.String())
			b.Reset()
		}
		b.WriteString(line + "\n")
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
