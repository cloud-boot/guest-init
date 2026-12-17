package confine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T) (*Root, string) {
	t.Helper()
	d := t.TempDir()
	r, err := Open(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, d
}

func TestCleanRefusals(t *testing.T) {
	for _, p := range []string{"", "etc/passwd", "/etc/../../x", "/a/../b", "/a\x00b", "../x"} {
		if _, err := Clean(p); err == nil {
			t.Errorf("Clean(%q) accepted", p)
		}
	}
	if got, err := Clean("/etc//ssh/./x"); err != nil || got != "/etc/ssh/x" {
		t.Errorf("Clean = %q, %v", got, err)
	}
}

func TestWriteReadRoundTrip(t *testing.T) {
	r, d := open(t)
	if err := r.MkdirAll("/etc/ssh", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteFile("/etc/ssh/x", []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(d, "etc/ssh/x"))
	if err != nil || (unixPerms() && st.Mode().Perm() != 0o600) { // Windows ACL step lifts the mode check
		t.Fatalf("stat %v %v", st, err)
	}
	b, err := r.ReadFile("/etc/ssh/x", 10)
	if err != nil || string(b) != "hi" {
		t.Fatalf("read %q %v", b, err)
	}
	if _, err := r.ReadFile("/etc/ssh/x", 1); !errors.Is(err, ErrTooLarge) {
		t.Errorf("cap: %v", err)
	}
}

func TestSymlinkEscapeRefused(t *testing.T) {
	r, d := open(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(d, "esc")); err != nil {
		t.Skip(err)
	}
	if err := r.WriteFile("/esc/pwned", []byte("x"), 0o644); err == nil {
		t.Error("wrote through an escaping symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Error("file landed outside the root")
	}
	if _, err := r.ReadFile("/esc/anything", 10); err == nil {
		t.Error("read through an escaping symlink")
	}
}

func TestSymlinkFinalComponentRefused(t *testing.T) {
	r, d := open(t)
	if err := os.WriteFile(filepath.Join(d, "target"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(d, "link")); err != nil {
		t.Skip(err)
	}
	if err := r.WriteFile("/link", []byte("new"), 0o644); !errors.Is(err, ErrSymlink) {
		t.Errorf("err = %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(d, "target"))
	if string(b) != "orig" {
		t.Errorf("target modified: %q", b)
	}
}

func TestWriteReplacesAtomically(t *testing.T) {
	r, _ := open(t)
	for _, c := range []string{strings.Repeat("a", 100), "b"} {
		if err := r.WriteFile("/f", []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := r.ReadFile("/f", 1000)
	if string(b) != "b" {
		t.Errorf("got %q", b)
	}
	es, _ := r.ReadDir("/")
	if len(es) != 1 {
		t.Errorf("leftover temp files: %v", es)
	}
}
