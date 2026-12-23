// Command botless works with the meetings from the terminal, and lets AI
// assistants read them (botless mcp). When the program is open it asks that
// one; otherwise it opens the same data by itself.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"botless/client/internal/app"
	"botless/client/internal/audio"
	"botless/client/internal/config"
	"botless/client/internal/desk"
	"botless/client/internal/keystore"
	"botless/client/internal/localapi"
	"botless/client/internal/recorder"
	"botless/client/internal/spool"

	"github.com/ddecaro11/botless/core/wav"
	"github.com/ddecaro11/botless/core/webui"
)

const usage = `Uso: botless [opzioni] <comando>

  status                    cosa sta facendo Botless
  list [-n 20]              ultime riunioni
  show ID [-transcript]     riassunto in Markdown (ID o "last")
  search PAROLE             cerca nelle riunioni
  ask DOMANDA               risponde usando le riunioni
  tasks                     cose da fare ancora aperte
  export ID FILE            salva una riunione in Markdown
  import FILE               trascrive e riassume un file audio o video
  record [-title T] [-in-person]   registra (Ctrl-C per finire)
  stop | pause | resume     comanda la registrazione in corso
  note TESTO                aggiunge una nota alla registrazione in corso
  signin | signout          account
  mcp                       server MCP su stdin/stdout, per gli assistenti AI
  ui                        apre l'interfaccia nel browser (per lo sviluppo)

Opzioni:
`

type tool struct {
	http *http.Client
	base string
	own  *desk.Desk // when the program is not open
	stop func()
}

func main() {
	dir := flag.String("dir", "", "cartella dei dati (predefinita: quella del programma)")
	verbose := flag.Bool("v", false, "mostra i messaggi interni")
	synthetic := flag.Bool("synthetic", false, "sviluppo: suoni generati invece del microfono")
	play := flag.String("play", "", "sviluppo: cartella con mic.wav e system.wav da usare come audio")
	speed := flag.Float64("speed", 1, "sviluppo: velocità dell'audio generato")
	port := flag.Int("port", 0, "porta per ui")
	pick := flag.String("pick", "", "sviluppo: file che scelgono le finestre di dialogo di ui")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage); flag.PrintDefaults() }
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		os.Exit(2)
	}
	level := slog.LevelError
	if *verbose || args[0] == "ui" {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	data := *dir
	opts := app.Options{Log: log, Dir: data}
	if data == "" {
		var err error
		if data, err = config.Dir(); err != nil {
			fatal(err)
		}
	} else {
		if err := os.MkdirAll(data, 0o700); err != nil {
			fatal(err)
		}
		opts.Store = &keystore.File{Dir: filepath.Join(data, "secrets")}
	}
	if *synthetic || *play != "" {
		opts.Clock = audio.NewScaledClock(*speed)
		opts.NewSource = func() (audio.Source, error) { return generated(opts.Clock, *play) }
	}
	t := &tool{stop: func() {}}
	if c, base, ok := localapi.Running(data); ok {
		t.http, t.base = c, base
		if args[0] == "ui" {
			fatal(errors.New("Botless è già aperto"))
		}
	} else if err := t.open(ctx, opts, *port, *pick, args[0] == "ui"); err != nil {
		fatal(err)
	}
	err := t.run(ctx, args[0], args[1:])
	t.stop()
	if err != nil {
		fatal(err)
	}
}

func generated(clock audio.Clock, dir string) (audio.Source, error) {
	src := &audio.Synthetic{Clock: clock, SystemGaps: true}
	if dir != "" {
		src.Play = map[audio.Track][]int16{}
		for _, tr := range audio.Tracks {
			b, err := os.ReadFile(filepath.Join(dir, string(tr)+".wav"))
			if err != nil {
				return nil, err
			}
			if src.Play[tr], err = wav.Decode(b); err != nil {
				return nil, err
			}
		}
	}
	return src, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "botless:", err)
	os.Exit(1)
}

// open starts the program without windows.
func (t *tool) open(ctx context.Context, opts app.Options, port int, pick string, ui bool) error {
	api := &localapi.Server{Port: port}
	sh := &shell{api: api, log: opts.Log, pick: pick}
	var d *desk.Desk
	opts.OnMeeting = func(m spool.Meeting) { d.OnMeeting(m) }
	opts.OnLevels = func(l recorder.Levels) { d.OnLevels(l) }
	opts.OnHeard = func(id string) { d.OnHeard(id) }
	core, err := app.New(opts)
	if err != nil {
		return err
	}
	d = desk.New(core, sh, opts.Log)
	t.own, api.Handler = d, d.Handler()
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	t.stop = stop
	if ui {
		api.Pages = webui.Files
		go d.Run(run)
		go func() {
			if err := api.Run(run, core.Dir, func(u string) { fmt.Println(u) }); err != nil {
				fatal(err)
			}
		}()
		return nil
	}
	// The requests go straight to the handler.
	t.base, t.http = "http://botless", &http.Client{Transport: direct{api.Handler}}
	if core.Auth.SignedIn() {
		if err := core.Refresh(ctx); err != nil {
			opts.Log.Warn("profile", "err", err)
		}
	}
	return nil
}

// direct answers requests with a handler, without a network.
type direct struct{ h http.Handler }

func (d direct) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	w := httptest.NewRecorder()
	d.h.ServeHTTP(w, r)
	return w.Result(), nil
}

func (t *tool) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, t.base+path, body)
	if err != nil {
		return err
	}
	resp, err := t.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			return errors.New(e.Error.Message)
		}
		return fmt.Errorf("errore %d", resp.StatusCode)
	}
	switch v := out.(type) {
	case nil:
		return nil
	case *string:
		*v = string(b)
		return nil
	}
	return json.Unmarshal(b, out)
}

type meetingItem struct {
	ID        string                         `json:"id"`
	Title     string                         `json:"title"`
	Status    string                         `json:"status"`
	StartedAt time.Time                      `json:"started_at"`
	Duration  int64                          `json:"duration_ms"`
	OnDevice  bool                           `json:"on_device"`
	People    []struct{ Name, Email string } `json:"participants"`
}

func (t *tool) meetings(ctx context.Context, n int) ([]meetingItem, error) {
	var out struct{ Items []meetingItem }
	err := t.call(ctx, "GET", fmt.Sprintf("/v1/meetings?limit=%d", min(max(n, 1), 100)), nil, &out)
	return out.Items[:min(len(out.Items), n)], err
}

// id accepts "last" as an id.
func (t *tool) id(ctx context.Context, s string) (string, error) {
	if s != "last" {
		return url.PathEscape(s), nil
	}
	l, err := t.meetings(ctx, 1)
	if err != nil {
		return "", err
	}
	if len(l) == 0 {
		return "", errors.New("nessuna riunione")
	}
	return l[0].ID, nil
}

func (t *tool) state(ctx context.Context) (desk.State, error) {
	var s desk.State
	err := t.call(ctx, "GET", "/local/state", nil, &s)
	return s, err
}

func (t *tool) run(ctx context.Context, cmd string, args []string) error {
	text := strings.TrimSpace(strings.Join(args, " "))
	need := func(what string) error {
		if text == "" {
			return errors.New("manca " + what)
		}
		return nil
	}
	switch cmd {
	case "ui":
		<-ctx.Done()
		return nil
	case "mcp":
		return t.mcp(ctx, os.Stdin, os.Stdout)
	case "status":
		s, err := t.state(ctx)
		if err != nil {
			return err
		}
		open := "Botless non è aperto."
		if t.own == nil {
			open = "Botless è aperto."
		}
		fmt.Println(open)
		if s.Recorder.State != recorder.StateIdle {
			fmt.Printf("Registrazione: %s, %s (%s)\n", s.Recorder.Title, (time.Duration(s.Recorder.ElapsedMs) * time.Millisecond).Round(time.Second), s.Recorder.State)
		}
		if s.User != nil {
			fmt.Println("Account:", s.User.Email)
		}
		fmt.Println("Elaborazione:", map[bool]string{true: "su questo computer", false: "nel cloud"}[s.Local])
		for _, p := range s.Pending {
			fmt.Printf("In corso: %s (%s %d%%) %s\n", p.Title, p.State, p.Percent, p.Error)
		}
		return nil
	case "list":
		f := flag.NewFlagSet("list", flag.ExitOnError)
		n := f.Int("n", 20, "quante")
		_ = f.Parse(args)
		l, err := t.meetings(ctx, *n)
		for _, m := range l {
			fmt.Printf("%s  %s  %4d min  %s\n", m.ID, m.StartedAt.Local().Format("2006-01-02 15:04"), m.Duration/60000, m.Title)
		}
		return err
	case "show", "export":
		transcript := false
		var pos []string
		for _, a := range args {
			if strings.TrimLeft(a, "-") == "transcript" {
				transcript = true
			} else {
				pos = append(pos, a)
			}
		}
		if len(pos) == 0 || cmd == "export" && len(pos) != 2 {
			return errors.New("uso: botless show ID [-transcript] | botless export ID FILE")
		}
		id, err := t.id(ctx, pos[0])
		if err != nil {
			return err
		}
		q := ""
		if transcript || cmd == "export" {
			q = "?transcript=1"
		}
		var md string
		if err := t.call(ctx, "GET", "/v1/meetings/"+id+"/markdown"+q, nil, &md); err != nil {
			return err
		}
		if cmd == "export" {
			return os.WriteFile(pos[1], []byte(md), 0o600)
		}
		fmt.Println(md)
		return nil
	case "search":
		if err := need("cosa cercare"); err != nil {
			return err
		}
		out, err := t.search(ctx, text, "", "")
		fmt.Print(out)
		return err
	case "ask":
		if err := need("la domanda"); err != nil {
			return err
		}
		return t.ask(ctx, text)
	case "tasks":
		out, err := t.tasks(ctx)
		fmt.Print(out)
		return err
	case "import":
		if err := need("il file"); err != nil {
			return err
		}
		p, err := filepath.Abs(strings.Join(args, " "))
		if err != nil {
			return err
		}
		if t.own != nil {
			go t.own.Run(ctx)
		}
		if err := t.call(ctx, "POST", "/local/import", map[string]string{"path": p}, nil); err != nil {
			return err
		}
		return t.wait(ctx)
	case "record":
		f := flag.NewFlagSet("record", flag.ExitOnError)
		title := f.String("title", "", "titolo")
		person := f.Bool("in-person", false, "di persona: solo il microfono")
		length := f.Duration("for", 0, "ferma dopo questo tempo")
		_ = f.Parse(args)
		return t.record(ctx, *title, *person, *length)
	case "stop", "pause", "resume":
		return t.call(ctx, "POST", "/local/recording/"+cmd, struct{}{}, nil)
	case "note":
		if err := need("il testo"); err != nil {
			return err
		}
		return t.call(ctx, "POST", "/local/recording/note", map[string]string{"text": text}, nil)
	case "signin", "signout":
		return t.call(ctx, "POST", "/local/"+cmd, struct{}{}, nil)
	}
	flag.Usage()
	return fmt.Errorf("comando sconosciuto: %s", cmd)
}

func (t *tool) search(ctx context.Context, q, from, to string) (string, error) {
	var out struct {
		Items []struct {
			Meeting   string    `json:"meeting_id"`
			Note      string    `json:"note_id"`
			Title     string    `json:"title"`
			StartedAt time.Time `json:"started_at"`
			StartMs   int64     `json:"start_ms"`
			Text      string    `json:"text"`
		}
	}
	if err := t.call(ctx, "GET", "/v1/search?"+url.Values{"q": {q}, "from": {from}, "to": {to}}.Encode(), nil, &out); err != nil {
		return "", err
	}
	if len(out.Items) == 0 {
		return "Nessun risultato.\n", nil
	}
	var b strings.Builder
	for _, x := range out.Items {
		where := x.Meeting
		if where == "" {
			where = x.Note
		}
		fmt.Fprintf(&b, "[%s] %s, %s, %02d:%02d\n  %s\n", where, x.Title, x.StartedAt.Local().Format("2006-01-02"), x.StartMs/60000, x.StartMs/1000%60, strings.ReplaceAll(strings.TrimSpace(x.Text), "\n", "\n  "))
	}
	return b.String(), nil
}

func (t *tool) tasks(ctx context.Context) (string, error) {
	var out struct {
		Items []struct {
			Meeting string `json:"meeting_id"`
			Title   string `json:"meeting_title"`
			Item    struct {
				Text  string
				Due   string `json:"due_date"`
				Owner *struct{ Name, Email string }
			}
		}
	}
	if err := t.call(ctx, "GET", "/v1/tasks", nil, &out); err != nil {
		return "", err
	}
	if len(out.Items) == 0 {
		return "Nessuna attività aperta.\n", nil
	}
	var b strings.Builder
	for _, x := range out.Items {
		b.WriteString("- " + x.Item.Text)
		if o := x.Item.Owner; o != nil {
			b.WriteString(" — " + strings.TrimSpace(o.Name+" "+o.Email))
		}
		if x.Item.Due != "" {
			b.WriteString(" (entro il " + x.Item.Due + ")")
		}
		fmt.Fprintf(&b, "  [%s, %s]\n", x.Title, x.Meeting)
	}
	return b.String(), nil
}

func (t *tool) ask(ctx context.Context, q string) error {
	b, _ := json.Marshal(map[string]string{"text": q})
	r, err := http.NewRequestWithContext(ctx, "POST", t.base+"/v1/chats", bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Error struct{ Message string } }
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return errors.New(e.Error.Message)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 4<<20)
	event := ""
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			event = v
		}
		v, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		switch event {
		case "text":
			var s string
			_ = json.Unmarshal([]byte(v), &s)
			fmt.Print(s)
		case "done":
			fmt.Println()
			var d struct {
				Message struct{ Actions []struct{ Title string } }
			}
			_ = json.Unmarshal([]byte(v), &d)
			for _, a := range d.Message.Actions {
				fmt.Println("Da approvare nell'app:", a.Title)
			}
		case "error":
			var e struct{ Message string }
			_ = json.Unmarshal([]byte(v), &e)
			return errors.New(e.Message)
		}
	}
	return sc.Err()
}

func (t *tool) record(ctx context.Context, title string, person bool, length time.Duration) error {
	in := desk.Start{Title: title}
	if person {
		in.Platform = "in_person"
	}
	s, err := t.state(ctx)
	if err != nil {
		return err
	}
	if s.Policy.RequireNotice {
		fmt.Fprint(os.Stderr, "La tua azienda chiede di avvisare i partecipanti. Li hai avvisati? (s/N) ")
		a, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if in.Notified = strings.HasPrefix(strings.ToLower(strings.TrimSpace(a)), "s"); !in.Notified {
			return errors.New("registrazione non avviata")
		}
	}
	run := context.WithoutCancel(ctx)
	if t.own != nil {
		go t.own.Run(run)
	}
	if err := t.call(ctx, "POST", "/local/recording", in, nil); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Registrazione avviata. Ctrl-C per finire.")
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for done := false; !done; {
		select {
		case <-ctx.Done():
			done = true
		case <-tick.C:
			if s, err := t.state(run); err == nil {
				fmt.Fprintf(os.Stderr, "\r%s ", (time.Duration(s.Recorder.ElapsedMs) * time.Millisecond).Round(time.Second))
				done = s.Recorder.State == recorder.StateIdle || length > 0 && s.Recorder.ElapsedMs >= length.Milliseconds()
			}
		}
	}
	fmt.Fprintln(os.Stderr)
	if s, err := t.state(run); err == nil && s.Recorder.State != recorder.StateIdle {
		if err := t.call(run, "POST", "/local/recording/stop", struct{}{}, nil); err != nil {
			return err
		}
	}
	// A second Ctrl-C leaves; the work goes on when the program opens again.
	again, cancel := signal.NotifyContext(run, os.Interrupt)
	defer cancel()
	return t.wait(again)
}

// wait shows the progress until nothing is left to process.
func (t *tool) wait(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return errors.New("interrotto: riprenderà alla prossima apertura")
		case <-time.After(400 * time.Millisecond):
		}
		s, err := t.state(ctx)
		if err != nil {
			return err
		}
		left := false
		for _, p := range s.Pending {
			if p.Error != "" && p.State == string(spool.StateFailed) {
				return errors.New(p.Error)
			}
			left = true
			fmt.Fprintf(os.Stderr, "\r%s: %d%% ", p.Title, p.Percent)
		}
		if !left {
			break
		}
	}
	fmt.Fprintln(os.Stderr)
	l, err := t.meetings(ctx, 1)
	if err != nil || len(l) == 0 {
		return err
	}
	if l[0].Status != "ready" {
		fmt.Println("In elaborazione sul server:", l[0].ID)
		return nil
	}
	return t.run(ctx, "show", []string{l[0].ID})
}

// shell without windows.
type shell struct {
	api  *localapi.Server
	log  *slog.Logger
	pick string
}

func (s *shell) Emit(event string, data any) { s.api.Emit(event, data) }
func (s *shell) Notify(n desk.Notification)  { s.log.Info("notifica", "title", n.Title, "body", n.Body) }
func (s *shell) OpenURL(u string) error {
	fmt.Fprintln(os.Stderr, "Apri nel browser:", u)
	name, args := "xdg-open", []string{u}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", u}
	}
	_ = exec.Command(name, args...).Start()
	return nil
}
func (s *shell) Copy(text string) bool {
	s.log.Info("appunti", "text", text)
	return true
}
func (s *shell) PickFile(string, []string) (string, error) { return s.pick, nil }
func (s *shell) PickFolder(string) (string, error)         { return s.pick, nil }
func (s *shell) Show()                                     {}
func (s *shell) SetAutoStart(bool) error                   { return errors.ErrUnsupported }
func (s *shell) BindKey(_ string, f func()) error {
	if f == nil {
		return nil
	}
	return errors.ErrUnsupported
}
