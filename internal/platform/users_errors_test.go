//go:build unix

package platform

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

var errInjected = errors.New("injected")

// failFiles fails one operation on one path, after letting `after` calls
// through. Lstat still returns what the file system said, so only the error
// tells the caller that it must not go on.
type failFiles struct {
	Files
	op, path string
	after    int
}

func (f *failFiles) fail(op, p string) bool {
	if op != f.op || p != f.path {
		return false
	}
	f.after--
	return f.after < 0
}

func (f *failFiles) ReadFile(p string, n int64) ([]byte, error) {
	if f.fail("read", p) {
		return nil, errInjected
	}
	return f.Files.ReadFile(p, n)
}

func (f *failFiles) Lstat(p string) (fs.FileInfo, error) {
	fi, err := f.Files.Lstat(p)
	if f.fail("lstat", p) {
		return fi, errInjected
	}
	return fi, err
}

func (f *failFiles) WriteFile(p string, b []byte, m fs.FileMode) error {
	if f.fail("write", p) {
		return errInjected
	}
	return f.Files.WriteFile(p, b, m)
}

func (f *failFiles) Chown(p string, uid, gid int) error {
	if f.fail("chown", p) {
		return errInjected
	}
	return f.Files.Chown(p, uid, gid)
}

func (f *failFiles) Abs(p string) (string, error) {
	if f.fail("abs", p) {
		return "", errInjected
	}
	return f.Files.Abs(p)
}

func TestEnsureFileErrors(t *testing.T) {
	for name, c := range map[string]struct {
		op, path string
		after    int
		ran      int
	}{
		"shells unreadable":    {"read", "/etc/shells", 0, 0},
		"shell not looked at":  {"lstat", "/bin/sh", 0, 0},
		"passwd after useradd": {"read", "/etc/passwd", 1, 1},
		"group after useradd":  {"read", "/etc/group", 1, 1},
	} {
		f := newHost(t)
		f.Root = &failFiles{Files: f.Root, op: c.op, path: c.path, after: c.after}
		err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "new", Shell: "/bin/sh"})
		if !errors.Is(err, errInjected) || len(f.calls) != c.ran {
			t.Errorf("%s: err = %v, calls = %q", name, err, f.calls)
		}
	}
}

func TestDoasFileErrors(t *testing.T) {
	for name, c := range map[string]struct {
		op, path string
		exists   bool
		root     bool
	}{
		"lstat": {op: "lstat", path: doasConf, exists: true},
		"read":  {op: "read", path: doasConf, exists: true},
		"write": {op: "write", path: doasNew, exists: true},
		"abs":   {op: "abs", path: doasNew, exists: true},
		"chown": {op: "chown", path: doasNew, root: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHost(t)
			want := "<absent>"
			if c.exists {
				f.put("etc/doas.conf", own)
				want = own
			}
			if c.root {
				asUID(t, 0)
			}
			f.Root = &failFiles{Files: f.Root, op: c.op, path: c.path}
			err := OpenBSDUsers().Doas(context.Background(), f.Host, []string{"alice"})
			if !errors.Is(err, errInjected) || len(f.calls) != 0 {
				t.Errorf("err = %v, calls = %q", err, f.calls)
			}
			if got := f.get("etc/doas.conf"); got != want {
				t.Errorf("conf = %q, want %q", got, want)
			}
		})
	}
}

// asUID makes the operations believe they run as uid.
func asUID(t *testing.T, uid int) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return uid }
	t.Cleanup(func() { geteuid = old })
}

// A doas.conf that belongs to someone else is not taken over.
func TestDoasForeignOwner(t *testing.T) {
	asUID(t, os.Geteuid()+1)
	f := newHost(t)
	f.put("etc/doas.conf", own)
	err := OpenBSDUsers().Doas(context.Background(), f.Host, []string{"alice"})
	if err == nil || !strings.Contains(err.Error(), "is owned by uid") || f.get("etc/doas.conf") != own || len(f.calls) != 0 {
		t.Errorf("err = %v, calls = %q", err, f.calls)
	}
}

// noStat is a FileInfo that carries no owner.
type noStat struct{}

func (noStat) Name() string       { return "x" }
func (noStat) Size() int64        { return 0 }
func (noStat) Mode() fs.FileMode  { return 0o600 }
func (noStat) ModTime() time.Time { return time.Time{} }
func (noStat) IsDir() bool        { return false }
func (noStat) Sys() any           { return nil }

func TestVetOwnerWithoutOwner(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("vetOwner went on without an owner: %v", r)
		}
	}()
	if err := vetOwner(noStat{}, "/x"); err == nil || !strings.Contains(err.Error(), "cannot read its owner") {
		t.Errorf("err = %v", err)
	}
}
