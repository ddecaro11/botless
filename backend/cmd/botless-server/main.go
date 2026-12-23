// Command botless-server runs the Botless backend: API, web app and workers.
// Configuration comes from environment variables, listed in README.md.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ddecaro11/botless/backend/internal/mail"
	"github.com/ddecaro11/botless/backend/internal/models"
	"github.com/ddecaro11/botless/backend/internal/pipeline"
	"github.com/ddecaro11/botless/backend/internal/server"
	"github.com/ddecaro11/botless/backend/internal/store"
	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/speech"
	"github.com/ddecaro11/botless/core/stt"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(); err != nil {
		slog.Error("botless-server", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dev := os.Getenv("BOTLESS_DEV") == "1"
	listen := env("BOTLESS_LISTEN", "127.0.0.1:8787")
	public := strings.TrimRight(env("BOTLESS_PUBLIC_URL", "http://"+listen), "/")
	if !dev && !strings.HasPrefix(public, "https://") {
		return errors.New("BOTLESS_PUBLIC_URL deve essere https (oppure BOTLESS_DEV=1 per lo sviluppo)")
	}
	data := env("BOTLESS_DATA_DIR", "data")
	key, err := masterKey(dev, data)
	if err != nil {
		return err
	}
	var blobs store.Blobs = store.Dir(filepath.Join(data, "blobs"))
	if b := os.Getenv("S3_BUCKET"); b != "" {
		if blobs, err = store.NewS3(ctx, b, env("S3_REGION", "eu-central-1"), os.Getenv("S3_ENDPOINT")); err != nil {
			return err
		}
	}
	db, err := store.Open(ctx, env("DATABASE_URL", "postgres://localhost/botless"), key, blobs)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer db.Close()

	pipe := &pipeline.Pipeline{DB: db}
	if dir := os.Getenv("BOTLESS_MODELS_DIR"); dir != "" {
		e, err := speech.New(speech.FromDir(dir))
		if err != nil {
			return err
		}
		defer e.Close()
		pipe.STT, pipe.Diarizer, pipe.Voice = e, e, e
	}
	if u := os.Getenv("STT_BASE_URL"); u != "" {
		pipe.STT = &stt.HTTP{BaseURL: u, APIKey: os.Getenv("STT_API_KEY"), Model: env("STT_MODEL", "whisper-1")}
	}
	if pipe.STT == nil {
		return errors.New("nessun motore di trascrizione: imposta BOTLESS_MODELS_DIR oppure STT_BASE_URL")
	}
	if m := os.Getenv("EMBEDDINGS_MODEL"); m != "" {
		pipe.Embeddings = &llm.OpenAI{BaseURL: env("EMBEDDINGS_BASE_URL", "https://api.openai.com/v1"), APIKey: os.Getenv("EMBEDDINGS_API_KEY"), Model: m}
	}
	cfg := models.FromEnv()
	def, err := models.Build(ctx, cfg)
	if err != nil {
		return err
	}
	if def == nil {
		slog.Warn("nessun modello linguistico configurato (LLM_PROVIDER): i riassunti saranno estratti dalle frasi della trascrizione")
	}

	var m mail.Sender = mail.Log{}
	if a := os.Getenv("SMTP_ADDR"); a != "" {
		m = mail.SMTP{Addr: a, User: os.Getenv("SMTP_USER"), Password: os.Getenv("SMTP_PASSWORD"), From: env("SMTP_FROM", "botless@localhost")}
	} else if !dev {
		return errors.New("SMTP_ADDR è obbligatorio: serve per i codici di accesso")
	}
	sc := server.Config{PublicURL: public, Dev: dev, DevLogin: os.Getenv("BOTLESS_DEV_LOGIN"), SelfHosted: os.Getenv("BOTLESS_SELF_HOSTED") == "1",
		ClientVersion: os.Getenv("BOTLESS_CLIENT_VERSION"), ClientURL: os.Getenv("BOTLESS_CLIENT_URL")}
	if sc.SelfHosted {
		sc.Plans = map[string]server.Plan{} // no limits
	}
	if id := os.Getenv("GOOGLE_CLIENT_ID"); id != "" {
		sc.Providers = append(sc.Providers, server.Google(id, os.Getenv("GOOGLE_CLIENT_SECRET")))
	}
	if id := os.Getenv("MICROSOFT_CLIENT_ID"); id != "" {
		sc.Providers = append(sc.Providers, server.Microsoft(id, os.Getenv("MICROSOFT_CLIENT_SECRET")))
	}
	sc.Apps = map[string]server.App{}
	for _, id := range []string{"google", "microsoft", "hubspot", "salesforce", "notion", "slack", "jira", "linear", "asana", "github"} {
		if c := os.Getenv(strings.ToUpper(id) + "_CLIENT_ID"); c != "" {
			sc.Apps[id] = server.App{ID: c, Secret: os.Getenv(strings.ToUpper(id) + "_CLIENT_SECRET")}
		}
	}
	srv := server.New(sc, db, pipe, m)
	srv.DefaultLLM = def

	heavy, _ := strconv.Atoi(env("BOTLESS_WORKERS", "2"))
	workers := make(chan struct{})
	go func() { pipe.Run(ctx, heavy, 4); close(workers) }()
	go srv.Listen(ctx)

	h := &http.Server{Addr: listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Shutdown(c)
		_ = h.Close() // event streams do not end by themselves
	}()
	slog.Info("in ascolto", "addr", listen, "url", public, "stt", pipe.STT.Name(), "llm", cfg.Provider)
	if err := h.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-workers
	return nil
}

// masterKey encrypts audio and third-party credentials. In development it is
// created on first use; in production it must be given and kept safe.
func masterKey(dev bool, data string) ([]byte, error) {
	v := os.Getenv("BOTLESS_MASTER_KEY")
	file := filepath.Join(data, "dev-master.key")
	if v == "" && dev {
		if b, err := os.ReadFile(file); err == nil {
			v = string(b)
		} else {
			v = strings.TrimPrefix(store.NewSecret(""), "_")
			if err := os.MkdirAll(data, 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(file, []byte(v), 0o600); err != nil {
				return nil, err
			}
		}
	}
	v = strings.NewReplacer("+", "-", "/", "_", "=", "").Replace(strings.TrimSpace(v))
	k, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(k) != 32 {
		return nil, errors.New("BOTLESS_MASTER_KEY deve contenere 32 byte in base64 (openssl rand -base64 32)")
	}
	return k, nil
}
