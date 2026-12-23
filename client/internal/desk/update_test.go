package desk

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"botless/client/internal/app"
	"botless/client/internal/config"
)

func TestUpdate(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) }))
	defer srv.Close()
	f := setup(t, func(c *config.Config, _ *app.Options) { c.BackendURL = srv.URL })
	for in, want := range map[string]bool{
		`{"version":"99.0","url":"https://example.com/get"}`: true,
		`{"version":"99.0","url":"http://example.com/get"}`:  false,
		`{"version":"0.0.1","url":"https://example.com"}`:    false,
		`{"version":"","url":""}`:                            false,
	} {
		answer = in
		if err := f.checkUpdate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.State().Update != nil; got != want {
			t.Errorf("%s: update %v", in, got)
		}
	}
}
