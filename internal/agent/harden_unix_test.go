//go:build unix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A FIFO under the log directory's name is refused at once, not waited on.
func TestOpenLogDirDoesNotBlockOnFifo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := mkfifo(p); err != nil {
		t.Skipf("no mkfifo: %v", err)
	}
	done := make(chan error, 1)
	// A crash in this goroutine would take the test binary down without saying
	// which guard is gone: report it as no refusal.
	go func() {
		defer func() {
			if recover() != nil {
				done <- nil
			}
		}()
		done <- vetDir(p)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO was not refused as the log directory: accepted, or the code ran on with nothing held")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open of a FIFO blocked")
	}
}

// A device or FIFO swapped in during a race is not waited on: the open of a
// FIFO with no writer returns at once.
func TestOpenExtraDoesNotBlockOnFifo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := mkfifo(p); err != nil {
		t.Skipf("no mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Read-only so that, without O_NONBLOCK, it would wait for a writer.
		if f, err := os.OpenFile(p, os.O_RDONLY|openExtra, 0); err == nil {
			f.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("open of a FIFO blocked")
	}
}

// A hard link to a file elsewhere is refused, and that file is neither
// modified nor chmod-ed.
func TestOpenLogRefusesHardLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "p.log")
	if err := os.Link(target, p); err != nil {
		t.Skipf("no hard links: %v", err)
	}
	f, err := openLogAt(p)
	if err == nil {
		f.Close()
		t.Fatal("hard link opened")
	}
	if !strings.Contains(err.Error(), "links") {
		t.Fatalf("error does not name the cause: %v", err)
	}
	fi, _ := os.Stat(target)
	if b, _ := os.ReadFile(target); string(b) != "keep" || fi.Mode().Perm() != 0o644 {
		t.Fatalf("target touched: %q %v", b, fi.Mode().Perm())
	}
}

// Without a link count the file is refused.
func TestCheckLinksNoStat(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	err = noCrash(t, func() error { return checkLinks(fakeInfo{fi}, "x") })
	if err == nil || !strings.Contains(err.Error(), "link count") {
		t.Fatalf("got %v, want a refusal naming the link count", err)
	}
	if err := checkLinks(fi, "x"); err != nil {
		t.Fatalf("single link refused: %v", err)
	}
}

// fakeInfo hides Sys().
type fakeInfo struct{ os.FileInfo }

func (fakeInfo) Sys() any { return nil }

// The file is chowned to the effective user and group, by descriptor, and a
// failure refuses the log.
func TestOpenLogChownsToEffectiveUser(t *testing.T) {
	var gotUID, gotGID = -1, -1
	old := chownFile
	chownFile = func(f *os.File, uid, gid int) error { gotUID, gotGID = uid, gid; return nil }
	defer func() { chownFile = old }()
	f, err := openLogAt(filepath.Join(t.TempDir(), "p.log"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if gotUID != os.Geteuid() || gotGID != os.Getegid() {
		t.Fatalf("chown(%d, %d), want (%d, %d)", gotUID, gotGID, os.Geteuid(), os.Getegid())
	}

	want := errors.New("no chown")
	chownFile = func(*os.File, int, int) error { return want }
	f, err = openLogAt(filepath.Join(t.TempDir(), "q.log"))
	if f != nil || !errors.Is(err, want) {
		t.Fatalf("got %v, %v", f, err)
	}
}

// A log directory writable by its group or others is refused, and not repaired.
func TestVetLogDirRefusesLooseMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777} {
		d := filepath.Join(t.TempDir(), "logs")
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, mode); err != nil {
			t.Fatal(err)
		}
		if err := vetDir(d); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("mode %v: %v", mode, err)
		}
		if fi, _ := os.Stat(d); fi.Mode().Perm() != mode {
			t.Fatalf("directory was changed to %v", fi.Mode().Perm())
		}
	}
	d := filepath.Join(t.TempDir(), "ok")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := vetDir(d); err != nil {
		t.Fatalf("0750 refused: %v", err)
	}
}

// A directory of another user is refused; "/" is root's on every unix.
func TestVetLogDirRefusesForeignOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns /")
	}
	if err := vetDir("/"); err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("got %v", err)
	}
}

// Without an owner the directory is refused.
func TestVetDirOwnerNoStat(t *testing.T) {
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = noCrash(t, func() error { return vetDirOwner(fakeInfo{fi}, "x") })
	if err == nil || !strings.Contains(err.Error(), "its owner") {
		t.Fatalf("got %v, want a refusal naming the owner", err)
	}
}

// A dangling link put under the log's name just before the open is refused,
// and its target is not created.
func TestOpenLogDanglingLinkCreatesNothing(t *testing.T) {
	for _, target := range []string{"planted", "sub/planted"} {
		dir := logDir(t)
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "p.log")
		old := openLogFile
		openLogFile = func(root *os.Root, name string) (*os.File, error) {
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return old(root, name)
		}
		t.Cleanup(func() { openLogFile = old })
		f, err := openLogAt(p)
		openLogFile = old
		if err == nil {
			f.Close()
			t.Fatal("link used")
		}
		if _, err := os.Lstat(filepath.Join(dir, target)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the link's target was created (%v)", target, err)
		}
	}
}

// The link count is checked on the vetted entry, not only on the handle later.
func TestOpenLogChecksLinkCountOnEntry(t *testing.T) {
	dir := logDir(t)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "p.log")
	if err := os.Link(other, p); err != nil {
		t.Skipf("no hard links: %v", err)
	}
	old := vetFile
	vetFile = func(f *os.File, name string) error {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		return old(f, name)
	}
	t.Cleanup(func() { vetFile = old })
	f, err := openLogAt(p)
	if err == nil {
		f.Close()
		t.Fatal("a file with two names was opened")
	}
	if !strings.Contains(err.Error(), "links") {
		t.Fatalf("got %v, want a refusal for the link count", err)
	}
}

// The handle itself is judged for its link count too.
func TestVetLogRefusesSecondName(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(p, filepath.Join(dir, "b")); err != nil {
		t.Skipf("no hard links: %v", err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := vetLog(f, p); err == nil || !strings.Contains(err.Error(), "links") {
		t.Fatalf("got %v, want a refusal for the link count", err)
	}
}
