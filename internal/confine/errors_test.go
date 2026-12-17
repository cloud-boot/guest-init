package confine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
}

func TestOpenMissingDir(t *testing.T) {
	r, err := Open(filepath.Join(t.TempDir(), "absent"))
	if err == nil || r != nil {
		t.Fatalf("Open on a missing dir: %v %v", r, err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
}

func TestRelRefusals(t *testing.T) {
	for _, p := range []string{"", "etc/x", "/a/../b", "/a\x00b"} {
		if n, err := rel(p); err == nil || n != "" {
			t.Errorf("rel(%q) = %q, %v", p, n, err)
		}
	}
	if n, err := rel("/"); err != nil || n != "." {
		t.Errorf("rel(/) = %q, %v", n, err)
	}
	if n, err := rel("/a//b/"); err != nil || n != "a/b" {
		t.Errorf("rel = %q, %v", n, err)
	}
}

// Every method must refuse an untrusted path before touching the filesystem.
func TestBadPathsRefusedEverywhere(t *testing.T) {
	r, d := open(t)
	if err := os.WriteFile(filepath.Join(d, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"x", "/a/../x", "/x\x00"} {
		if _, err := r.Abs(p); err == nil {
			t.Errorf("Abs(%q)", p)
		}
		if _, err := r.Lstat(p); err == nil {
			t.Errorf("Lstat(%q)", p)
		}
		if _, err := r.ReadFile(p, 10); err == nil {
			t.Errorf("ReadFile(%q)", p)
		}
		if _, err := r.ReadDir(p); err == nil {
			t.Errorf("ReadDir(%q)", p)
		}
		if err := r.MkdirAll(p, 0o755); err == nil {
			t.Errorf("MkdirAll(%q)", p)
		}
		if err := r.Remove(p); err == nil {
			t.Errorf("Remove(%q)", p)
		}
		if err := r.Chown(p, os.Getuid(), os.Getgid()); err == nil {
			t.Errorf("Chown(%q)", p)
		}
		if err := r.WriteFile(p, []byte("y"), 0o644); err == nil {
			t.Errorf("WriteFile(%q)", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(d, "x")); string(b) != "x" {
		t.Errorf("x was touched: %q", b)
	}
}

func TestAbs(t *testing.T) {
	r, d := open(t)
	got, err := r.Abs("/etc//ssh")
	if err != nil || got != d+"/etc/ssh" {
		t.Errorf("Abs = %q, %v", got, err)
	}
	// A root on "/" must not produce a doubled slash.
	top, err := Open("/")
	if err != nil {
		t.Skip(err)
	}
	defer top.Close()
	if got, err := top.Abs("/etc/x"); err != nil || got != "/etc/x" {
		t.Errorf("Abs on / = %q, %v", got, err)
	}
}

func TestReadFileOnDirectory(t *testing.T) {
	r, d := open(t)
	if err := os.Mkdir(filepath.Join(d, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if b, err := r.ReadFile("/dir", 10); err == nil || b != nil {
		t.Errorf("read a directory: %q %v", b, err)
	}
	if _, err := r.ReadFile("/absent", 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("absent: %v", err)
	}
	if _, err := r.ReadDir("/absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadDir absent: %v", err)
	}
}

func TestReadFileCapBoundary(t *testing.T) {
	r, _ := open(t)
	if err := r.WriteFile("/f", []byte("abcd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := r.ReadFile("/f", 4); err != nil || string(b) != "abcd" {
		t.Errorf("at the cap: %q %v", b, err)
	}
	if _, err := r.ReadFile("/f", 3); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over the cap: %v", err)
	}
}

func TestWriteRoot(t *testing.T) {
	r, _ := open(t)
	err := r.WriteFile("/", []byte("x"), 0o644)
	if err == nil || !strings.Contains(err.Error(), "root itself") {
		t.Errorf("err = %v", err)
	}
	err = r.WriteFile("/.", []byte("x"), 0o644)
	if err == nil || !strings.Contains(err.Error(), "root itself") {
		t.Errorf("err = %v", err)
	}
}

func TestWriteOnDirectory(t *testing.T) {
	r, d := open(t)
	if err := os.Mkdir(filepath.Join(d, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := r.WriteFile("/dir", []byte("x"), 0o644)
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("err = %v", err)
	}
	if fi, e := os.Stat(filepath.Join(d, "dir")); e != nil || !fi.IsDir() {
		t.Errorf("directory replaced: %v %v", fi, e)
	}
}

func TestWriteStatError(t *testing.T) {
	skipUnixPerms(t)
	skipIfRoot(t)
	r, d := open(t)
	ro := filepath.Join(d, "ro")
	if err := os.Mkdir(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	err := r.WriteFile("/ro/x", []byte("x"), 0o644)
	if err == nil {
		t.Fatal("write into an unreadable directory succeeded")
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "statat" || !errors.Is(err, syscall.EACCES) {
		t.Errorf("want the lstat error, got %#v", err)
	}
}

func TestWriteParentAndCreateErrors(t *testing.T) {
	skipUnixPerms(t)
	skipIfRoot(t)
	r, d := open(t)
	ro := filepath.Join(d, "ro")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	// parent cannot be created
	err := r.WriteFile("/ro/sub/x", []byte("x"), 0o644)
	if err == nil {
		t.Fatal("created a parent in a read-only directory")
	}
	if _, e := os.Stat(filepath.Join(ro, "sub")); e == nil {
		t.Error("sub exists")
	}
	// the temporary file cannot be created
	err = r.WriteFile("/ro/x", []byte("x"), 0o644)
	if err == nil {
		t.Fatal("created a file in a read-only directory")
	}
	if _, e := os.Stat(filepath.Join(ro, "x")); e == nil {
		t.Error("x exists")
	}
	es, _ := os.ReadDir(ro)
	if len(es) != 0 {
		t.Errorf("leftovers: %v", es)
	}
}

func TestWriteFailureLeavesNoTemp(t *testing.T) {
	r, d := open(t)
	// A directory squatting on the rename target is refused up front; a
	// directory squatting on the temporary name makes OpenFile fail O_EXCL
	// only if Remove cannot clear it (non-empty).
	tmp := filepath.Join(d, ".f.guest-init.tmp")
	if err := os.MkdirAll(filepath.Join(tmp, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteFile("/f", []byte("x"), 0o644); err == nil {
		t.Fatal("write succeeded over a squatted temporary name")
	}
	if _, err := os.Stat(filepath.Join(d, "f")); err == nil {
		t.Error("target created")
	}
}

func TestRemoveChownMkdir(t *testing.T) {
	r, d := open(t)
	if err := r.Remove("/absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Remove absent: %v", err)
	}
	if err := r.Chown("/absent", os.Getuid(), os.Getgid()); unixPerms() && !errors.Is(err, fs.ErrNotExist) { // Windows: see chown_windows_test.go
		t.Errorf("Chown absent: %v", err)
	}
	if err := r.MkdirAll("/a/b/c", 0o700); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(d, "a/b/c")); err != nil || !fi.IsDir() {
		t.Errorf("MkdirAll: %v %v", fi, err)
	}
	if err := r.WriteFile("/a/b/c/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Chown("/a/b/c/f", os.Getuid(), os.Getgid()); unixPerms() && err != nil {
		t.Errorf("Chown own file: %v", err)
	}
	if err := r.Remove("/a/b/c/f"); err != nil {
		t.Errorf("Remove: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(d, "a/b/c/f")); err == nil {
		t.Error("file still there")
	}
	if _, err := r.Lstat("/a/b/c"); err != nil {
		t.Errorf("Lstat: %v", err)
	}
}

// fromClean reports whether err is Clean's refusal, not a filesystem error
// that merely happens to follow it.
func fromClean(err error) bool {
	var pe *fs.PathError
	return err != nil && !errors.As(err, &pe) && strings.HasPrefix(err.Error(), "confine: ")
}

func TestBadPathErrorComesFromClean(t *testing.T) {
	r, _ := open(t)
	p := "relative"
	check := func(name string, err error) {
		t.Helper()
		if !fromClean(err) {
			t.Errorf("%s: %v (%T)", name, err, err)
		}
	}
	_, err := r.Abs(p)
	check("Abs", err)
	_, err = r.Lstat(p)
	check("Lstat", err)
	_, err = r.ReadFile(p, 1)
	check("ReadFile", err)
	_, err = r.ReadDir(p)
	check("ReadDir", err)
	check("MkdirAll", r.MkdirAll(p, 0o755))
	check("Remove", r.Remove(p))
	check("Chown", r.Chown(p, 0, 0))
	check("WriteFile", r.WriteFile(p, nil, 0o644))
}

func TestWriteErrorsAreThePermissionErrors(t *testing.T) {
	skipUnixPerms(t)
	skipIfRoot(t)
	r, d := open(t)
	ro := filepath.Join(d, "ro")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	if err := r.WriteFile("/ro/sub/x", []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
		t.Errorf("parent creation: %v", err)
	}
	if err := r.WriteFile("/ro/x", []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
		t.Errorf("temporary file creation: %v", err)
	}
}
