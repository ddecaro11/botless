package server

import (
	"container/heap"
	"context"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hit is a passage that answers a search.
type Hit struct {
	Passage   int64      `json:"-"`
	Meeting   *string    `json:"meeting_id,omitempty"`
	Note      *string    `json:"note_id,omitempty"`
	Title     string     `json:"title"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Kind      string     `json:"kind"` // transcript | summary | note
	StartMs   int64      `json:"start_ms"`
	EndMs     int64      `json:"end_ms"`
	Text      string     `json:"text"`
}

// Filter narrows a search.
type Filter struct {
	From, To    *time.Time
	Participant string
	Meeting     string
	Limit       int
}

// reach is the passages a user may read: their own, those of team folders and
// of meetings shared with them. $1 user, $2 workspace, $3 from, $4 to, $5
// participant, $6 meeting.
const reach = `mine AS (SELECT m.id, m.title, m.started_at, (m.user_id = $1 OR f.id IS NOT NULL OR coalesce(sh.transcript, false)) AS full_text` + visible + `
		AND ($3::timestamptz IS NULL OR m.started_at >= $3) AND ($4::timestamptz IS NULL OR m.started_at < $4) AND ($6 = '' OR m.id = $6)
		AND ($5 = '' OR EXISTS (SELECT 1 FROM jsonb_array_elements(m.participants) x WHERE x->>'email' ILIKE '%' || $5 || '%' OR x->>'name' ILIKE '%' || $5 || '%'))),
	reach AS (
		SELECT p.id, p.meeting_id, p.note_id, x.title, x.started_at, p.kind, p.start_ms, p.end_ms, p.text, p.tsv, p.embedding FROM mine x JOIN passages p ON p.meeting_id = x.id WHERE x.full_text OR p.kind = 'summary'
		UNION ALL
		SELECT p.id, p.meeting_id, p.note_id, n.title, n.updated_at, p.kind, 0, 0, p.text, p.tsv, p.embedding FROM notes n LEFT JOIN folders f ON f.id = n.folder_id AND f.workspace_id = $2 JOIN passages p ON p.note_id = n.id
			WHERE (n.user_id = $1 OR f.id IS NOT NULL) AND $5 = '' AND $6 = '' AND ($3::timestamptz IS NULL OR n.updated_at >= $3) AND ($4::timestamptz IS NULL OR n.updated_at < $4))`

const hitColumns = `id, meeting_id, note_id, title, started_at, kind, start_ms, end_ms, text`

// search mixes the words of the query with its meaning, when embeddings are
// configured: reciprocal rank fusion of the two rankings.
func (s *Server) search(ctx context.Context, u *User, q string, f Filter) ([]Hit, error) {
	if f.Limit <= 0 || f.Limit > 50 {
		f.Limit = 20
	}
	args := []any{u.ID, u.Workspace, f.From, f.To, f.Participant, f.Meeting}
	// Any of the words counts, all of them count more: questions contain
	// words that no answer has.
	rows, err := s.DB.Query(ctx, `WITH `+reach+`, q AS (
			SELECT coalesce(string_agg(t, ' | ')::tsquery, ''::tsquery) AS any_of FROM (
				SELECT DISTINCT quote_literal(lexeme) AS t FROM unnest(to_tsvector('italian', $7) || to_tsvector('english', $7)) WHERE length(lexeme) > 1) l)
		SELECT `+hitColumns+` FROM reach, q WHERE tsv @@ q.any_of
		ORDER BY ts_rank_cd(tsv, q.any_of, 1) + CASE WHEN tsv @@ (websearch_to_tsquery('italian', $7) || websearch_to_tsquery('english', $7)) THEN 1 ELSE 0 END DESC, started_at DESC LIMIT 60`, append(args, q)...)
	if err != nil {
		return nil, err
	}
	words, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Hit])
	if err != nil {
		return nil, err
	}
	lists := [][]Hit{words}
	if s.Pipe.Embeddings != nil {
		if near, err := s.nearest(ctx, args, q); err != nil {
			slog.Warn("semantic search", "err", err)
		} else {
			lists = append(lists, near)
		}
	}
	score := map[int64]float64{}
	all := map[int64]Hit{}
	for _, l := range lists {
		for i, h := range l {
			score[h.Passage] += 1 / float64(60+i)
			all[h.Passage] = h
		}
	}
	out := make([]Hit, 0, len(all))
	for _, h := range all {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := score[out[i].Passage], score[out[j].Passage]
		return a > b || a == b && out[i].Passage > out[j].Passage
	})
	// Not more than four passages from the same source: variety helps answers.
	count := map[string]int{}
	kept := out[:0]
	for _, h := range out {
		k := ""
		if h.Meeting != nil {
			k = *h.Meeting
		} else if h.Note != nil {
			k = *h.Note
		}
		if count[k]++; count[k] <= 4 || f.Meeting != "" {
			kept = append(kept, h)
		}
	}
	return kept[:min(len(kept), f.Limit)], nil
}

type near struct {
	id  int64
	sim float64
}
type nearHeap []near

func (h nearHeap) Len() int           { return len(h) }
func (h nearHeap) Less(i, j int) bool { return h[i].sim < h[j].sim }
func (h nearHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *nearHeap) Push(x any)        { *h = append(*h, x.(near)) }
func (h *nearHeap) Pop() any {
	o := *h
	x := o[len(o)-1]
	*h = o[:len(o)-1]
	return x
}

// nearest compares the query with every passage in reach. A person has tens
// of thousands of them at most, which takes milliseconds without an index.
func (s *Server) nearest(ctx context.Context, args []any, q string) ([]Hit, error) {
	v, err := s.Pipe.Embeddings.Embed(ctx, []string{q})
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `WITH `+reach+` SELECT id, embedding FROM reach WHERE embedding IS NOT NULL`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	h := &nearHeap{}
	for rows.Next() {
		var id int64
		var e []float32
		if err := rows.Scan(&id, &e); err != nil {
			return nil, err
		}
		if sim := cosine(v[0], e); sim > 0.25 {
			heap.Push(h, near{id, sim})
			if h.Len() > 60 {
				heap.Pop(h)
			}
		}
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	ids := make([]int64, h.Len())
	for i := len(ids) - 1; i >= 0; i-- {
		ids[i] = heap.Pop(h).(near).id
	}
	rows, err = s.DB.Query(ctx, `WITH `+reach+` SELECT `+hitColumns+` FROM reach WHERE id = ANY($7) ORDER BY array_position($7, id)`, append(args, ids)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Hit])
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		ab += x * y
		aa += x * x
		bb += y * y
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return ab / math.Sqrt(aa*bb)
}

// day reads a date or a time; end moves a date to the end of that day.
func day(v string, end bool) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		if t, err = time.Parse("2006-01-02", v); err != nil {
			return nil, invalid("Data non valida: " + v)
		}
		if end {
			t = t.AddDate(0, 0, 1)
		}
	}
	return &t, nil
}

func (s *Server) searchRoutes() {
	s.api("GET /v1/search", func(w http.ResponseWriter, r *http.Request, u *User) error {
		v := r.URL.Query()
		q := strings.TrimSpace(v.Get("q"))
		if q == "" || len(q) > 1000 {
			return invalid("Scrivi cosa cercare.")
		}
		f := Filter{Participant: v.Get("participant"), Meeting: v.Get("meeting_id")}
		var err error
		if f.From, err = day(v.Get("from"), false); err != nil {
			return err
		}
		if f.To, err = day(v.Get("to"), true); err != nil {
			return err
		}
		hits, err := s.search(r.Context(), u, q, f)
		if err != nil {
			return err
		}
		reply(w, 200, map[string]any{"items": hits})
		return nil
	})
}
