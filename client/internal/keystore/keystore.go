// Package keystore keeps secrets (OAuth tokens, the spool encryption key) in
// the OS credential store: Keychain on macOS, Credential Manager on Windows,
// Secret Service on Linux.
package keystore

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/zalando/go-keyring"
)

// ErrNotFound is returned when no secret is stored under a key.
var ErrNotFound = errors.New("keystore: not found")

// Store reads and writes secrets.
type Store interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
}

const service = "botless-assistant"

// OS stores secrets in the operating system's credential store.
type OS struct{}

func (OS) Get(key string) (string, error) {
	v, err := keyring.Get(service, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	return v, err
}

func (OS) Set(key, value string) error { return keyring.Set(service, key, value) }

func (OS) Delete(key string) error {
	err := keyring.Delete(service, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// File stores secrets as 0600 files in a directory. It is the fallback for
// development machines without a credential store; never ship it as default.
type File struct {
	Dir string
	mu  sync.Mutex
}

func (f *File) path(key string) string { return filepath.Join(f.Dir, key+".secret") }

func (f *File) Get(key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := os.ReadFile(f.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotFound
	}
	return string(b), err
}

func (f *File) Set(key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(f.path(key), []byte(value), 0o600)
}

func (f *File) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := os.Remove(f.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Memory keeps secrets in memory, for tests.
type Memory struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *Memory) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (s *Memory) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]string{}
	}
	s.m[key] = value
	return nil
}

func (s *Memory) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}

// Usable reports whether the OS store works on this machine (on Linux it
// needs a running Secret Service).
func Usable() bool {
	const probe = "probe"
	if err := (OS{}).Set(probe, "1"); err != nil {
		return false
	}
	_ = (OS{}).Delete(probe)
	return true
}
