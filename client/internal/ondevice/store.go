package ondevice

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Store keeps the installed models, one folder each.
type Store struct {
	Dir  string
	HTTP *http.Client

	mu       sync.Mutex
	verified map[string]bool
}

const manifestName = "botless.json"

// manifest lists what an installation contains.
type manifest struct {
	Source []string          `json:"source"` // hashes from the catalogue
	Files  map[string]string `json:"files"`  // path → sha256
}

func (s *Store) path(id string) string { return filepath.Join(s.Dir, id) }

func (s *Store) manifest(id string) (*manifest, error) {
	b, err := os.ReadFile(filepath.Join(s.path(id), manifestName))
	if err != nil {
		return nil, err
	}
	var m manifest
	return &m, json.Unmarshal(b, &m)
}

func sources(m Model) (out []string) {
	for _, f := range m.Files {
		out = append(out, f.SHA256)
	}
	return out
}

// Installed says whether this exact version of the model is here.
func (s *Store) Installed(m Model) bool {
	have, err := s.manifest(m.ID)
	return err == nil && strings.Join(have.Source, " ") == strings.Join(sources(m), " ")
}

// Open checks that no file changed since the installation and returns the
// folder. The check runs once per launch.
func (s *Store) Open(m Model) (string, error) {
	if !s.Installed(m) {
		return "", fmt.Errorf("ondevice: %s is not installed", m.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verified[m.ID] {
		return s.path(m.ID), nil
	}
	have, err := s.manifest(m.ID)
	if err != nil {
		return "", err
	}
	for name, want := range have.Files {
		if got, err := hashFile(filepath.Join(s.path(m.ID), filepath.FromSlash(name))); err != nil || got != want {
			return "", fmt.Errorf("ondevice: %s is damaged: install it again", m.Name)
		}
	}
	if s.verified == nil {
		s.verified = map[string]bool{}
	}
	s.verified[m.ID] = true
	return s.path(m.ID), nil
}

// Remove deletes a model.
func (s *Store) Remove(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		return errors.New("ondevice: bad model id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.verified, id)
	return os.RemoveAll(s.path(id))
}

// Install downloads, checks and unpacks a model. An interrupted download
// continues from where it was.
func (s *Store) Install(ctx context.Context, m Model, progress func(done, total int64)) error {
	if s.Installed(m) {
		return nil
	}
	parts := filepath.Join(s.Dir, ".parts")
	if err := os.MkdirAll(parts, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(s.Dir, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	total, before := m.Size(), int64(0)
	for _, f := range m.Files {
		part := filepath.Join(parts, f.SHA256)
		if err := s.download(ctx, f, part, func(n int64) {
			if progress != nil {
				progress(before+n, total)
			}
		}); err != nil {
			return err
		}
		to := filepath.Join(tmp, filepath.FromSlash(f.To))
		if f.Unpack == "" {
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return err
			}
			if err := os.Rename(part, to); err != nil {
				return err
			}
		} else {
			if err := unpack(part, f.Unpack, to, f.Keep); err != nil {
				return fmt.Errorf("ondevice: unpack %s: %w", path.Base(f.URL), err)
			}
			_ = os.Remove(part)
		}
		before += f.Size
	}
	man := manifest{Source: sources(m), Files: map[string]string{}}
	err = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(tmp, p)
		man.Files[filepath.ToSlash(rel)], err = hashFile(p)
		return err
	})
	if err != nil {
		return err
	}
	b, _ := json.Marshal(man)
	if err := os.WriteFile(filepath.Join(tmp, manifestName), b, 0o600); err != nil {
		return err
	}
	if err := s.Remove(m.ID); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(m.ID))
}

func (s *Store) download(ctx context.Context, f File, part string, progress func(int64)) error {
	for attempt := 0; ; attempt++ {
		err := s.fetch(ctx, f, part, progress)
		if err == nil {
			got, herr := hashFile(part)
			if herr == nil && got == f.SHA256 {
				return nil
			}
			_ = os.Remove(part)
			return fmt.Errorf("ondevice: %s does not match the catalogue: discarded", path.Base(f.URL))
		}
		if ctx.Err() != nil || attempt == 4 {
			return fmt.Errorf("ondevice: download %s: %w", path.Base(f.URL), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}
}

func (s *Store) fetch(ctx context.Context, f File, part string, progress func(int64)) error {
	out, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	st, err := out.Stat()
	if err != nil {
		return err
	}
	have := st.Size()
	if have > f.Size {
		have = 0
		if err := out.Truncate(0); err != nil {
			return err
		}
	}
	if have == f.Size {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return err
	}
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}
	c := s.HTTP
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		if have > 0 { // the server starts over
			have = 0
			if err := out.Truncate(0); err != nil {
				return err
			}
		}
	case resp.StatusCode != http.StatusPartialContent:
		return errors.New(resp.Status)
	}
	last := time.Time{}
	buf := make([]byte, 256<<10)
	body := io.LimitReader(resp.Body, f.Size-have+1)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			have += int64(n)
			if time.Since(last) > 200*time.Millisecond {
				last = time.Now()
				progress(have)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	progress(have)
	if have != f.Size {
		return fmt.Errorf("got %d bytes of %d", have, f.Size)
	}
	return nil
}

func hashFile(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unpack extracts an archive without its top folder. Nothing can land outside
// of to: links may only point to a file next to them.
func unpack(archive, kind, to string, keep []string) error {
	wanted := func(name string) string {
		name = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
		if first, rest, ok := strings.Cut(name, "/"); ok && kind != "zip" {
			_ = first
			name = rest
		} else if kind != "zip" {
			return ""
		}
		if len(keep) == 0 {
			return name
		}
		for _, k := range keep {
			if ok, _ := path.Match(k, name); ok {
				return name
			}
		}
		return ""
	}
	write := func(name string, mode fs.FileMode, r io.Reader) error {
		p := filepath.Join(to, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|mode&0o100)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, r); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	if kind == "zip" {
		z, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		defer z.Close()
		for _, e := range z.File {
			name := wanted(e.Name)
			if name == "" || !e.Mode().IsRegular() {
				continue
			}
			r, err := e.Open()
			if err != nil {
				return err
			}
			err = write(name, e.Mode(), r)
			r.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader
	switch kind {
	case "tar.gz":
		if r, err = gzip.NewReader(f); err != nil {
			return err
		}
	case "tar.bz2":
		r = bzip2.NewReader(f)
	default:
		return errors.New("unknown archive " + kind)
	}
	t := tar.NewReader(r)
	links := map[string]string{}
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := wanted(h.Name)
		if name == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeReg:
			if err := write(name, h.FileInfo().Mode(), t); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if h.Linkname != path.Base(h.Linkname) || h.Linkname == ".." {
				return errors.New("unexpected link " + h.Linkname)
			}
			links[name] = h.Linkname
		}
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(to, filepath.FromSlash(name))); err != nil {
			return err
		}
	}
	return nil
}
