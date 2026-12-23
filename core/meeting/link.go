package meeting

import (
	"net/url"
	"regexp"
	"strings"
)

var link = regexp.MustCompile(`https?://[^\s"'<>)\]]+`)

// JoinURL finds the address of a video call in the texts of a calendar event,
// in order of preference, and says which service it belongs to.
func JoinURL(texts ...string) (join, platform string) {
	for _, t := range texts {
		for _, raw := range link.FindAllString(t, -1) {
			raw = strings.TrimRight(raw, ".,;")
			u, err := url.Parse(raw)
			if err != nil {
				continue
			}
			if h := strings.ToLower(u.Hostname()); strings.HasSuffix(h, "safelinks.protection.outlook.com") {
				if raw = u.Query().Get("url"); raw == "" {
					continue
				}
				if u, err = url.Parse(raw); err != nil {
					continue
				}
			}
			if p := service(u); p != "" {
				return raw, p
			}
		}
	}
	return "", ""
}

func service(u *url.URL) string {
	h := strings.ToLower(u.Hostname())
	is := func(domain string) bool { return h == domain || strings.HasSuffix(h, "."+domain) }
	switch {
	case u.Scheme != "https":
		return ""
	case (is("zoom.us") || is("zoom.com") || is("zoomgov.com")) && (strings.Contains(u.Path, "/j/") || strings.Contains(u.Path, "/w/") || strings.Contains(u.Path, "/my/") || strings.Contains(u.Path, "/s/")):
		return "zoom"
	case h == "meet.google.com" && len(u.Path) > 1:
		return "google_meet"
	case h == "teams.microsoft.com" && (strings.HasPrefix(u.Path, "/l/meetup-join") || strings.HasPrefix(u.Path, "/meet")), h == "teams.live.com" && strings.HasPrefix(u.Path, "/meet"):
		return "teams"
	case is("webex.com") && (strings.Contains(u.Path, "/meet") || strings.Contains(u.Path, "/j.php") || strings.Contains(u.Path, "/join")):
		return "webex"
	case h == "app.slack.com" && strings.HasPrefix(u.Path, "/huddle"):
		return "slack"
	case is("whereby.com"), h == "meet.jit.si", is("gotomeeting.com"), is("gotomeet.me"), h == "app.chime.aws", is("around.co"):
		return "other"
	}
	return ""
}
