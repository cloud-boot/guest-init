//go:build unix

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/cloud-boot/guest-init/internal/confine"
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

// walk calls openDir on a root whose directory only root can change, so that
// links are followed, and returns its error.
func walk(t *testing.T, e *env, dir string) error {
	t.Helper()
	reportOwner(t, 0, e.dir)
	return noPanic(t, func() error {
		d, err := e.a.openDir(dir, false)
		if err == nil {
			d.Close()
		}
		return err
	})
}

func TestOpenDirOnAClosedRoot(t *testing.T) {
	e := setup(t)
	e.a.Root.Close()
	if err := walk(t, e, "/home"); err == nil {
		t.Error("no error from a closed root")
	}
}

func TestOpenDirRefusesALinkAboveTheRoot(t *testing.T) {
	e := setup(t)
	if err := os.Symlink("..", filepath.Join(e.dir, "up")); err != nil {
		t.Fatal(err)
	}
	if err := walk(t, e, "/up"); !errors.Is(err, confine.ErrSymlink) {
		t.Errorf("error = %v, want a refused link", err)
	}
}

// One link more than maxLinks is refused even where the chain does end. It is
// asked before any loop, which without the bound would never come back.
func TestOpenDirBoundsAChainOfLinks(t *testing.T) {
	e := setup(t)
	to := "home"
	for i := range maxLinks + 1 {
		name := "l" + strconv.Itoa(i)
		if err := os.Symlink(to, filepath.Join(e.dir, name)); err != nil {
			t.Fatal(err)
		}
		to = name
	}
	if err := walk(t, e, "/"+to); !errors.Is(err, confine.ErrSymlink) {
		t.Errorf("error = %v, want a refused link", err)
	}
}

// A link that cannot be read is not skipped over.
func TestOpenDirWhenALinkCannotBeRead(t *testing.T) {
	e := setup(t)
	if err := os.Symlink("home", filepath.Join(e.dir, "to")); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("unreadable link")
	old := readLink
	readLink = func(*confine.Root, string) (string, error) { return "", cause }
	t.Cleanup(func() { readLink = old })
	if err := walk(t, e, "/to"); !errors.Is(err, cause) {
		t.Errorf("error = %v, want %v", err, cause)
	}
}

func TestOpenDirNameTooLong(t *testing.T) {
	e := setup(t)
	if err := walk(t, e, "/"+strings.Repeat("n", 4096)); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("error = %v, want name too long", err)
	}
}

func TestOwnershipOfADirectoryThatIsClosed(t *testing.T) {
	e := setup(t)
	e.a.Root.Close()
	for name, f := range map[string]func() error{
		"onlyRootWrites": func() error { return onlyRootWrites(e.a.Root, "/") },
		"ownedBy":        func() error { return ownedBy(e.a.Root, "/", 0) },
	} {
		if err := noPanic(t, f); err == nil {
			t.Errorf("%s: no error from a closed directory", name)
		}
	}
}

// The .ssh directory of root that root already owns is accepted as it is: its
// group is not changed, even when it is empty.
func TestAdoptSSHDirLeavesTheDirectoryOfRootAsItIs(t *testing.T) {
	e := setup(t)
	dir := filepath.Join(e.dir, "ssh")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	group := func() uint32 {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Gid
	}
	before := group()
	r, err := e.a.Root.Sub("/ssh")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	reportOwner(t, 0, dir)
	if err := adoptSSHDir(r, "/ssh", 0, int(before)+1); err != nil {
		t.Errorf("error = %v", err)
	}
	if got := group(); got != before {
		t.Errorf("group = %d, want %d", got, before)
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

func TestFileOwnerWithoutAStat(t *testing.T) {
	fi, err := fstest.MapFS{"f": {}}.Stat("f")
	if err != nil {
		t.Fatal(err)
	}
	if err := noPanic(t, func() error {
		if uid, ok := fileOwner(fi); ok {
			return fmt.Errorf("uid %d read from no stat", uid)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}
