//go:build unix

package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/confine"
)

// userTree makes the test directory root's and home/openbsd another's, and
// returns that home.
func userTree(t *testing.T, e *env) string {
	t.Helper()
	fakeRoot(t)
	reportOwner(t, 0, e.dir, filepath.Join(e.dir, "home"), filepath.Join(e.dir, "target"))
	if err := os.Mkdir(filepath.Join(e.dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(e.dir, "home/openbsd")
}

// A user's link in their own directory must not choose where a write_files
// entry goes.
func TestWriteFilesRefusesAUsersLink(t *testing.T) {
	e := setup(t)
	home := userTree(t, e)
	if err := os.Symlink("../../target", filepath.Join(home, "d")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/home/openbsd/d/f", "/home/openbsd/d/sub/f"} {
		cc := &config.Config{}
		cc.WriteFiles = []config.WriteFile{{Path: p, Data: []byte("x"), Perm: 0o644}}
		if err := e.a.applyConfig(context.Background(), cc); !errors.Is(err, confine.ErrSymlink) {
			t.Errorf("%s: error = %v, want a refusal of the link", p, err)
		}
	}
	es, err := os.ReadDir(filepath.Join(e.dir, "target"))
	if err != nil || len(es) != 0 {
		t.Errorf("written through the link: %v, %v", es, err)
	}
}

// A directory replaced by a link between the look at it and its opening is
// refused.
func TestWriteFilesRefusesASwappedDirectory(t *testing.T) {
	e := setup(t)
	home := userTree(t, e)
	other := filepath.Join(home, "other")
	d := filepath.Join(home, "d")
	for _, p := range []string{other, d} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	swapped := false
	beforeOpen = func(p string) {
		if swapped || p != "/home/openbsd/d" {
			return
		}
		swapped = true
		if err := os.Remove(d); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", d); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeOpen = nil })
	refused(t, e.a.writeFile("/home/openbsd/d/f", []byte("x"), 0o644), "changed while it was opened")
	absent(t, filepath.Join(other, "f"))
}

// In a user's directory, directories that are not links are walked and made;
// a link in a directory of root is followed, as before.
func TestWriteFilesStillWrites(t *testing.T) {
	e := setup(t)
	home := userTree(t, e)
	if err := os.Symlink("target", filepath.Join(e.dir, "alias")); err != nil {
		t.Fatal(err)
	}
	for p, real := range map[string]string{
		"/home/openbsd/a/b/f": filepath.Join(home, "a/b/f"),
		"/alias/f":            filepath.Join(e.dir, "target/f"),
		"/f":                  filepath.Join(e.dir, "f"),
		"/new/g":              filepath.Join(e.dir, "new/g"),
	} {
		if err := e.a.writeFile(p, []byte(p), 0o644); err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if got := read(t, real); got != p {
			t.Errorf("%s: %q", p, got)
		}
	}
	if err := e.a.writeFile("relative", nil, 0o644); err == nil {
		t.Error("a relative path was written")
	}
	writeFile(t, filepath.Join(home, "plain"), "x")
	for _, p := range []string{"/f/g/h", "/home/openbsd/plain/g/h"} {
		if err := e.a.writeFile(p, nil, 0o644); err == nil {
			t.Errorf("%s: written below a file", p)
		}
	}
}

// .ssh replaced, after the checks, by a hard link to a file of root: the file
// keeps its group.
func TestHardLinkedSSHDirIsNotGivenAway(t *testing.T) {
	e := setup(t)
	fakeRoot(t)
	victim, gid := victimAndUser(t, e)
	ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
	e.a.afterChecks = func() {
		if err := os.Remove(ssh); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(victim, ssh); err != nil {
			t.Fatal(err)
		}
	}
	err := e.a.installKeys("u", []string{key1})
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want a refusal of a file as .ssh", err)
	}
	if got := gidOf(t, victim); got == gid {
		t.Errorf("the victim was given to group %s", strconv.Itoa(got))
	}
}
