package agent

import (
	"errors"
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
		f, err := openLogAt(link)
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
	f, err := openLogAt(d)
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
		f, err := openLogAt(p)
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
	f, err := openLogAt(p)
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
	f, err = openLogAt(p)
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
	f, err := openLogAt(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

// The descriptor is judged, not the name: a directory handle and a closed file
// are both refused.
func TestVetLogJudgesDescriptor(t *testing.T) {
	d, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := vetLog(d, "x"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory descriptor: %v", err)
	}
	f, err := os.CreateTemp(t.TempDir(), "c")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := noCrash(t, func() error { return vetLog(f, "x") }); err == nil {
		t.Fatal("closed descriptor accepted")
	}
}

// A rotation that cannot happen is an error that says so, and the log is not
// opened.
func TestOpenLogRotateFails(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "p.log")
	if err := os.WriteFile(p, append(make([]byte, maxLogSize), 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory in the way of the rename.
	if err := os.MkdirAll(filepath.Join(p+".0", "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := openLogAt(p)
	if err == nil {
		f.Close()
		t.Fatal("rotation failure ignored")
	}
	if !strings.Contains(err.Error(), "rotate") {
		t.Fatalf("error does not name the cause: %v", err)
	}
}

// A path that cannot be examined, and one that cannot be opened, each give
// their own error.
func TestOpenLogErrorsNameTheStep(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// "f" is a file: looking inside it fails with something other than "absent".
	// (Windows reports that as "absent" too, so only the open can fail there.)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, err = openLog(root, "f/x.log")
	if err == nil || (runtime.GOOS != "windows" && strings.Contains(err.Error(), "a symbolic link is refused")) {
		t.Fatalf("lstat failure: %v", err)
	}
	// Absent directory: Lstat says "absent", the open fails.
	_, err = openLog(root, "no/x.log")
	if err == nil || !strings.Contains(err.Error(), "open ") {
		t.Fatalf("open failure: %v", err)
	}
}

// When the descriptor is refused after the open, openLog returns that error
// and no file.
func TestOpenLogRefusesAfterOpen(t *testing.T) {
	want := errors.New("refused by vet")
	old := vetFile
	vetFile = func(*os.File, string) error { return want }
	defer func() { vetFile = old }()
	f, err := openLogAt(filepath.Join(t.TempDir(), "p.log"))
	if f != nil || !errors.Is(err, want) {
		t.Fatalf("got %v, %v", f, err)
	}
}

// A descriptor that cannot be examined is refused with the reason.
func TestVetLogStatError(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "c")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	err = noCrash(t, func() error { return vetLog(f, "x") })
	// Windows reports a closed handle as "The handle is invalid" instead.
	if err == nil || (runtime.GOOS != "windows" && !errors.Is(err, os.ErrClosed)) {
		t.Fatalf("got %v", err)
	}
}

// A log directory that is a symbolic link, or not a directory, is refused
// before anything is opened in it.
func TestVetLogDirRefusesLinkAndFile(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	symlinkOrSkip(t, real, link)
	if err := vetDir(link); err == nil {
		t.Fatal("symbolic link accepted as the log directory")
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := vetDir(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file accepted: %v", err)
	}
	if err := noCrash(t, func() error { return vetDir(filepath.Join(base, "absent")) }); err == nil {
		t.Fatal("absent directory accepted")
	}
	if err := vetDir(real); err != nil {
		t.Fatalf("a good directory refused: %v", err)
	}
}

// Run refuses a linked log directory and runs nothing.
func TestExecRunnerRefusesLinkedLogDir(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	symlinkOrSkip(t, real, link)
	// The control: with the directory itself the helper runs and says so.
	if ran, err := runTouch(t, real); err != nil || !ran {
		t.Fatalf("control: ran=%v, %v", ran, err)
	}
	if err := os.Remove(filepath.Join(real, filepath.Base(os.Args[0])+".log")); err != nil {
		t.Fatal(err)
	}
	ran, err := runTouch(t, link)
	if err == nil {
		t.Fatal("ran with a linked log directory")
	}
	if ran {
		t.Fatal("the program ran although the log directory was refused")
	}
	if ents, _ := os.ReadDir(real); len(ents) != 0 {
		t.Fatalf("something was written through the link: %v", ents)
	}
}

// noCrash runs f and returns its error. If f crashed (the guard it is meant to
// test is gone, and code after it used a nil value) the test fails by an
// assertion that says so, rather than by the crash.
func noCrash(t *testing.T, f func() error) (err error) {
	t.Helper()
	defer func() {
		if recover() != nil {
			t.Fatal("the refusal did not hold: the code ran on with nothing to read")
		}
	}()
	return f()
}

// A log directory that cannot be read is an error, not a directory to use.
func TestVetLogDirMissing(t *testing.T) {
	err := noCrash(t, func() error { return vetDir(filepath.Join(t.TempDir(), "absent")) })
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v, want a not-exist error", err)
	}
}

// logDir returns a log directory that passes vetLogDir whatever the umask: a
// TempDir is group-writable under umask 002, so chmod it explicitly.
func logDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "logs")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}
