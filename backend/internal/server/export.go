package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ddecaro11/botless/core/meeting"
	"github.com/ddecaro11/botless/core/summary"
)

var taskProviders = []string{"jira", "linear", "asana", "github", "notion", "gmail"}

// block is a line of the simple Markdown that Botless writes.
type block struct {
	kind string // h1 h2 bullet todo p
	text string
	done bool
}

func blocks(md string) []block {
	var out []block
	for _, l := range strings.Split(md, "\n") {
		l = strings.TrimSpace(l)
		b := block{kind: "p", text: l}
		switch {
		case l == "":
			continue
		case strings.HasPrefix(l, "# "):
			b = block{kind: "h1", text: l[2:]}
		case strings.HasPrefix(l, "## "), strings.HasPrefix(l, "### "):
			b = block{kind: "h2", text: strings.TrimLeft(l, "# ")}
		case strings.HasPrefix(l, "- [ ] "):
			b = block{kind: "todo", text: l[6:]}
		case strings.HasPrefix(l, "- [x] "):
			b = block{kind: "todo", text: l[6:], done: true}
		case strings.HasPrefix(l, "- "), strings.HasPrefix(l, "* "):
			b = block{kind: "bullet", text: l[2:]}
		case len(l) > 2 && l[0] == '_' && l[len(l)-1] == '_':
			b.text = l[1 : len(l)-1]
		}
		out = append(out, b)
	}
	return out
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// targets lists where things can be sent to.
func (k *conn) targets(ctx context.Context) ([]Target, error) {
	var out []Target
	switch k.p.ID {
	case "notion":
		var r struct {
			Results []struct {
				ID, Object string
				Title      []struct {
					Text string `json:"plain_text"`
				}
				Properties map[string]struct {
					Type  string
					Title []struct {
						Text string `json:"plain_text"`
					}
				}
			}
		}
		if err := k.call(ctx, "POST", "https://api.notion.com/v1/search", map[string]any{"page_size": 100}, &r); err != nil {
			return nil, err
		}
		for _, x := range r.Results {
			t := x.Title
			for _, p := range x.Properties {
				if p.Type == "title" && x.Object == "page" {
					t = p.Title
				}
			}
			name := ""
			for _, p := range t {
				name += p.Text
			}
			if name == "" {
				name = "Senza titolo"
			}
			out = append(out, Target{x.Object + ":" + x.ID, name})
		}
	case "slack":
		cursor := ""
		for range 5 {
			var r struct {
				OK       bool
				Error    string
				Channels []struct{ ID, Name string }
				Meta     struct {
					Next string `json:"next_cursor"`
				} `json:"response_metadata"`
			}
			if err := k.call(ctx, "GET", "https://slack.com/api/conversations.list?exclude_archived=true&limit=200&types=public_channel,private_channel&cursor="+url.QueryEscape(cursor), nil, &r); err != nil {
				return nil, err
			}
			if !r.OK {
				return nil, k.slackError(ctx, r.Error)
			}
			for _, c := range r.Channels {
				out = append(out, Target{c.ID, "#" + c.Name})
			}
			if cursor = r.Meta.Next; cursor == "" {
				break
			}
		}
	case "jira":
		var r struct {
			Values []struct{ Key, Name string }
		}
		if err := k.call(ctx, "GET", k.jira("/rest/api/3/project/search?maxResults=100&action=create"), nil, &r); err != nil {
			return nil, err
		}
		for _, x := range r.Values {
			out = append(out, Target{x.Key, x.Name + " (" + x.Key + ")"})
		}
	case "linear":
		var r struct{ Teams struct{ Nodes []Target } }
		if err := k.graphql(ctx, `query { teams(first: 100) { nodes { id name } } }`, nil, &r); err != nil {
			return nil, err
		}
		out = r.Teams.Nodes
	case "asana":
		var ws struct {
			Data []struct{ GID, Name string }
		}
		if err := k.call(ctx, "GET", "https://app.asana.com/api/1.0/workspaces", nil, &ws); err != nil {
			return nil, err
		}
		for _, w := range ws.Data {
			var ps struct {
				Data []struct{ GID, Name string }
			}
			if err := k.call(ctx, "GET", "https://app.asana.com/api/1.0/projects?archived=false&limit=100&workspace="+url.QueryEscape(w.GID), nil, &ps); err != nil {
				return nil, err
			}
			for _, p := range ps.Data {
				out = append(out, Target{p.GID, p.Name + " (" + w.Name + ")"})
			}
		}
	case "github":
		var r []struct {
			Name string `json:"full_name"`
		}
		if err := k.call(ctx, "GET", "https://api.github.com/user/repos?per_page=100&sort=pushed", nil, &r); err != nil {
			return nil, err
		}
		for _, x := range r {
			out = append(out, Target{x.Name, x.Name})
		}
	case "hubspot":
		return nil, k.call(ctx, "GET", "https://api.hubapi.com/crm/v3/objects/contacts?limit=1", nil, nil)
	}
	return out, nil
}

func (k *conn) slackError(ctx context.Context, code string) error {
	switch code {
	case "invalid_auth", "token_revoked", "account_inactive", "not_authed", "token_expired":
		return k.expired(ctx)
	}
	return &Error{422, "integration_error", "Slack ha rifiutato la richiesta: " + code + ".", false, nil}
}

func (k *conn) jira(path string) string {
	if k.c.Manual {
		return "https://" + k.c.Site + path
	}
	return "https://api.atlassian.com/ex/jira/" + url.PathEscape(k.c.Cloud) + path
}

func (k *conn) graphql(ctx context.Context, q string, vars map[string]any, out any) error {
	var r struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	if err := k.call(ctx, "POST", "https://api.linear.app/graphql", map[string]any{"query": q, "variables": vars}, &r); err != nil {
		return err
	}
	if len(r.Errors) > 0 {
		return &Error{422, "integration_error", "Linear ha rifiutato la richiesta: " + r.Errors[0].Message, false, nil}
	}
	return json.Unmarshal(r.Data, out)
}

func (k *conn) target() (string, error) {
	if k.settings.Target == nil || k.settings.Target.ID == "" {
		return "", &Error{409, "target_required", "Scegli prima dove esportare in " + k.p.Name + ", dalle impostazioni.", false, nil}
	}
	return k.settings.Target.ID, nil
}

// createTask makes one issue, task, page or draft and returns its address.
func (k *conn) createTask(ctx context.Context, title, md, due, to string) (string, error) {
	title = clip(strings.Join(strings.Fields(title), " "), 250)
	if k.p.ID == "gmail" {
		return k.draft(ctx, to, title, md)
	}
	target, err := k.target()
	if err != nil {
		return "", err
	}
	switch k.p.ID {
	case "jira":
		var types struct {
			IssueTypes []struct {
				ID, Name string
				Subtask  bool
			}
		}
		if err := k.call(ctx, "GET", k.jira("/rest/api/3/issue/createmeta/"+url.PathEscape(target)+"/issuetypes"), nil, &types); err != nil {
			return "", err
		}
		kind := ""
		for _, t := range types.IssueTypes {
			if n := strings.ToLower(t.Name); !t.Subtask && (kind == "" || n == "task" || n == "attività") {
				kind = t.ID
			}
		}
		fields := map[string]any{"project": map[string]string{"key": target}, "summary": title, "issuetype": map[string]string{"id": kind}, "description": adf(md)}
		if due != "" {
			fields["duedate"] = due
		}
		var r struct{ Key string }
		if err := k.call(ctx, "POST", k.jira("/rest/api/3/issue"), map[string]any{"fields": fields}, &r); err != nil {
			return "", err
		}
		if k.c.Site != "" {
			return "https://" + k.c.Site + "/browse/" + r.Key, nil
		}
		return r.Key, nil
	case "linear":
		in := map[string]any{"teamId": target, "title": title, "description": md}
		if due != "" {
			in["dueDate"] = due
		}
		var r struct {
			IssueCreate struct{ Issue struct{ URL string } }
		}
		err := k.graphql(ctx, `mutation($in: IssueCreateInput!) { issueCreate(input: $in) { issue { url } } }`, map[string]any{"in": in}, &r)
		return r.IssueCreate.Issue.URL, err
	case "asana":
		d := map[string]any{"name": title, "notes": plain(md), "projects": []string{target}}
		if due != "" {
			d["due_on"] = due
		}
		var r struct {
			Data struct {
				URL string `json:"permalink_url"`
			}
		}
		err := k.call(ctx, "POST", "https://app.asana.com/api/1.0/tasks?opt_fields=permalink_url", map[string]any{"data": d}, &r)
		return r.Data.URL, err
	case "github":
		if strings.Count(target, "/") != 1 || strings.ContainsAny(target, "?#% ") || strings.Contains(target, "..") {
			return "", invalid("Repository non valido.")
		}
		if due != "" {
			md += "\n\nScadenza: " + due
		}
		var r struct {
			URL string `json:"html_url"`
		}
		err := k.call(ctx, "POST", "https://api.github.com/repos/"+target+"/issues", map[string]any{"title": title, "body": md}, &r)
		return r.URL, err
	case "notion":
		return k.notionPage(ctx, target, title, md)
	}
	return "", errNotFound
}

func adf(md string) map[string]any {
	content := []any{}
	text := func(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }
	for _, b := range blocks(md) {
		switch b.kind {
		case "h1", "h2":
			content = append(content, map[string]any{"type": "heading", "attrs": map[string]int{"level": 2}, "content": text(b.text)})
		case "bullet", "todo":
			content = append(content, map[string]any{"type": "bulletList", "content": []any{map[string]any{"type": "listItem", "content": []any{map[string]any{"type": "paragraph", "content": text(b.text)}}}}})
		default:
			content = append(content, map[string]any{"type": "paragraph", "content": text(b.text)})
		}
	}
	return map[string]any{"type": "doc", "version": 1, "content": content}
}

func plain(md string) string {
	var b strings.Builder
	for _, x := range blocks(md) {
		switch x.kind {
		case "h1", "h2":
			b.WriteString("\n" + strings.ToUpper(x.text) + "\n")
		case "bullet", "todo":
			b.WriteString("• " + x.text + "\n")
		default:
			b.WriteString(x.text + "\n")
		}
	}
	return strings.TrimSpace(b.String())
}

func toHTML(md string) string {
	var b strings.Builder
	list := false
	for _, x := range blocks(md) {
		item := x.kind == "bullet" || x.kind == "todo"
		if item != list {
			b.WriteString(map[bool]string{true: "<ul>", false: "</ul>"}[item])
			list = item
		}
		t := html.EscapeString(x.text)
		switch {
		case item:
			b.WriteString("<li>" + t + "</li>")
		case x.kind == "p":
			b.WriteString("<p>" + t + "</p>")
		default:
			b.WriteString("<h3>" + t + "</h3>")
		}
	}
	if list {
		b.WriteString("</ul>")
	}
	return b.String()
}

func (k *conn) notionPage(ctx context.Context, target, title, md string) (string, error) {
	kind, id, _ := strings.Cut(target, ":")
	rich := func(s string) []any {
		var out []any
		for r := []rune(s); len(r) > 0; r = r[min(len(r), 1900):] {
			out = append(out, map[string]any{"type": "text", "text": map[string]string{"content": string(r[:min(len(r), 1900)])}})
		}
		return out
	}
	children := []any{}
	for _, b := range blocks(md) {
		t := map[string]string{"h1": "heading_2", "h2": "heading_2", "bullet": "bulleted_list_item", "todo": "to_do", "p": "paragraph"}[b.kind]
		if b.kind == "h1" && b.text == title {
			continue
		}
		body := map[string]any{"rich_text": rich(b.text)}
		if t == "to_do" {
			body["checked"] = b.done
		}
		children = append(children, map[string]any{"object": "block", "type": t, t: body})
	}
	prop := "title"
	parent := map[string]string{"page_id": id}
	if kind == "database" {
		parent = map[string]string{"database_id": id}
		var db struct {
			Properties map[string]struct{ Type string }
		}
		if err := k.call(ctx, "GET", "https://api.notion.com/v1/databases/"+url.PathEscape(id), nil, &db); err != nil {
			return "", err
		}
		for name, p := range db.Properties {
			if p.Type == "title" {
				prop = name
			}
		}
	}
	first := children[:min(100, len(children))]
	var r struct{ ID, URL string }
	if err := k.call(ctx, "POST", "https://api.notion.com/v1/pages", map[string]any{"parent": parent, "properties": map[string]any{prop: map[string]any{"title": rich(title)}}, "children": first}, &r); err != nil {
		return "", err
	}
	for rest := children[len(first):]; len(rest) > 0; rest = rest[min(100, len(rest)):] {
		if err := k.call(ctx, "PATCH", "https://api.notion.com/v1/blocks/"+url.PathEscape(r.ID)+"/children", map[string]any{"children": rest[:min(100, len(rest))]}, nil); err != nil {
			return r.URL, err
		}
	}
	return r.URL, nil
}

// draft leaves an email in the drafts of Gmail; the user sends it.
func (k *conn) draft(ctx context.Context, to, subject, body string) (string, error) {
	for _, a := range strings.Split(to, ",") {
		if strings.ContainsAny(a, "\r\n<>\"") {
			return "", invalid("Destinatario non valido.")
		}
	}
	subject = strings.Join(strings.Fields(subject), " ")
	msg := "To: " + to + "\r\nSubject: " + mime.BEncoding.Encode("utf-8", subject) + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	b := base64.StdEncoding.EncodeToString([]byte(body))
	for len(b) > 0 {
		n := min(76, len(b))
		msg += b[:n] + "\r\n"
		b = b[n:]
	}
	var r struct{ Message struct{ ID string } }
	err := k.call(ctx, "POST", "https://gmail.googleapis.com/gmail/v1/users/me/drafts", map[string]any{"message": map[string]string{"raw": base64.URLEncoding.EncodeToString([]byte(msg))}}, &r)
	return "https://mail.google.com/mail/#drafts?compose=" + r.Message.ID, err
}

// crm records the meeting on the contacts that took part in it.
func (k *conn) crm(ctx context.Context, m *Meeting, sum *meeting.Summary, emails []string) (string, error) {
	if len(emails) == 0 {
		return "", &Error{422, "integration_error", "La riunione non ha partecipanti con un indirizzo email da cercare nel CRM.", false, nil}
	}
	md := summary.Markdown(*sum, m.StartedAt)
	none := &Error{422, "integration_error", "Nessun partecipante è tra i contatti di " + k.p.Name + ".", false, nil}
	if k.p.ID == "hubspot" {
		var found struct{ Results []struct{ ID string } }
		if err := k.call(ctx, "POST", "https://api.hubapi.com/crm/v3/objects/contacts/search", map[string]any{"limit": 100, "properties": []string{"email"},
			"filterGroups": []any{map[string]any{"filters": []any{map[string]any{"propertyName": "email", "operator": "IN", "values": emails}}}}}, &found); err != nil {
			return "", err
		}
		if len(found.Results) == 0 {
			return "", none
		}
		link := func(kind int) []any {
			out := []any{}
			for _, c := range found.Results {
				out = append(out, map[string]any{"to": map[string]string{"id": c.ID}, "types": []any{map[string]any{"associationCategory": "HUBSPOT_DEFINED", "associationTypeId": kind}}})
			}
			return out
		}
		var r struct{ ID string }
		if err := k.call(ctx, "POST", "https://api.hubapi.com/crm/v3/objects/notes", map[string]any{"properties": map[string]any{"hs_timestamp": m.StartedAt.UTC().Format(time.RFC3339), "hs_note_body": toHTML(md)}, "associations": link(202)}, &r); err != nil {
			return "", err
		}
		if k.settings.Tasks {
			for _, a := range sum.ActionItems {
				due := a.DueDate + "T09:00:00Z"
				if a.DueDate == "" {
					due = time.Now().AddDate(0, 0, 7).UTC().Format(time.RFC3339)
				}
				if err := k.call(ctx, "POST", "https://api.hubapi.com/crm/v3/objects/tasks", map[string]any{"properties": map[string]any{"hs_timestamp": due, "hs_task_subject": clip(a.Text, 250), "hs_task_status": "NOT_STARTED"}, "associations": link(204)}, nil); err != nil {
					return "", err
				}
			}
		}
		return "https://app.hubspot.com/", nil
	}
	base := strings.TrimRight(k.c.Instance, "/") + "/services/data/v61.0"
	quoted := []string{}
	for _, e := range emails {
		quoted = append(quoted, "'"+strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(e)+"'")
	}
	var found struct {
		Records []struct {
			ID string `json:"Id"`
		}
	}
	for _, object := range []string{"Contact", "Lead"} {
		if err := k.call(ctx, "GET", base+"/query?q="+url.QueryEscape("SELECT Id FROM "+object+" WHERE Email IN ("+strings.Join(quoted, ",")+") LIMIT 1"), nil, &found); err != nil {
			return "", err
		}
		if len(found.Records) > 0 {
			break
		}
	}
	if len(found.Records) == 0 {
		return "", none
	}
	who := found.Records[0].ID
	var r struct{ ID string }
	if err := k.call(ctx, "POST", base+"/sobjects/Task", map[string]any{"Subject": clip("Riunione: "+m.Title, 250), "Description": clip(plain(md), 32000), "WhoId": who, "Status": "Completed", "ActivityDate": m.StartedAt.Format("2006-01-02")}, &r); err != nil {
		return "", err
	}
	if k.settings.Tasks {
		for _, a := range sum.ActionItems {
			t := map[string]any{"Subject": clip(a.Text, 250), "WhoId": who, "Status": "Not Started"}
			if a.DueDate != "" {
				t["ActivityDate"] = a.DueDate
			}
			if err := k.call(ctx, "POST", base+"/sobjects/Task", t, nil); err != nil {
				return "", err
			}
		}
	}
	return strings.TrimRight(k.c.Instance, "/") + "/" + r.ID, nil
}

// Exported item of a meeting.
type Exported struct {
	Provider string    `json:"provider"`
	Item     string    `json:"item"`
	URL      string    `json:"url"`
	At       time.Time `json:"created_at"`
}

// once runs an export unless it was already done: exports are asked for by
// people and by the automatic rule, and jobs may run twice.
func (s *Server) once(ctx context.Context, meetingID, user, provider, item string, f func() (string, error)) (string, error) {
	tag, err := s.DB.Exec(ctx, `INSERT INTO exports (meeting_id, user_id, provider, item) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, meetingID, user, provider, item)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		var link string
		err := s.DB.QueryRow(ctx, `SELECT url FROM exports WHERE meeting_id=$1 AND user_id=$2 AND provider=$3 AND item=$4`, meetingID, user, provider, item).Scan(&link)
		return link, err
	}
	link, err := f()
	c := context.WithoutCancel(ctx)
	if err != nil {
		_, _ = s.DB.Exec(c, `DELETE FROM exports WHERE meeting_id=$1 AND user_id=$2 AND provider=$3 AND item=$4`, meetingID, user, provider, item)
		return "", err
	}
	_, err = s.DB.Exec(c, `UPDATE exports SET url=$5 WHERE meeting_id=$1 AND user_id=$2 AND provider=$3 AND item=$4`, meetingID, user, provider, item, link)
	return link, err
}

func (s *Server) export(ctx context.Context, u *User, m *Meeting, provider string, only []int) error {
	k, err := s.open(ctx, u.ID, provider)
	if err != nil {
		return err
	}
	if !exportAllowed(u, k.p) {
		return errForbidden
	}
	sum, _, err := s.content(ctx, m)
	if err != nil {
		return err
	}
	md := summary.Markdown(*sum, m.StartedAt)
	switch provider {
	case "notion":
		if only == nil {
			_, err = s.once(ctx, m.ID, u.ID, provider, "summary", func() (string, error) {
				t, err := k.target()
				if err != nil {
					return "", err
				}
				return k.notionPage(ctx, t, m.Title, md)
			})
			return err
		}
	case "slack":
		_, err = s.once(ctx, m.ID, u.ID, provider, "summary", func() (string, error) {
			t, err := k.target()
			if err != nil {
				return "", err
			}
			esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
			var b strings.Builder
			for _, x := range blocks(md) {
				switch text := esc.Replace(x.text); x.kind {
				case "h1", "h2":
					b.WriteString("\n*" + text + "*\n")
				case "bullet":
					b.WriteString("• " + text + "\n")
				case "todo":
					b.WriteString("☐ " + text + "\n")
				default:
					b.WriteString(text + "\n")
				}
			}
			var r struct {
				OK    bool
				Error string
			}
			if err := k.call(ctx, "POST", "https://slack.com/api/chat.postMessage", map[string]any{"channel": t, "text": clip(strings.TrimSpace(b.String()), 38000), "unfurl_links": false}, &r); err != nil {
				return "", err
			}
			if !r.OK {
				return "", k.slackError(ctx, r.Error)
			}
			return "", nil
		})
		return err
	case "hubspot", "salesforce":
		_, err = s.once(ctx, m.ID, u.ID, provider, "summary", func() (string, error) { return k.crm(ctx, m, sum, s.others(u, m.Participants)) })
		return err
	case "gmail":
		_, err = s.once(ctx, m.ID, u.ID, provider, "email", func() (string, error) {
			subject, body := m.Title, plain(md)
			if e := sum.FollowUpEmail; e != nil {
				subject, body = e.Subject, e.Body
			}
			return k.draft(ctx, strings.Join(s.others(u, m.Participants), ", "), subject, body)
		})
		return err
	case "google", "microsoft":
		return invalid("Un calendario non riceve esportazioni.")
	}
	for i, a := range sum.ActionItems {
		if only != nil && !slices.Contains(only, i) || only == nil && a.Done {
			continue
		}
		// The text identifies the item: positions change when it is edited.
		if _, err := s.once(ctx, m.ID, u.ID, provider, "action:"+clip(a.Text, 200), func() (string, error) {
			body := "Dalla riunione «" + m.Title + "» del " + m.StartedAt.Format("02/01/2006") + "."
			if a.Owner != nil {
				body += "\n\nResponsabile: " + strings.TrimSpace(a.Owner.Name+" "+a.Owner.Email)
			}
			return k.createTask(ctx, a.Text, body, a.DueDate, "")
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) exportRoutes() {
	list := func(w http.ResponseWriter, r *http.Request, u *User) error {
		rows, err := s.DB.Query(r.Context(), `SELECT provider, item, url, created_at FROM exports WHERE meeting_id=$1 AND user_id=$2 ORDER BY id`, r.PathValue("id"), u.ID)
		if err != nil {
			return err
		}
		return items(w, rows, pgx.RowToStructByPos[Exported])
	}
	s.api("GET /v1/meetings/{id}/exports", list)
	s.api("POST /v1/meetings/{id}/exports", func(w http.ResponseWriter, r *http.Request, u *User) error {
		m, err := s.meeting(r.Context(), u, r.PathValue("id"))
		if err != nil {
			return err
		}
		var in struct {
			Provider string `json:"provider"`
			Items    []int  `json:"action_items"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		if err := s.export(ctx, u, m, in.Provider, in.Items); err != nil {
			return err
		}
		s.DB.Audit(ctx, u.Workspace, u.ID, "meeting.export."+in.Provider, m.ID, clientIP(r))
		return list(w, r, u)
	})
}

// exportJob runs the automatic exports. The key is "<meeting>/<provider>".
func (s *Server) exportJob(ctx context.Context, key string, _ bool) error {
	id, provider, _ := strings.Cut(key, "/")
	var owner string
	if err := s.DB.QueryRow(ctx, `SELECT user_id FROM meetings WHERE id=$1`, id).Scan(&owner); err != nil {
		return ignoreGone(err)
	}
	u, err := s.loadUser(ctx, owner)
	if err != nil {
		return ignoreGone(err)
	}
	m, err := s.meeting(ctx, u, id)
	if err != nil {
		return ignoreGone(err)
	}
	return settle(s.export(ctx, u, m, provider, nil))
}

func ignoreGone(err error) error {
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errUnauthorized) {
		return nil
	}
	return err
}

func (t *toolbox) exportTask(ctx context.Context, in json.RawMessage) (string, error) {
	p := str(in, "provider")
	if !slices.Contains(taskProviders, p) {
		return "", errNotFound
	}
	k, err := t.s.open(ctx, t.u.ID, p)
	if err != nil {
		return "", err
	}
	if !exportAllowed(t.u, k.p) {
		return "", errForbidden
	}
	link, err := k.createTask(ctx, str(in, "title"), str(in, "body"), str(in, "due_date"), str(in, "to"))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Creato in %s: %s", k.p.Name, link), nil
}
