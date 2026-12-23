package server

import (
	"net/http"

	"github.com/ddecaro11/botless/core/webui"
)

// appRoutes serves the interface, for browsers and phones, at /app/.
func (s *Server) appRoutes() {
	files := http.StripPrefix("/app", http.FileServerFS(webui.Files))
	s.mux.HandleFunc("GET /app/", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; worker-src 'self'; manifest-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Permissions-Policy", "microphone=(self), camera=(), geolocation=()")
		h.Set("Cache-Control", "no-cache")
		// Whoever has no session goes straight to the sign-in.
		if r.URL.Path == "/app/" && s.webUser(r) == nil {
			http.Redirect(w, r, "/login?next=/app/", http.StatusSeeOther)
			return
		}
		files.ServeHTTP(w, r)
	})
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/app/", http.StatusSeeOther) })
}
