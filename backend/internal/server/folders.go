package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/store"
)

// Folder of meetings and notes, private or shared with the team.
type Folder struct {
	ID          string    `json:"id"`
	Owner       string    `json:"owner_id"`
	Parent      *string   `json:"parent_id"`
	Name        string    `json:"name"`
	Shared      bool      `json:"shared"`
	TeamCanEdit bool      `json:"team_can_edit"`
	CreatedAt   time.Time `json:"created_at"`
}

const folderColumns = `SELECT id, user_id, parent_id, name, workspace_id IS NOT NULL, team_can_edit, created_at FROM folders`

// folder returns a folder the user may see or, with edit, may add to.
func (s *Server) folder(ctx context.Context, u *User, id string, edit bool) (*Folder, error) {
	rows, err := s.DB.Query(ctx, folderColumns+` WHERE id=$3 AND (user_id=$1 OR workspace_id=$2)`, u.ID, u.Workspace, id)
	if err != nil {
		return nil, err
	}
	f, err := pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByPos[Folder])
	if err == nil && edit && f.Owner != u.ID && !f.TeamCanEdit {
		return nil, errForbidden
	}
	return f, err
}

func (s *Server) folderRoutes() {
	s.api("GET /v1/folders", func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), folderColumns+` WHERE user_id=$1 OR workspace_id=$2 ORDER BY lower(name)`, u.ID, u.Workspace)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[Folder])
	})
	s.api("POST /v1/folders", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.saveFolder(w, r, u, &Folder{ID: store.NewID("fld"), Owner: u.ID}, true)
	})
	s.api("PATCH /v1/folders/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		f, err := s.folder(r.Context(), u, r.PathValue("id"), false)
		if err != nil {
			return err
		}
		return s.saveFolder(w, r, u, f, false)
	})
	s.api("DELETE /v1/folders/{id}", func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM folders WHERE id=$1 AND user_id=$2`, r.PathValue("id"), u.ID)
	})
}

func (s *Server) saveFolder(w http.ResponseWriter, r *http.Request, u *User, f *Folder, fresh bool) error {
	if f.Owner != u.ID {
		return errForbidden
	}
	in := *f
	if err := decode(r, &in); err != nil {
		return err
	}
	f.Name, f.Shared, f.TeamCanEdit, f.Parent = strings.TrimSpace(in.Name), in.Shared, in.TeamCanEdit && in.Shared, in.Parent
	if f.Name == "" || len(f.Name) > 200 {
		return invalid("Nome della cartella non valido.")
	}
	var ws *string
	if f.Shared {
		if ws = u.Workspace; ws == nil {
			return invalid("Per condividere una cartella serve un team.")
		}
	}
	if f.Parent != nil && *f.Parent == "" {
		f.Parent = nil
	}
	if f.Parent != nil {
		if _, err := s.folder(r.Context(), u, *f.Parent, true); err != nil {
			return err
		}
		var loop bool
		if err := s.DB.QueryRow(r.Context(), `WITH RECURSIVE up AS (SELECT id, parent_id FROM folders WHERE id=$1 UNION SELECT f.id, f.parent_id FROM folders f JOIN up ON f.id=up.parent_id)
			SELECT EXISTS (SELECT 1 FROM up WHERE id=$2)`, *f.Parent, f.ID).Scan(&loop); err != nil {
			return err
		}
		if loop {
			return invalid("Una cartella non può stare dentro se stessa.")
		}
	}
	_, err := s.DB.Exec(r.Context(), `INSERT INTO folders (id, user_id, workspace_id, parent_id, name, team_can_edit) VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (id) DO UPDATE SET workspace_id=$3, parent_id=$4, name=$5, team_can_edit=$6`, f.ID, u.ID, ws, f.Parent, f.Name, f.TeamCanEdit)
	if err != nil {
		return err
	}
	status := 200
	if fresh {
		status, f.CreatedAt = 201, time.Now().UTC()
	}
	reply(w, status, f)
	return nil
}

// items answers with a list.
func items[T any](w http.ResponseWriter, rows pgx.Rows, f pgx.RowToFunc[T]) error {
	list, err := pgx.CollectRows(rows, f)
	if err != nil {
		return err
	}
	if list == nil {
		list = []T{}
	}
	reply(w, 200, map[string]any{"items": list})
	return nil
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request, sql string, args ...any) error {
	tag, err := s.DB.Exec(r.Context(), sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	w.WriteHeader(204)
	return nil
}
