// Package localapi lets the command line tool talk to the running program:
// the same requests the interface makes, on a port of this computer only, for
// whoever can read a file of the user.
package localapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	name   = "local-api.json"
	cookie = "botless_local"
)

type address struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// Server of the local requests.
type Server struct {
	Handler http.Handler
	Pages   fs.FS // the interface too, for development
	Port    int   // 0 for any

	mu   sync.Mutex
	subs map[chan [2]string]bool
	addr address
}

// Emit sends an event to who is listening on /local/events.
func (s *Server) Emit(event string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.subs {
		select {
		case c <- [2]string{event, string(b)}:
		default: // too slow: the next state replaces what it missed
		}
	}
}

// Run serves until ctx ends. started receives the address to open.
func (s *Server) Run(ctx context.Context, dir string, started func(url string)) error {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.Port))
	if err != nil {
		return err
	}
	s.addr = address{URL: "http://" + l.Addr().String(), Token: rand.Text()}
	b, err := json.Marshal(s.addr)
	if err != nil {
		return err
	}
	file := filepath.Join(dir, name)
	tmp := file + ".tmp"
	_ = os.Remove(tmp) // so that the permissions are those given here
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		return err
	}
	defer func() {
		if a, err := read(dir); err == nil && a == s.addr {
			_ = os.Remove(file)
		}
	}()
	h := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { <-ctx.Done(); _ = h.Close() }()
	if started != nil {
		started(s.addr.URL + "/?token=" + s.addr.Token)
	}
	if err := h.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	same := func(t string) bool { return subtle.ConstantTimeCompare([]byte(t), []byte(s.addr.Token)) == 1 }
	// The Host check stops web pages that point their own name here.
	if "http://"+r.Host != s.addr.URL {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if s.Pages != nil && r.URL.Path == "/" && same(r.URL.Query().Get("token")) {
		http.SetCookie(w, &http.Cookie{Name: cookie, Value: s.addr.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ok := same(bearer)
	if c, err := r.Cookie(cookie); !ok && err == nil {
		ok = same(c.Value) && (r.Method == http.MethodGet || r.Header.Get("X-Botless") != "")
	}
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/local/events":
		s.events(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/local/"):
		s.Handler.ServeHTTP(w, r)
	case s.Pages != nil:
		http.FileServerFS(s.Pages).ServeHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	c := make(chan [2]string, 64)
	s.mu.Lock()
	if s.subs == nil {
		s.subs = map[chan [2]string]bool{}
	}
	s.subs[c] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, c); s.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-c:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e[0], e[1])
			_ = rc.Flush()
		}
	}
}

func read(dir string) (address, error) {
	var a address
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err == nil {
		err = json.Unmarshal(b, &a)
	}
	return a, err
}

// Running returns a client of the program that is running, if there is one.
func Running(dir string) (*http.Client, string, bool) {
	a, err := read(dir)
	if err != nil {
		return nil, "", false
	}
	c := &http.Client{Transport: bearer(a.Token)}
	probe := &http.Client{Transport: bearer(a.Token), Timeout: 3 * time.Second}
	resp, err := probe.Get(a.URL + "/local/state")
	if err != nil {
		return nil, "", false
	}
	_ = resp.Body.Close()
	return c, a.URL, resp.StatusCode == http.StatusOK
}

type bearer string

func (t bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(t))
	return direct.RoundTrip(r)
}

// direct never goes through a proxy: the address is this computer.
var direct = &http.Transport{}
