// Package store holds what every part of the backend shares: the database, the
// encrypted blobs, identifiers and secrets.
package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store gives access to the data.
type Store struct {
	*pgxpool.Pool
	Blobs Blobs
	aead  cipher.AEAD
}

// Open connects, applies pending migrations and prepares encryption. key is
// the 32-byte master key.
func Open(ctx context.Context, url string, key []byte, blobs Blobs) (*Store, error) {
	block, err := aes.NewCipher(key)
	if err != nil || len(key) != 32 {
		return nil, errors.New("store: the master key must be 32 bytes")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	s := &Store{Pool: pool, aead: aead}
	s.Blobs = &sealed{s: s, b: blobs}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// One instance at a time migrates.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(727101)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS migrations (name text PRIMARY KEY, at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		files, err := fs.Glob(migrations, "migrations/*.sql")
		if err != nil {
			return err
		}
		sort.Strings(files)
		for _, f := range files {
			tag, err := tx.Exec(ctx, `INSERT INTO migrations (name) VALUES ($1) ON CONFLICT DO NOTHING`, f)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, _ := migrations.ReadFile(f)
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", f, err)
			}
		}
		return nil
	})
}

// NewID returns an unguessable identifier with a readable prefix.
func NewID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// NewSecret returns a token with 256 bits of entropy.
func NewSecret(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(b)
}

// Hash of a token, the only form in which tokens are stored.
func Hash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Seal encrypts b. The label ties the ciphertext to its place, so that it
// cannot be moved to another record.
func (s *Store) Seal(b []byte, label string) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, b, []byte(label))
}

// Unseal reverses Seal.
func (s *Store) Unseal(b []byte, label string) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(b) < n {
		return nil, errors.New("store: ciphertext too short")
	}
	return s.aead.Open(nil, b[:n], b[n:], []byte(label))
}

// Enqueue asks for a job. Asking again while it waits does nothing; asking
// while it runs makes it run once more.
func (s *Store) Enqueue(ctx context.Context, q Execer, kind, key string, delay time.Duration) error {
	_, err := q.Exec(ctx, `INSERT INTO jobs (kind, key, run_at) VALUES ($1, $2, now() + $3::interval)
		ON CONFLICT (kind, key) DO UPDATE SET again = coalesce(jobs.locked_until > now(), false),
		run_at = CASE WHEN jobs.locked_until > now() THEN jobs.run_at ELSE least(jobs.run_at, excluded.run_at) END`,
		kind, key, delay)
	return err
}

// Audit records who did what. It never holds content.
func (s *Store) Audit(ctx context.Context, workspace *string, user, action, target, ip string) {
	_, _ = s.Exec(ctx, `INSERT INTO audit (workspace_id, user_id, action, target, ip) VALUES ($1,$2,$3,$4,$5)`, workspace, user, action, target, ip)
}
