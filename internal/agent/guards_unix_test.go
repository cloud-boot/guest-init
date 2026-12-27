//go:build unix

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// noPanic runs f and fails the test, by name, if it panics instead of
// returning its error.
func noPanic(t *testing.T, f func() error) error {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("panicked instead of returning an error: %v", p)
		}
	}()
	return f()
}

// denied takes every permission in mask away from dir for the test.
func denied(t *testing.T, dir string, mask os.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not held back by permissions")
	}
	if err := os.Chmod(dir, mask); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

func TestCreateHomeBelowADirectoryOfAnother(t *testing.T) {
	e := setup(t)
	reportOwner(t, 12345, e.dir)
	err := noPanic(t, func() error { return e.a.createHome("/home/new", os.Getuid(), os.Getgid()) })
	refused(t, err, "owned by uid")
	absent(t, filepath.Join(e.dir, "home/new"))
}

// The home cannot be made: the caller learns why, not that it is missing.
func TestCreateHomeSaysWhyItCouldNotBeMade(t *testing.T) {
	e := setup(t)
	parent := filepath.Join(e.dir, "home")
	reportOwner(t, 0, e.dir, parent)
	denied(t, parent, 0o555)
	err := noPanic(t, func() error { return e.a.createHome("/home/new", os.Getuid(), os.Getgid()) })
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error = %v, want permission denied", err)
	}
}

func TestCreateHomeThatCannotBeOpened(t *testing.T) {
	e := setup(t)
	parent := filepath.Join(e.dir, "home")
	reportOwner(t, 0, e.dir, parent)
	home := filepath.Join(parent, "new")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	denied(t, home, 0)
	err := noPanic(t, func() error { return e.a.createHome("/home/new", os.Getuid(), os.Getgid()) })
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error = %v, want permission denied", err)
	}
}

// .ssh goes away between the checks and its opening.
func TestKeysWhenSSHDirVanishes(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
	e.a.afterChecks = func() {
		if err := os.Remove(ssh); err != nil {
			t.Fatal(err)
		}
	}
	err := noPanic(t, func() error { return e.a.installKeys("openbsd", []string{key1}) })
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want not exist", err)
	}
	absent(t, ssh)
}

func TestWriteFileAsRootBelowAFile(t *testing.T) {
	e := setup(t)
	fakeRoot(t)
	f := filepath.Join(e.dir, "f")
	writeFile(t, f, "kept")
	if err := noPanic(t, func() error { return e.a.writeFile("/f/x", []byte("new"), 0o600) }); err == nil {
		t.Error("no error for a path below a file")
	}
	if got := read(t, f); got != "kept" {
		t.Errorf("the file now holds %q", got)
	}
}

// Without root, write_files follows a link between directories of the root as
// any program of this user would: the walk that refuses it is root's alone.
func TestWriteFileWithoutRootFollowsALink(t *testing.T) {
	e := setup(t)
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })
	reportOwner(t, 1000, e.dir)
	if err := os.Mkdir(filepath.Join(e.dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(e.dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := e.a.writeFile("/link/x", []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(e.dir, "real/x")); got != "new" {
		t.Errorf("real/x holds %q", got)
	}
}
