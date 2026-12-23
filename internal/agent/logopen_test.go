package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}
}

// A symbolic link in place of the log is refused, and what it points to is not
// written, whether the target exists or not.
func TestOpenLogRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"live": victim, "dangling": filepath.Join(dir, "absent")} {
		link := filepath.Join(dir, name+".log")
		symlinkOrSkip(t, target, link)
		f, err := openLog(link)
		if err == nil {
			f.Close()
			t.Fatalf("%s: symbolic link was opened", name)
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim changed: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "absent")); err == nil {
		t.Fatal("the dangling target was created")
	}
}

// Anything that is not a regular file is refused.
func TestOpenLogRefusesDirectory(t *testing.T) {
	d := filepath.Join(t.TempDir(), "x.log")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := openLog(d)
	if err == nil {
		f.Close()
		t.Fatal("a directory was opened as a log")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("error does not name the cause: %v", err)
	}
}

// A new file is created, and one that exists is appended to, not truncated.
func TestOpenLogCreatesAndAppends(t *testing.T) {
	p := filepath.Join(t.TempDir(), "p.log")
	for _, s := range []string{"one\n", "two\n"} {
		f, err := openLog(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if b, _ := os.ReadFile(p); string(b) != "one\ntwo\n" {
		t.Fatalf("got %q", b)
	}
}

// A file at or under the bound is not rotated; one above it moves to .0,
// replacing the previous .0, and a fresh file is opened.
func TestOpenLogRotates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "p.log")
	if err := os.WriteFile(p, make([]byte, maxLogSize), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openLog(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := os.Stat(p + ".0"); err == nil {
		t.Fatal("a file at the bound was rotated")
	}

	if err := os.WriteFile(p, append(make([]byte, maxLogSize), 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".0", []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = openLog(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fi, err := os.Stat(p); err != nil || fi.Size() != 0 {
		t.Fatalf("fresh log: %v, %v", fi, err)
	}
	if fi, err := os.Stat(p + ".0"); err != nil || fi.Size() != maxLogSize+1 {
		t.Fatalf("rotated log: %v, %v", fi, err)
	}
}

// A pre-existing file with a loose mode gets 0600.
func TestOpenLogForcesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes")
	}
	p := filepath.Join(t.TempDir(), "p.log")
	if err := os.WriteFile(p, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	f, err := openLog(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}
