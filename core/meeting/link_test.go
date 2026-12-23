package meeting

import "testing"

func TestJoinURL(t *testing.T) {
	for in, want := range map[string]string{
		"Entra: https://us02web.zoom.us/j/123?pwd=ab.":                                                            "zoom",
		"<a href=\"https://teams.microsoft.com/l/meetup-join/19%3ameeting/0?context=x\">Partecipa</a>":            "teams",
		"https://eur01.safelinks.protection.outlook.com/?url=https%3A%2F%2Fmeet.google.com%2Fabc-defg-hij&data=1": "google_meet",
		"https://acme.webex.com/acme/j.php?MTID=1":                                                                "webex",
		"https://zoom.us.evil.com/j/1":                                                                            "",
		"https://zoom.us/pricing":                                                                                 "",
		"nessun link":                                                                                             "",
	} {
		if u, p := JoinURL("sala 3", in); p != want || (p == "") != (u == "") {
			t.Errorf("%q: %q %q", in, u, p)
		}
	}
}
