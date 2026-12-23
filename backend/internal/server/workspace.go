package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/backend/internal/models"
	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/llm"
)

// Member of a team.
type Member struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
}

// team registers an endpoint for members of a team; admin restricts it.
func (s *Server) team(pattern string, admin bool, h handler) {
	s.api(pattern, func(w http.ResponseWriter, r *http.Request, u *User) error {
		if u.Workspace == nil {
			return &Error{404, "not_found", "Non fai parte di un team.", false, nil}
		}
		if admin && !u.admin() {
			return errForbidden
		}
		return h(w, r, u)
	})
}

func (s *Server) workspaceRoutes() {
	s.api("POST /v1/workspace", func(w http.ResponseWriter, r *http.Request, u *User) error {
		var in struct {
			Name string `json:"name"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Name = strings.TrimSpace(in.Name); in.Name == "" || len(in.Name) > 100 {
			return invalid("Nome del team non valido.")
		}
		if u.Workspace != nil {
			return &Error{409, "invalid_request", "Fai già parte di un team.", false, nil}
		}
		id := store.NewID("ws")
		if err := pgx.BeginFunc(r.Context(), s.DB.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(r.Context(), `INSERT INTO workspaces (id, name) VALUES ($1,$2)`, id, in.Name); err != nil {
				return err
			}
			tag, err := tx.Exec(r.Context(), `UPDATE users SET workspace_id=$1, role='owner' WHERE id=$2 AND workspace_id IS NULL`, id, u.ID)
			if err == nil && tag.RowsAffected() == 0 {
				err = &Error{409, "invalid_request", "Fai già parte di un team.", false, nil}
			}
			return err
		}); err != nil {
			return err
		}
		s.DB.Audit(r.Context(), &id, u.ID, "workspace.create", id, clientIP(r))
		reply(w, 201, map[string]string{"id": id, "name": in.Name, "role": "owner"})
		return nil
	})
	s.team("GET /v1/workspace", false, func(w http.ResponseWriter, r *http.Request, u *User) error {
		var name string
		var c sso
		var m models.Config
		var scim bool
		if err := s.DB.QueryRow(r.Context(), `SELECT name, sso, llm, scim_token_hash IS NOT NULL FROM workspaces WHERE id=$1`, *u.Workspace).Scan(&name, &c, &m, &scim); err != nil {
			return err
		}
		out := map[string]any{"id": *u.Workspace, "name": name, "role": u.Role, "policy": u.Policy}
		if u.admin() {
			rows, err := s.DB.Query(r.Context(), `SELECT domain, verify_token, verified_at IS NOT NULL FROM workspace_domains WHERE workspace_id=$1 ORDER BY domain`, *u.Workspace)
			if err != nil {
				return err
			}
			type domain struct {
				Domain   string `json:"domain"`
				Record   string `json:"txt_record"`
				Verified bool   `json:"verified"`
			}
			list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[domain])
			if err != nil {
				return err
			}
			c.Secret = nil
			out["domains"], out["sso"], out["llm"], out["scim_enabled"] = append([]domain{}, list...), c, m, scim
			out["scim_url"], out["saml_metadata_url"] = s.PublicURL+"/scim/v2", s.PublicURL+"/login/saml/"+*u.Workspace+"/metadata"
			out["saml_acs_url"], out["oidc_redirect_url"] = s.PublicURL+"/login/saml/"+*u.Workspace+"/acs", s.PublicURL+"/login/oidc/callback"
		}
		reply(w, 200, out)
		return nil
	})
	s.team("PATCH /v1/workspace", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		in := struct {
			Name   *string `json:"name"`
			Policy *Policy `json:"policy"`
		}{}
		if err := decode(r, &in); err != nil {
			return err
		}
		if in.Name != nil {
			if n := strings.TrimSpace(*in.Name); n == "" || len(n) > 100 {
				return invalid("Nome del team non valido.")
			} else if _, err := s.DB.Exec(r.Context(), `UPDATE workspaces SET name=$2 WHERE id=$1`, *u.Workspace, n); err != nil {
				return err
			}
		}
		if p := in.Policy; p != nil {
			if p.Processing != "" && p.Processing != "local" && p.Processing != "cloud" || p.RetentionDays < 0 || p.MaxAudioDays != nil && *p.MaxAudioDays < 0 {
				return invalid("Policy non valida.")
			}
			if _, err := s.DB.Exec(r.Context(), `UPDATE workspaces SET policy=$2 WHERE id=$1`, *u.Workspace, p); err != nil {
				return err
			}
			if p.DisableVoices {
				if _, err := s.DB.Exec(r.Context(), `WITH m AS (SELECT id FROM users WHERE workspace_id=$1), a AS (DELETE FROM voiceprints WHERE user_id IN (SELECT id FROM m)),
					b AS (UPDATE users SET settings = settings || '{"voiceprints": false}' WHERE id IN (SELECT id FROM m)) UPDATE meetings SET voices='{}' WHERE user_id IN (SELECT id FROM m)`, *u.Workspace); err != nil {
					return err
				}
			}
			s.DB.Audit(r.Context(), u.Workspace, u.ID, "workspace.policy", "", clientIP(r))
		}
		w.WriteHeader(204)
		return nil
	})
	s.team("GET /v1/workspace/members", false, func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT id, email, name, role, active, created_at FROM users WHERE workspace_id=$1 ORDER BY lower(email)`, *u.Workspace)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[Member])
	})
	s.team("PATCH /v1/workspace/members/{id}", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		var in struct {
			Role string `json:"role"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		if !slices.Contains([]string{"owner", "admin", "member"}, in.Role) {
			return invalid("Ruolo sconosciuto.")
		}
		return s.changeMember(w, r, u, `UPDATE users SET role=$3 WHERE id=$1 AND workspace_id=$2`, in.Role)
	})
	// A member who leaves keeps their meetings; what was in team folders
	// leaves the team with them only if they own it.
	s.team("DELETE /v1/workspace/members/{id}", false, func(w http.ResponseWriter, r *http.Request, u *User) error {
		if !u.admin() && r.PathValue("id") != u.ID {
			return errForbidden
		}
		return s.changeMember(w, r, u, `UPDATE users SET workspace_id=NULL, role='member', external_id=NULL WHERE id=$1 AND workspace_id=$2 AND $3 = ''`, "")
	})
	s.team("GET /v1/workspace/invitations", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		type inv struct {
			Email string    `json:"email"`
			Role  string    `json:"role"`
			At    time.Time `json:"created_at"`
		}
		rows, err := s.DB.Query(r.Context(), `SELECT email, role, created_at FROM invitations WHERE workspace_id=$1 ORDER BY email`, *u.Workspace)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[inv])
	})
	s.team("POST /v1/workspace/invitations", true, s.inviteMember)
	s.team("DELETE /v1/workspace/invitations/{email}", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM invitations WHERE email=$1 AND workspace_id=$2`, strings.ToLower(r.PathValue("email")), *u.Workspace)
	})
	s.team("GET /v1/workspace/audit", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		type entry struct {
			ID     int64     `json:"id"`
			At     time.Time `json:"at"`
			User   string    `json:"user"`
			Action string    `json:"action"`
			Target string    `json:"target"`
			IP     string    `json:"ip"`
		}
		rows, err := s.DB.Query(r.Context(), `SELECT a.id, a.at, coalesce(u.email, ''), a.action, a.target, a.ip FROM audit a LEFT JOIN users u ON u.id=a.user_id
			WHERE a.workspace_id=$1 AND ($2 = '' OR a.id < nullif($2, '')::bigint) ORDER BY a.id DESC LIMIT 200`, *u.Workspace, r.URL.Query().Get("before"))
		if err != nil {
			return invalid("before non valido.")
		}
		return items(w, rows, pgx.RowToStructByPos[entry])
	})
	s.team("PUT /v1/workspace/domains/{domain}", true, s.addDomain)
	s.team("DELETE /v1/workspace/domains/{domain}", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `DELETE FROM workspace_domains WHERE domain=$1 AND workspace_id=$2`, strings.ToLower(r.PathValue("domain")), *u.Workspace)
	})
	s.team("PUT /v1/workspace/sso", true, s.setSSO)
	s.team("PUT /v1/workspace/llm", true, s.setLLM)
	s.team("POST /v1/workspace/scim_token", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		t := store.NewSecret("scim")
		if _, err := s.DB.Exec(r.Context(), `UPDATE workspaces SET scim_token_hash=$2 WHERE id=$1`, *u.Workspace, store.Hash(t)); err != nil {
			return err
		}
		s.DB.Audit(r.Context(), u.Workspace, u.ID, "workspace.scim_token", "", clientIP(r))
		reply(w, 201, map[string]string{"token": t})
		return nil
	})
	s.team("DELETE /v1/workspace/scim_token", true, func(w http.ResponseWriter, r *http.Request, u *User) error {
		return s.remove(w, r, `UPDATE workspaces SET scim_token_hash=NULL WHERE id=$1`, *u.Workspace)
	})
}

var errLastOwner = &Error{409, "last_owner", "Il team deve avere almeno un proprietario: nominane prima un altro.", false, nil}

func (s *Server) changeMember(w http.ResponseWriter, r *http.Request, u *User, sql, arg string) error {
	ctx, id := r.Context(), r.PathValue("id")
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		// One change at a time per team, or two owners could remove each other.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR UPDATE`, *u.Workspace); err != nil {
			return err
		}
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id=$1 AND workspace_id=$2`, id, *u.Workspace).Scan(&role); err != nil {
			return err
		}
		if (role == "owner" || arg == "owner") && u.Role != "owner" {
			return errForbidden
		}
		if _, err := tx.Exec(ctx, sql, id, *u.Workspace, arg); err != nil {
			return err
		}
		if arg == "" { // leaving: what they shared with the team goes private again
			for _, q := range []string{`UPDATE folders SET workspace_id=NULL, team_can_edit=false WHERE user_id=$1`, `UPDATE templates SET workspace_id=NULL WHERE user_id=$1`, `UPDATE dictionary SET workspace_id=NULL WHERE user_id=$1`} {
				if _, err := tx.Exec(ctx, q, id); err != nil {
					return err
				}
			}
		}
		var owners int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE workspace_id=$1 AND role='owner' AND active`, *u.Workspace).Scan(&owners); err != nil {
			return err
		}
		if owners == 0 {
			return errLastOwner
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.DB.Audit(ctx, u.Workspace, u.ID, "member.change", id+" "+arg, clientIP(r))
	w.WriteHeader(204)
	return nil
}

func (s *Server) inviteMember(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	if in.Role == "" {
		in.Role = "member"
	}
	if a, err := mail.ParseAddress(in.Email); err != nil || a.Address != in.Email || !slices.Contains([]string{"admin", "member"}, in.Role) {
		return invalid("Email o ruolo non validi.")
	}
	if s.limit.takeAt("invite:"+u.ID, 0.02, 50) > 0 {
		return &Error{429, "rate_limited", "Hai inviato molti inviti. Riprova più tardi.", true, nil}
	}
	var other *string
	err := s.DB.QueryRow(r.Context(), `SELECT workspace_id FROM users WHERE lower(email)=$1`, in.Email).Scan(&other)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if other != nil && *other == *u.Workspace {
		return &Error{409, "invalid_request", "Questa persona fa già parte del team.", false, nil}
	}
	if _, err := s.DB.Exec(r.Context(), `INSERT INTO invitations (workspace_id, email, role) VALUES ($1,$2,$3) ON CONFLICT (workspace_id, email) DO UPDATE SET role=$3`, *u.Workspace, in.Email, in.Role); err != nil {
		return err
	}
	if err := s.Mail.Send(in.Email, u.Email+" ti ha invitato su Botless", u.Email+" ti ha invitato nel suo team su Botless.\n\nPer entrare accedi con questo indirizzo: "+s.PublicURL+"/"); err != nil {
		return &Error{503, "unavailable", "Invito salvato, ma l'email non è partita. Riprova.", true, nil}
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "member.invite", in.Email, clientIP(r))
	w.WriteHeader(204)
	return nil
}

var domainName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)

// addDomain claims a domain; calling it again checks the DNS record.
func (s *Server) addDomain(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx, d := r.Context(), strings.ToLower(r.PathValue("domain"))
	if !domainName.MatchString(d) || public(d) {
		return invalid("Dominio non valido.")
	}
	var ws, token string
	var verified bool
	// An unproven claim does not block the real owner.
	err := s.DB.QueryRow(ctx, `INSERT INTO workspace_domains (domain, workspace_id, verify_token) VALUES ($1,$2,$3)
		ON CONFLICT (domain) DO UPDATE SET
			verify_token = CASE WHEN workspace_domains.verified_at IS NULL AND workspace_domains.workspace_id <> $2 THEN $3 ELSE workspace_domains.verify_token END,
			workspace_id = CASE WHEN workspace_domains.verified_at IS NULL THEN $2 ELSE workspace_domains.workspace_id END
		RETURNING workspace_id, verify_token, verified_at IS NOT NULL`, d, *u.Workspace, "botless-verify="+store.NewID("d")).Scan(&ws, &token, &verified)
	if err != nil {
		return err
	}
	if ws != *u.Workspace {
		return &Error{409, "invalid_request", "Questo dominio appartiene già a un altro team.", false, nil}
	}
	if !verified {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		records, _ := s.lookupTXT(c, d)
		if verified = slices.Contains(records, token); verified {
			if _, err := s.DB.Exec(ctx, `UPDATE workspace_domains SET verified_at=now() WHERE domain=$1 AND workspace_id=$2`, d, ws); err != nil {
				return err
			}
			s.DB.Audit(ctx, u.Workspace, u.ID, "domain.verify", d, clientIP(r))
		}
	}
	reply(w, 200, map[string]any{"domain": d, "txt_record": token, "verified": verified})
	return nil
}

func (s *Server) lookupTXT(ctx context.Context, d string) ([]string, error) {
	if s.txt != nil {
		return s.txt(d), nil
	}
	return net.DefaultResolver.LookupTXT(ctx, d)
}

func (s *Server) setSSO(w http.ResponseWriter, r *http.Request, u *User) error {
	var in struct {
		Type     string `json:"type"`
		Issuer   string `json:"issuer"`
		ClientID string `json:"client_id"`
		Secret   string `json:"client_secret"`
		Metadata string `json:"metadata"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	c := sso{Type: in.Type}
	switch in.Type {
	case "":
	case "oidc":
		i, err := url.Parse(in.Issuer)
		if err != nil || i.Scheme != "https" && !s.Dev || in.ClientID == "" || in.Secret == "" {
			return invalid("Servono issuer (https), client_id e client_secret.")
		}
		c.Issuer, c.ClientID, c.Secret = in.Issuer, in.ClientID, s.DB.Seal([]byte(in.Secret), "sso:"+*u.Workspace)
		if err := s.oidc.fill(r.Context(), &OIDC{Issuer: c.Issuer}); err != nil {
			return invalid("L'issuer non risponde con una configurazione OpenID Connect valida.")
		}
	case "saml":
		c.Metadata = in.Metadata
		if _, err := s.saml(*u.Workspace, c.Metadata); err != nil {
			return invalid("I metadati SAML non sono validi.")
		}
	default:
		return invalid("Tipo di accesso sconosciuto.")
	}
	if _, err := s.DB.Exec(r.Context(), `UPDATE workspaces SET sso=$2 WHERE id=$1`, *u.Workspace, c); err != nil {
		return err
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "workspace.sso", in.Type, clientIP(r))
	w.WriteHeader(204)
	return nil
}

// setLLM points the team to the company's own model. No keys are accepted:
// access is granted to the identity of this server on the company's cloud.
func (s *Server) setLLM(w http.ResponseWriter, r *http.Request, u *User) error {
	var c models.Config
	if err := decode(r, &c); err != nil {
		return err
	}
	if !slices.Contains([]string{"", "bedrock", "vertex", "azure"}, c.Provider) {
		return invalid("Il modello dell'azienda può stare su Bedrock, Vertex o Azure OpenAI.")
	}
	c.BaseURL, c.ExternalID = "", *u.Workspace
	// Otherwise a team could use the models of whoever runs the server.
	if !s.SelfHosted && (c.Provider == "bedrock" && c.RoleARN == "" || c.Provider == "azure" && (c.Tenant == "" || c.ClientID == "") || c.Provider == "vertex") {
		return invalid("Su questo server servono il ruolo AWS (role_arn) per Bedrock, oppure tenant e client_id per Azure. Vertex richiede un'installazione propria.")
	}
	if c.Provider != "" {
		if _, err := models.Build(r.Context(), c); err != nil {
			return invalid(err.Error())
		}
	} else {
		c = models.Config{}
	}
	if _, err := s.DB.Exec(r.Context(), `UPDATE workspaces SET llm=$2 WHERE id=$1`, *u.Workspace, c); err != nil {
		return err
	}
	s.DB.Audit(r.Context(), u.Workspace, u.ID, "workspace.llm", c.Provider, clientIP(r))
	reply(w, 200, c)
	return nil
}

// LLM returns the model that works for a user: the company's when it brought
// one, otherwise the server's if the policy allows it, otherwise nil.
func (s *Server) LLM(ctx context.Context, user string) (llm.Client, error) {
	var c models.Config
	var p Policy
	err := s.DB.QueryRow(ctx, `SELECT coalesce(w.llm, '{}'), coalesce(w.policy, '{}') FROM users u LEFT JOIN workspaces w ON w.id=u.workspace_id WHERE u.id=$1`, user).Scan(&c, &p)
	if err != nil {
		return nil, err
	}
	if c.Provider != "" {
		key := string(jsonOf(c))
		s.llmMu.Lock()
		defer s.llmMu.Unlock()
		if m := s.llms[key]; m != nil {
			return m, nil
		}
		m, err := models.Build(context.WithoutCancel(ctx), c)
		if err != nil {
			return nil, err
		}
		if s.llms == nil {
			s.llms = map[string]llm.Client{}
		}
		s.llms[key] = m
		return m, nil
	}
	if s.DefaultLLM == nil || p.Processing == "local" || len(p.Models) > 0 && !slices.Contains(p.Models, s.DefaultLLM.Name()) {
		return nil, nil
	}
	return s.DefaultLLM, nil
}

// --- SCIM 2.0: the company's directory creates and disables people ---

func (s *Server) scim(pattern string, h func(w http.ResponseWriter, r *http.Request, ws string) error) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		var ws string
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || s.DB.QueryRow(r.Context(), `SELECT id FROM workspaces WHERE scim_token_hash=$1`, store.Hash(tok)).Scan(&ws) != nil {
			scimError(w, 401, "", "token non valido")
			return
		}
		err := h(w, r, ws)
		var e *Error
		switch {
		case err == nil:
		case errors.Is(err, pgx.ErrNoRows):
			scimError(w, 404, "", "utente non trovato")
		case errors.As(err, &e):
			scimError(w, e.Status, e.Code, e.Message)
		default:
			scimError(w, 500, "", "errore interno")
		}
	})
}

func scimError(w http.ResponseWriter, status int, kind, detail string) {
	m := map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:Error"}, "status": itoa(status), "detail": detail}
	if kind != "" {
		m["scimType"] = kind
	}
	scimReply(w, status, m)
}

func scimReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type scimUser struct {
	ID         string
	Email      string
	Name       string
	Active     bool
	ExternalID *string
	CreatedAt  time.Time
}

const scimColumns = `SELECT id, email, name, active, external_id, created_at FROM users WHERE workspace_id=$1`

func (s *Server) scimView(x scimUser) map[string]any {
	first, last, _ := strings.Cut(x.Name, " ")
	v := map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:User"}, "id": x.ID, "userName": x.Email, "displayName": x.Name, "active": x.Active,
		"name": map[string]string{"formatted": x.Name, "givenName": first, "familyName": last}, "emails": []any{map[string]any{"value": x.Email, "primary": true, "type": "work"}},
		"meta": map[string]any{"resourceType": "User", "created": x.CreatedAt, "location": s.PublicURL + "/scim/v2/Users/" + x.ID}}
	if x.ExternalID != nil {
		v["externalId"] = *x.ExternalID
	}
	return v
}

var scimFilter = regexp.MustCompile(`(?i)^\s*(userName|externalId|emails\.value|emails\[type eq "work"\]\.value)\s+eq\s+"([^"]*)"\s*$`)

func (s *Server) scimRoutes() {
	get := func(ctx context.Context, ws, id string) (scimUser, error) {
		rows, err := s.DB.Query(ctx, scimColumns+` AND id=$2`, ws, id)
		if err != nil {
			return scimUser{}, err
		}
		return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[scimUser])
	}
	type input struct {
		UserName    string
		DisplayName string
		ExternalID  *string
		Active      *bool
		Name        struct{ Formatted, GivenName, FamilyName string }
		Emails      []struct {
			Value   string
			Primary bool
		}
	}
	name := func(in input) string {
		n := strings.TrimSpace(in.Name.GivenName + " " + in.Name.FamilyName)
		if n == "" {
			n = in.Name.Formatted
		}
		if n == "" {
			n = in.DisplayName
		}
		return n
	}
	// save applies the state of a person and closes their sessions when they
	// are disabled.
	save := func(ctx context.Context, ws string, x scimUser) error {
		return pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE users SET name=$3, active=$4, external_id=$5 WHERE id=$1 AND workspace_id=$2`, x.ID, ws, x.Name, x.Active, x.ExternalID); err != nil {
				return err
			}
			if x.Active {
				return nil
			}
			var owners int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE workspace_id=$1 AND role='owner' AND active`, ws).Scan(&owners); err != nil {
				return err
			}
			if owners == 0 {
				return errLastOwner
			}
			_, err := tx.Exec(ctx, `DELETE FROM tokens WHERE user_id=$1`, x.ID)
			return err
		})
	}
	decodeUser := func(r *http.Request, v any) error {
		if err := decode(r, v); err != nil {
			return &Error{400, "invalidSyntax", "JSON non valido", false, nil}
		}
		return nil
	}
	s.scim("GET /scim/v2/Users", func(w http.ResponseWriter, r *http.Request, ws string) error {
		q, args := scimColumns, []any{ws}
		if f := r.URL.Query().Get("filter"); f != "" {
			m := scimFilter.FindStringSubmatch(f)
			if m == nil {
				return &Error{400, "invalidFilter", "filtro non supportato", false, nil}
			}
			col := "lower(email)=lower($2)"
			if strings.EqualFold(m[1], "externalId") {
				col = "external_id=$2"
			}
			q, args = q+" AND "+col, append(args, m[2])
		}
		rows, err := s.DB.Query(r.Context(), q+` ORDER BY created_at, id`, args...)
		if err != nil {
			return err
		}
		all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[scimUser])
		if err != nil {
			return err
		}
		start := max(1, atoi(r.URL.Query().Get("startIndex"), 1))
		count := min(max(0, atoi(r.URL.Query().Get("count"), 100)), 500)
		res := []any{}
		for i := start - 1; i < len(all) && len(res) < count; i++ {
			res = append(res, s.scimView(all[i]))
		}
		scimReply(w, 200, map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:ListResponse"}, "totalResults": len(all), "startIndex": start, "itemsPerPage": len(res), "Resources": res})
		return nil
	})
	s.scim("GET /scim/v2/Users/{id}", func(w http.ResponseWriter, r *http.Request, ws string) error {
		x, err := get(r.Context(), ws, r.PathValue("id"))
		if err == nil {
			scimReply(w, 200, s.scimView(x))
		}
		return err
	})
	s.scim("POST /scim/v2/Users", func(w http.ResponseWriter, r *http.Request, ws string) error {
		var in input
		if err := decodeUser(r, &in); err != nil {
			return err
		}
		email := strings.ToLower(in.UserName)
		for _, e := range in.Emails {
			if !strings.Contains(email, "@") || e.Primary {
				email = strings.ToLower(e.Value)
			}
		}
		// The directory speaks only for the domains the company has proven.
		var ok bool
		if s.DB.QueryRow(r.Context(), `SELECT true FROM workspace_domains WHERE domain=$1 AND workspace_id=$2 AND verified_at IS NOT NULL`, domainOf(email), ws).Scan(&ok) != nil {
			return &Error{400, "invalidValue", "il dominio dell'indirizzo non è verificato per questa azienda", false, nil}
		}
		var id string
		err := s.DB.QueryRow(r.Context(), `INSERT INTO users (id, email, name, workspace_id, external_id) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT ((lower(email))) DO UPDATE SET workspace_id=$4, external_id=$5, active=true WHERE users.workspace_id IS NULL RETURNING id`, store.NewID("user"), email, name(in), ws, in.ExternalID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{409, "uniqueness", "utente già presente", false, nil}
		}
		if err != nil {
			return err
		}
		x, err := get(r.Context(), ws, id)
		if err != nil {
			return err
		}
		if in.Active != nil && !*in.Active {
			x.Active = false
			if err := save(r.Context(), ws, x); err != nil {
				return err
			}
		}
		s.DB.Audit(r.Context(), &ws, "", "scim.create", id, clientIP(r))
		scimReply(w, 201, s.scimView(x))
		return nil
	})
	s.scim("PUT /scim/v2/Users/{id}", func(w http.ResponseWriter, r *http.Request, ws string) error {
		x, err := get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			return err
		}
		var in input
		if err := decodeUser(r, &in); err != nil {
			return err
		}
		if n := name(in); n != "" {
			x.Name = n
		}
		if in.ExternalID != nil {
			x.ExternalID = in.ExternalID
		}
		if in.Active != nil {
			x.Active = *in.Active
		}
		if err := save(r.Context(), ws, x); err != nil {
			return err
		}
		scimReply(w, 200, s.scimView(x))
		return nil
	})
	s.scim("PATCH /scim/v2/Users/{id}", func(w http.ResponseWriter, r *http.Request, ws string) error {
		x, err := get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			return err
		}
		var in struct {
			Operations []struct {
				Op, Path string
				Value    any
			}
		}
		if err := decodeUser(r, &in); err != nil {
			return err
		}
		set := func(path string, v any) {
			switch strings.ToLower(path) {
			case "active": // Entra ID sends "False" as a string
				x.Active = v == true || strings.EqualFold(toString(v), "true")
			case "displayname", "name.formatted":
				x.Name = toString(v)
			case "externalid":
				e := toString(v)
				x.ExternalID = &e
			}
		}
		for _, op := range in.Operations {
			if m, ok := op.Value.(map[string]any); ok && op.Path == "" {
				for k, v := range m {
					set(k, v)
				}
			} else if !strings.EqualFold(op.Op, "remove") {
				set(op.Path, op.Value)
			}
		}
		if err := save(r.Context(), ws, x); err != nil {
			return err
		}
		s.DB.Audit(r.Context(), &ws, "", "scim.update", x.ID, clientIP(r))
		scimReply(w, 200, s.scimView(x))
		return nil
	})
	// Deleting disables: meetings are not lost because of a directory change.
	s.scim("DELETE /scim/v2/Users/{id}", func(w http.ResponseWriter, r *http.Request, ws string) error {
		x, err := get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			return err
		}
		x.Active = false
		if err := save(r.Context(), ws, x); err != nil {
			return err
		}
		s.DB.Audit(r.Context(), &ws, "", "scim.disable", x.ID, clientIP(r))
		w.WriteHeader(204)
		return nil
	})
	s.scim("GET /scim/v2/Groups", func(w http.ResponseWriter, _ *http.Request, _ string) error {
		scimReply(w, 200, map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:ListResponse"}, "totalResults": 0, "startIndex": 1, "itemsPerPage": 0, "Resources": []any{}})
		return nil
	})
	s.scim("GET /scim/v2/ServiceProviderConfig", func(w http.ResponseWriter, _ *http.Request, _ string) error {
		no := map[string]any{"supported": false}
		scimReply(w, 200, map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"}, "patch": map[string]any{"supported": true},
			"bulk": map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0}, "filter": map[string]any{"supported": true, "maxResults": 500}, "changePassword": no, "sort": no, "etag": no,
			"authenticationSchemes": []any{map[string]string{"type": "oauthbearertoken", "name": "Token", "description": "Token creato nella console di amministrazione"}}})
		return nil
	})
	s.scim("GET /scim/v2/ResourceTypes", func(w http.ResponseWriter, _ *http.Request, _ string) error {
		scimReply(w, 200, map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:ListResponse"}, "totalResults": 1, "Resources": []any{
			map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"}, "id": "User", "name": "User", "endpoint": "/Users", "schema": "urn:ietf:params:scim:schemas:core:2.0:User"}}})
		return nil
	})
}
