package ondevice

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tgz(t *testing.T, entries ...tar.Header) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, h := range entries {
		body := h.Uname
		h.Uname, h.Mode = "", 0o755
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(body))
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = w.Write([]byte(body))
		}
	}
	w.Close()
	z.Close()
	return b.Bytes()
}

func file(url string, body []byte) File {
	s := sha256.Sum256(body)
	return File{URL: url, SHA256: hex.EncodeToString(s[:]), Size: int64(len(body))}
}

func TestInstall(t *testing.T) {
	big := bytes.Repeat([]byte("model"), 200_000)
	pack := tgz(t, tar.Header{Name: "top/", Typeflag: tar.TypeDir}, tar.Header{Name: "top/run", Typeflag: tar.TypeReg, Uname: "program"}, tar.Header{Name: "top/lib.so", Typeflag: tar.TypeSymlink, Linkname: "run"})
	var cut atomic.Bool
	var ranges atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			ranges.Add(1)
		}
		if cut.CompareAndSwap(false, true) { // the connection drops half way
			w.Header().Set("Content-Length", "1000000")
			_, _ = w.Write(big[:400_000])
			return
		}
		http.ServeContent(w, r, "big", time.Time{}, bytes.NewReader(big))
	})
	mux.HandleFunc("/pack", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(pack) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f1, f2 := file(srv.URL+"/big", big), file(srv.URL+"/pack", pack)
	f1.To, f2.To, f2.Unpack = "m/model.bin", "bin", "tar.gz"
	m := Model{ID: "x", Name: "X", Files: []File{f1, f2}}
	s := &Store{Dir: t.TempDir()}
	var last int64
	if err := s.Install(context.Background(), m, func(done, _ int64) { last = done }); err != nil {
		t.Fatal(err)
	}
	if last != m.Size() || ranges.Load() != 1 {
		t.Errorf("progress %d of %d, resumed %d times", last, m.Size(), ranges.Load())
	}
	dir, err := s.Open(m)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "bin", "lib.so")); err != nil || string(b) != "program" {
		t.Errorf("link: %q %v", b, err)
	}
	if st, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil || runtime.GOOS != "windows" && st.Mode()&0o100 == 0 {
		t.Error("the program is not executable")
	}

	// A changed file is noticed at the next launch.
	if err := os.WriteFile(filepath.Join(dir, "m", "model.bin"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Store{Dir: s.Dir}).Open(m); err == nil {
		t.Error("a damaged model was opened")
	}
	// What does not match the catalogue is refused.
	bad := m
	bad.ID, bad.Files = "y", []File{f2}
	bad.Files[0].SHA256 = strings.Repeat("0", 64)
	if err := s.Install(context.Background(), bad, nil); err == nil || s.Installed(bad) {
		t.Error("a wrong download was installed")
	}
	if s.Remove("../x") == nil {
		t.Error("removed outside of the folder")
	}
}

func TestArchivesStayInTheirFolder(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "top/../../escape", Typeflag: tar.TypeReg, Uname: "x"},
		{Name: "top/link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"},
		{Name: "top/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
	} {
		root := t.TempDir()
		a := filepath.Join(root, "a.tgz")
		if err := os.WriteFile(a, tgz(t, h), 0o600); err != nil {
			t.Fatal(err)
		}
		to := filepath.Join(root, "in", "to")
		_ = unpack(a, "tar.gz", to, nil)
		_ = filepath.Walk(root, func(p string, st os.FileInfo, err error) error {
			if err == nil && !st.IsDir() && p != a && (!strings.HasPrefix(p, to) || st.Mode()&os.ModeSymlink != 0) {
				t.Errorf("%s created by %q -> %q", p, h.Name, h.Linkname)
			}
			return nil
		})
	}
}

func TestCatalogue(t *testing.T) {
	c, err := BuiltIn()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Here(KindASR)) < 2 || len(c.Here(KindSupport)) != 1 {
		t.Error("speech models missing")
	}
	for _, m := range c.Models {
		for _, f := range m.Files {
			if !strings.HasPrefix(f.URL, "https://") || len(f.SHA256) != 64 || f.Size <= 0 || f.To == "" {
				t.Errorf("%s: %+v", m.ID, f)
			}
		}
	}
	changed := bytes.Replace(catalogJSON, []byte("github.com"), []byte("example.com"), 1)
	if _, err := ParseCatalog(changed, catalogSig, catalogPub); err != ErrSignature {
		t.Error("a changed catalogue was accepted")
	}
}

func TestRecommend(t *testing.T) {
	list := []Model{{ID: "s", Kind: KindLLM, RAM: 8, Files: []File{{Size: 2 << 30}}}, {ID: "l", Kind: KindLLM, RAM: 16, Files: []File{{Size: 6 << 30}}}}
	for _, x := range []struct {
		hw   Hardware
		want string
	}{{Hardware{RAM: 16, VRAM: 10}, "l"}, {Hardware{RAM: 32}, "s"}, {Hardware{RAM: 16, VRAM: 4}, "s"}, {Hardware{RAM: 4}, ""}} {
		if m, _ := x.hw.Recommend(list); m.ID != x.want {
			t.Errorf("%+v: %q", x.hw, m.ID)
		}
	}
}
