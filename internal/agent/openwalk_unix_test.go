//go:build unix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cloud-boot/guest-init/internal/confine"
)

// links makes, under the root, each name a link to its target.
func links(t *testing.T, e *env, nameTarget ...string) {
	t.Helper()
	for i := 0; i < len(nameTarget); i += 2 {
		if err := os.Symlink(nameTarget[i+1], filepath.Join(e.dir, nameTarget[i])); err != nil {
			t.Fatal(err)
		}
	}
}

func mkdirs(t *testing.T, e *env, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(e.dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// Root's link leads into a user's directory, where the user put a link of their
// own: the second one must not choose where root writes or makes a home.
func TestUsersLinkBehindARootLink(t *testing.T) {
	e := setup(t)
	userTree(t, e)
	mkdirs(t, e, "srv")
	reportOwner(t, 0, filepath.Join(e.dir, "srv"), filepath.Join(e.dir, "etc"))
	links(t, e, "srv/www", "../home/openbsd/www", "home/openbsd/www", "../../etc")
	if err := e.a.writeFile("/srv/www/evil", []byte("x"), 0o644); !errors.Is(err, confine.ErrSymlink) {
		t.Errorf("write: error = %v, want a refusal of the link", err)
	}
	absent(t, filepath.Join(e.dir, "etc/evil"))
	if err := e.a.createHome("/srv/www/h", os.Getuid(), os.Getgid()); err == nil {
		t.Error("a home was made behind a user's link")
	}
	absent(t, filepath.Join(e.dir, "etc/h"))
}

// Root's own links are followed, as the system would: relative (/home), with
// ".." (/var/run), absolute, chained.
func TestRootLinksStillFollowed(t *testing.T) {
	e := setup(t)
	userTree(t, e)
	mkdirs(t, e, "run", "var", "usr/home")
	for _, d := range []string{"run", "var", "usr", "usr/home"} {
		reportOwner(t, 0, filepath.Join(e.dir, d))
	}
	links(t, e, "var/run", "../run", "var/abs", e.dir+"/run", "var/chain", "abs", "homes", "usr/home", "dot", "./var/.//run", "var/top", e.dir+"/target", "slash", e.dir)
	if err := e.a.writeFile("/slash/s", nil, 0o644); err != nil {
		t.Error(err)
	}
	// An absolute target starts at the root, not beside the link.
	if err := e.a.writeFile("/var/top/t", []byte("t"), 0o644); err != nil {
		t.Error(err)
	} else if got := read(t, filepath.Join(e.dir, "target/t")); got != "t" {
		t.Errorf("/var/top/t: %q", got)
	}
	for _, p := range []string{"/var/run/a", "/var/abs/b", "/var/chain/c", "/dot/d"} {
		if err := e.a.writeFile(p, []byte(p), 0o644); err != nil {
			t.Errorf("%s: %v", p, err)
		} else if got := read(t, filepath.Join(e.dir, "run", filepath.Base(p))); got != p {
			t.Errorf("%s: %q", p, got)
		}
	}
	if err := e.a.writeFile("/var/abs/sub/e", nil, 0o644); err != nil {
		t.Error(err)
	}
	if err := e.a.createHome("/homes/u", os.Getuid(), os.Getgid()); err != nil {
		t.Errorf("home behind root's link: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(e.dir, "usr/home/u")); err != nil || !fi.IsDir() {
		t.Errorf("no home: %v", err)
	}
}

// A loop, and a target outside the root, climbing or absolute, are refused.
func TestRootLinksBounded(t *testing.T) {
	e := setup(t)
	userTree(t, e)
	// "beside" only shares the first letters of the root's path.
	links(t, e, "loop", "loop", "up", "../../target", "out", "/target", "beside", e.dir+"x")
	for _, p := range []string{"/loop/f", "/up/f", "/out/f", "/beside/f"} {
		if err := e.a.writeFile(p, nil, 0o644); !errors.Is(err, confine.ErrSymlink) {
			t.Errorf("%s: error = %v, want a refusal", p, err)
		}
	}
}

// Exactly maxLinks links are followed, one more is not.
func TestRootLinkCount(t *testing.T) {
	e := setup(t)
	userTree(t, e)
	links(t, e, "l1", "target")
	for i := 2; i <= maxLinks+1; i++ {
		links(t, e, "l"+strconv.Itoa(i), "l"+strconv.Itoa(i-1))
	}
	if err := e.a.writeFile("/l"+strconv.Itoa(maxLinks)+"/f", nil, 0o644); err != nil {
		t.Error(err)
	}
	if err := e.a.writeFile("/l"+strconv.Itoa(maxLinks+1)+"/f", nil, 0o644); !errors.Is(err, confine.ErrSymlink) {
		t.Errorf("one link too many: %v", err)
	}
}
