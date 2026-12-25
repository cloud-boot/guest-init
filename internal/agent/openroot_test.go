package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// openLogAt is openLog on a path: the Root of its directory, then its name.
func openLogAt(p string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openLog(root, filepath.Base(p))
}

// vetDir is openLogDir for a test that only wants the verdict.
func vetDir(dir string) error {
	root, err := openLogDir(dir)
	if err != nil {
		return err
	}
	return root.Close()
}

// afterDirOpen runs act once the log directory is held and before it is judged.
func afterDirOpen(t *testing.T, act func(root *os.Root)) {
	t.Helper()
	old := openDirRoot
	openDirRoot = func(dir string) (*os.Root, error) {
		root, err := old(dir)
		if err == nil {
			act(root)
		}
		return root, err
	}
	t.Cleanup(func() { openDirRoot = old })
}

// The point of holding the directory: once judged, replacing its name by a link
// to another directory redirects neither the open nor the rotation.
func TestLogDirSwappedAfterVetRedirectsNothing(t *testing.T) {
	dir := logDir(t)
	moved := dir + ".moved"
	other := logDir(t)
	if err := os.WriteFile(filepath.Join(dir, "p.log"), append(make([]byte, maxLogSize), 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := openLogDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(dir, moved); err != nil {
		// Windows does not let a held directory be renamed: nothing to swap.
		if runtime.GOOS == "windows" {
			t.Skipf("the held directory cannot be renamed: %v", err)
		}
		t.Fatal(err)
	}
	symlinkOrSkip(t, other, dir)
	f, err := openLog(root, "p.log")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if ents, err := os.ReadDir(other); err != nil || len(ents) != 0 {
		t.Fatalf("the link target was touched: %v, %v", ents, err)
	}
	if b, err := os.ReadFile(filepath.Join(moved, "p.log")); err != nil || string(b) != "line\n" {
		t.Fatalf("held directory: %q, %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(moved, "p.log.0")); err != nil || fi.Size() != maxLogSize+1 {
		t.Fatalf("rotation in the held directory: %v, %v", fi, err)
	}
}

// A link that was in place while the directory was opened and is still there, or
// a file or another directory put under the name, is refused.
func TestLogDirReplacedWhileOpening(t *testing.T) {
	for name, tc := range map[string]struct {
		put  func(t *testing.T, other, dir string)
		want string
	}{
		"link": {func(t *testing.T, other, dir string) { symlinkOrSkip(t, other, dir) }, "not a directory"},
		"file": {func(t *testing.T, _, dir string) {
			if err := os.WriteFile(dir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "not a directory"},
		"directory": {func(t *testing.T, other, dir string) {
			if err := os.Rename(other, dir); err != nil {
				t.Fatal(err)
			}
		}, "replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("a held directory cannot be renamed")
			}
			dir, other := logDir(t), logDir(t)
			afterDirOpen(t, func(*os.Root) {
				if err := os.Rename(dir, dir+".moved"); err != nil {
					t.Fatal(err)
				}
				tc.put(t, other, dir)
			})
			if err := noCrash(t, func() error { return vetDir(dir) }); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// A held directory or a name that cannot be examined is refused with the reason.
func TestLogDirCannotBeExamined(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		afterDirOpen(t, func(root *os.Root) { root.Close() })
		if err := vetDir(logDir(t)); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("name", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a held directory cannot be renamed")
		}
		dir := logDir(t)
		afterDirOpen(t, func(*os.Root) {
			if err := os.Rename(dir, dir+".moved"); err != nil {
				t.Fatal(err)
			}
		})
		if err := noCrash(t, func() error { return vetDir(dir) }); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("got %v", err)
		}
	})
}

// beforeFileOpen runs act on the log directory just before the log is opened,
// and after on the file the open returned.
func aroundFileOpen(t *testing.T, before func(), after func(f *os.File)) {
	t.Helper()
	old := openLogFile
	openLogFile = func(root *os.Root, name string) (*os.File, error) {
		before()
		f, err := old(root, name)
		if err == nil {
			after(f)
		}
		return f, err
	}
	t.Cleanup(func() { openLogFile = old })
}

// A link swapped in between the first look and the open is not used: one that
// leaves the directory is refused by the Root, one that stays inside it by the
// comparison of the name with what was opened. Neither target is changed.
func TestOpenLogRefusesLinkSwappedIn(t *testing.T) {
	for name, inside := range map[string]bool{"inside": true, "outside": false} {
		t.Run(name, func(t *testing.T) {
			dir := logDir(t)
			victim := filepath.Join(t.TempDir(), "victim")
			target := victim
			if inside {
				victim = filepath.Join(dir, "victim")
				target = "victim"
			}
			if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(victim, 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(victim)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "p.log")
			aroundFileOpen(t, func() { symlinkOrSkip(t, target, p) }, func(*os.File) {})
			f, err := openLogAt(p)
			if err == nil {
				f.Close()
				t.Fatal("a link swapped in was used")
			}
			fi, err := os.Stat(victim)
			if err != nil || fi.Mode() != before.Mode() {
				t.Fatalf("victim changed: %v, %v", fi, err)
			}
			if b, _ := os.ReadFile(victim); string(b) != "keep" {
				t.Fatalf("victim changed: %q", b)
			}
		})
	}
}

// After the open, a name or a descriptor that cannot be examined is refused with
// the reason.
func TestOpenLogNameCannotBeExamined(t *testing.T) {
	t.Run("name", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("an open file cannot be removed")
		}
		p := filepath.Join(t.TempDir(), "p.log")
		aroundFileOpen(t, func() {}, func(*os.File) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		})
		if f, err := openLogAt(p); f != nil || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("got %v, %v", f, err)
		}
	})
	t.Run("descriptor", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "p.log")
		aroundFileOpen(t, func() {}, func(f *os.File) { f.Close() })
		f, err := openLogAt(p)
		// Windows reports a closed handle as "The handle is invalid" instead.
		if f != nil || err == nil || (runtime.GOOS != "windows" && !errors.Is(err, os.ErrClosed)) {
			t.Fatalf("got %v, %v", f, err)
		}
	})
}

// TestHelperTouch is the program the Run tests start: it creates the file named
// by GUEST_INIT_TOUCH.
func TestHelperTouch(t *testing.T) {
	p := os.Getenv("GUEST_INIT_TOUCH")
	if p == "" {
		return
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// runTouch starts the helper with its log in logs and reports whether it ran.
func runTouch(t *testing.T, logs string) (bool, error) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("GUEST_INIT_TOUCH", marker)
	err := noCrash(t, func() error {
		return ExecRunner{Out: io.Discard, LogDir: logs}.Run(context.Background(), os.Args[0], "-test.run=^TestHelperTouch$")
	})
	_, serr := os.Stat(marker)
	return serr == nil, err
}
