package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ddecaro11/botless/core/meeting"
)

// Event of a calendar.
type Event struct {
	ID           string                `json:"id"`
	Provider     string                `json:"provider"`
	Title        string                `json:"title"`
	Start        time.Time             `json:"start"`
	End          time.Time             `json:"end"`
	Participants []meeting.Participant `json:"participants"`
	JoinURL      string                `json:"join_url,omitempty"`
	Platform     string                `json:"platform,omitempty"`
	Location     string                `json:"location,omitempty"`
	Agenda       string                `json:"agenda,omitempty"`
}

var tags = regexp.MustCompile(`(?s)<style.*?</style>|<[^>]+>`)

func (k *conn) events(ctx context.Context, from, to time.Time) ([]Event, error) {
	out := []Event{}
	if k.p.ID == "google" {
		next := ""
		for range 10 {
			q := url.Values{"timeMin": {from.UTC().Format(time.RFC3339)}, "timeMax": {to.UTC().Format(time.RFC3339)}, "singleEvents": {"true"}, "orderBy": {"startTime"}, "maxResults": {"250"}}
			if next != "" {
				q.Set("pageToken", next)
			}
			var r struct {
				Next  string `json:"nextPageToken"`
				Items []struct {
					ID, Status, Summary, Description, Location, HangoutLink string
					Start, End                                              struct{ DateTime time.Time }
					Attendees                                               []struct {
						Email, DisplayName, ResponseStatus string
						Self, Resource                     bool
					}
					ConferenceData struct {
						EntryPoints []struct{ EntryPointType, URI string }
					}
				}
			}
			if err := k.call(ctx, "GET", "https://www.googleapis.com/calendar/v3/calendars/primary/events?"+q.Encode(), nil, &r); err != nil {
				return nil, err
			}
			for _, x := range r.Items {
				if x.Status == "cancelled" || x.Start.DateTime.IsZero() { // all-day events are not meetings
					continue
				}
				e := Event{ID: x.ID, Provider: "google", Title: x.Summary, Start: x.Start.DateTime, End: x.End.DateTime, Location: x.Location, Participants: []meeting.Participant{}}
				declined := false
				for _, a := range x.Attendees {
					declined = declined || a.Self && a.ResponseStatus == "declined"
					if !a.Resource {
						e.Participants = append(e.Participants, meeting.Participant{Name: a.DisplayName, Email: a.Email})
					}
				}
				if declined {
					continue
				}
				video := x.HangoutLink
				for _, p := range x.ConferenceData.EntryPoints {
					if p.EntryPointType == "video" {
						video = p.URI
					}
				}
				e.JoinURL, e.Platform = meeting.JoinURL(video, x.Location, x.Description)
				e.Agenda = clip(strings.TrimSpace(tags.ReplaceAllString(x.Description, " ")), 4000)
				out = append(out, e)
			}
			if next = r.Next; next == "" {
				break
			}
		}
		return out, nil
	}
	q := url.Values{"startDateTime": {from.UTC().Format(time.RFC3339)}, "endDateTime": {to.UTC().Format(time.RFC3339)}, "$orderby": {"start/dateTime"}, "$top": {"100"},
		"$select": {"id,subject,start,end,isAllDay,isCancelled,attendees,organizer,location,onlineMeeting,body,bodyPreview,responseStatus"}}
	next := "https://graph.microsoft.com/v1.0/me/calendarView?" + q.Encode()
	type address struct {
		EmailAddress struct{ Name, Address string }
	}
	for range 10 {
		var r struct {
			Next  string `json:"@odata.nextLink"`
			Value []struct {
				ID, Subject, BodyPreview string
				Start, End               struct{ DateTime string }
				IsAllDay, IsCancelled    bool
				Attendees                []address
				Organizer                address
				Location                 struct{ DisplayName string }
				OnlineMeeting            *struct{ JoinURL string }
				Body                     struct{ Content string }
				ResponseStatus           struct{ Response string }
			}
		}
		if err := k.call(ctx, "GET", next, nil, &r); err != nil {
			return nil, err
		}
		for _, x := range r.Value {
			if x.IsAllDay || x.IsCancelled || x.ResponseStatus.Response == "declined" {
				continue
			}
			e := Event{ID: x.ID, Provider: "microsoft", Title: x.Subject, Location: x.Location.DisplayName, Participants: []meeting.Participant{}, Agenda: x.BodyPreview}
			var err error
			if e.Start, err = time.Parse("2006-01-02T15:04:05.9999999", x.Start.DateTime); err != nil {
				continue
			}
			if e.End, err = time.Parse("2006-01-02T15:04:05.9999999", x.End.DateTime); err != nil {
				continue
			}
			seen := map[string]bool{}
			for _, a := range append([]address{x.Organizer}, x.Attendees...) {
				if m := strings.ToLower(a.EmailAddress.Address); m != "" && !seen[m] {
					seen[m] = true
					e.Participants = append(e.Participants, meeting.Participant{Name: a.EmailAddress.Name, Email: a.EmailAddress.Address})
				}
			}
			join := ""
			if x.OnlineMeeting != nil {
				join = x.OnlineMeeting.JoinURL
			}
			e.JoinURL, e.Platform = meeting.JoinURL(join, x.Location.DisplayName, x.Body.Content)
			out = append(out, e)
		}
		if next = r.Next; !strings.HasPrefix(next, "https://graph.microsoft.com/") {
			break
		}
	}
	return out, nil
}

// agenda merges the connected calendars. An event present in both appears once.
func (s *Server) agenda(ctx context.Context, u *User, from, to time.Time) ([]Event, []string, error) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	all, problems := []Event{}, []string{}
	connected := false
	for _, p := range []string{"google", "microsoft"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, err := s.open(ctx, u.ID, p)
			var list []Event
			if err == nil {
				list, err = k.events(ctx, from, to)
			}
			mu.Lock()
			defer mu.Unlock()
			var e *Error
			if errors.As(err, &e) && e.Code == "not_connected" && !strings.Contains(e.Message, "scaduto") {
				return
			}
			connected = true
			if err != nil {
				problems = append(problems, providerName(p)+": "+err.Error())
				if e != nil {
					problems[len(problems)-1] = e.Message
				}
				return
			}
			all = append(all, list...)
		}()
	}
	wg.Wait()
	if !connected {
		return nil, nil, &Error{409, "not_connected", "Nessun calendario collegato: collegalo dalle impostazioni.", false, nil}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Start.Before(all[j].Start) })
	out := []Event{}
	seen := map[string]bool{}
	for _, e := range all {
		key := e.Start.UTC().String() + e.Title
		if !seen[key] {
			seen[key] = true
			out = append(out, e)
		}
	}
	return out, problems, nil
}

func (s *Server) calendarRoutes() {
	s.api("GET /v1/calendar/events", func(w http.ResponseWriter, r *http.Request, u *User) error {
		from, err := day(r.URL.Query().Get("from"), false)
		if err != nil {
			return err
		}
		to, err := day(r.URL.Query().Get("to"), true)
		if err != nil {
			return err
		}
		if from == nil {
			t := time.Now().Add(-time.Hour)
			from = &t
		}
		if to == nil {
			t := from.AddDate(0, 0, 7)
			to = &t
		}
		if to.Sub(*from) > 100*24*time.Hour || to.Before(*from) {
			return invalid("Periodo non valido.")
		}
		list, problems, err := s.agenda(r.Context(), u, *from, *to)
		if err != nil {
			return err
		}
		reply(w, 200, map[string]any{"items": list, "problems": problems})
		return nil
	})
}

func (t *toolbox) calendar(ctx context.Context, in json.RawMessage) (string, error) {
	f, err := t.filter(in)
	if err != nil {
		return "", err
	}
	if f.From == nil || f.To == nil || f.To.Sub(*f.From) > 100*24*time.Hour {
		return "", invalid("Periodo non valido.")
	}
	list, _, err := t.s.agenda(ctx, t.u, *f.From, *f.To)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range list {
		var who []string
		for _, p := range e.Participants {
			who = append(who, strings.TrimSpace(p.Name+" <"+p.Email+">"))
		}
		fmt.Fprintf(&b, "- %s – %s | %s | %s\n", e.Start.Format(time.RFC3339), e.End.Format("15:04"), e.Title, strings.Join(who, ", "))
	}
	if b.Len() == 0 {
		return "No events.", nil
	}
	return b.String(), nil
}

type newEvent struct {
	Title, Start, End, Description string
	Attendees                      []string
}

func (t *toolbox) createEvent(ctx context.Context, in json.RawMessage) (string, error) {
	var x newEvent
	if err := json.Unmarshal(in, &x); err != nil {
		return "", err
	}
	a, err := time.Parse(time.RFC3339, x.Start)
	b, err2 := time.Parse(time.RFC3339, x.End)
	if err != nil || err2 != nil || !b.After(a) {
		return "", invalid("Orario non valido.")
	}
	k, err := t.s.open(ctx, t.u.ID, "google")
	var e *Error
	if errors.As(err, &e) && e.Code == "not_connected" {
		k, err = t.s.open(ctx, t.u.ID, "microsoft")
	}
	if err != nil {
		return "", err
	}
	people := []any{}
	if k.p.ID == "google" {
		for _, m := range x.Attendees {
			people = append(people, map[string]string{"email": m})
		}
		var r struct{ HTMLLink string }
		err = k.call(ctx, "POST", "https://www.googleapis.com/calendar/v3/calendars/primary/events?sendUpdates=all", map[string]any{"summary": x.Title, "description": x.Description, "attendees": people,
			"start": map[string]string{"dateTime": x.Start}, "end": map[string]string{"dateTime": x.End}}, &r)
		return "Evento creato: " + r.HTMLLink, err
	}
	for _, m := range x.Attendees {
		people = append(people, map[string]any{"emailAddress": map[string]string{"address": m}, "type": "required"})
	}
	var r struct{ WebLink string }
	utc := func(t time.Time) map[string]string {
		return map[string]string{"dateTime": t.UTC().Format("2006-01-02T15:04:05"), "timeZone": "UTC"}
	}
	err = k.call(ctx, "POST", "https://graph.microsoft.com/v1.0/me/events", map[string]any{"subject": x.Title, "body": map[string]string{"contentType": "text", "content": x.Description}, "attendees": people, "start": utc(a), "end": utc(b)}, &r)
	return "Evento creato: " + r.WebLink, err
}
