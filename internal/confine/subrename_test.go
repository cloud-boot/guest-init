package confine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSub(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.MkdirAll(filepath.Join(dir, "h/x"), 0o755)
	os.WriteFile(filepath.Join(dir, "f"), []byte("F"), 0o644)
	s, err := r.Sub("/h")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Lstat("/x"); err != nil {
		t.Error(err)
	}
	if _, err := r.Sub("h"); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Errorf("relative path: %v", err)
	}
	if _, err := r.Sub("/f"); err == nil {
		t.Error("a file opened as a root")
	}
}

func TestRename(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.WriteFile(filepath.Join(dir, "a"), []byte("A"), 0o644)
	os.WriteFile(filepath.Join(dir, "b"), []byte("B"), 0o644)
	if err := r.Rename("/a", "/b"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "b")); string(got) != "A" {
		t.Errorf("b = %q", got)
	}
	if err := r.Rename("a", "/b"); err == nil || !strings.Contains(err.Error(), `"a" is not absolute`) {
		t.Errorf("relative source: %v", err)
	}
	if err := r.Rename("/b", "c"); err == nil || !strings.Contains(err.Error(), `"c" is not absolute`) {
		t.Errorf("relative destination: %v", err)
	}
	if err := r.Rename("/b", "/../c"); err == nil || !strings.Contains(err.Error(), "..") {
		t.Errorf(".. destination: %v", err)
	}
	if err := r.Rename("/missing", "/c"); err == nil {
		t.Error("missing source accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); err != nil {
		t.Errorf("a refused rename moved the file: %v", err)
	}
}
