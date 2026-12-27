//go:build unix

package confine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The temporary file is swapped for a link before its mode is set, as the owner
// of the directory can do: the mode of the link's target must not change.
func TestModeSetOnTheDescriptor(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, ".f.guest-init.tmp")
	afterTempWrite = func() {
		if err := os.Remove(tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("victim", tmp); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { afterTempWrite = nil }()
	_ = r.WriteFile("/f", []byte("x"), 0o666)
	fi, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("victim mode became %v", fi.Mode().Perm())
	}
}

// The same swap before the owner is set, with a hard link: a chown by name,
// following links or not, would reach the other file.
func TestOwnerSetOnTheDescriptor(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	gid := func() int {
		fi, err := os.Stat(victim)
		if err != nil {
			t.Fatal(err)
		}
		return int(fi.Sys().(*syscall.Stat_t).Gid)
	}
	before, other := gid(), -1
	gs, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g != before {
			other = g
		}
	}
	if other < 0 {
		t.Skip("this user is in one group only")
	}
	tmp := filepath.Join(dir, ".f.guest-init.tmp")
	afterTempWrite = func() {
		if err := os.Remove(tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(victim, tmp); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { afterTempWrite = nil }()
	if err := r.WriteFileOwned("/f", []byte("x"), 0o600, -1, other); err != nil {
		t.Fatal(err)
	}
	if got := gid(); got != before {
		t.Errorf("victim group became %d, was %d", got, before)
	}
}

// WriteFileOwned gives the file its group; a refused chown leaves the target
// and no temporary file.
func TestWriteFileOwned(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	gs, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	gid := gs[len(gs)-1]
	if err := r.WriteFileOwned("/f", []byte("x"), 0o640, -1, gid); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if got := int(fi.Sys().(*syscall.Stat_t).Gid); got != gid || fi.Mode().Perm() != 0o640 {
		t.Errorf("gid %d mode %v, want %d 0640", got, fi.Mode().Perm(), gid)
	}
	if os.Geteuid() == 0 {
		return
	}
	if err := r.WriteFileOwned("/f", []byte("y"), 0o600, os.Geteuid()+1, -1); !errors.Is(err, syscall.EPERM) {
		t.Errorf("error = %v, want EPERM", err)
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "x" || len(es) != 1 {
		t.Errorf("after a refused chown: %q, %v", b, es)
	}
}

func TestReadVetted(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.WriteFile("/f", []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	ok := func(fs.FileInfo) error { return nil }
	no := errors.New("no")
	if b, err := r.ReadVetted("/f", 3, 0, ok); err != nil || string(b) != "abc" {
		t.Errorf("read %q, %v", b, err)
	}
	if b, err := r.ReadVetted("/f", 2, 0, ok); !errors.Is(err, ErrTooLarge) || b != nil {
		t.Errorf("over the cap: %q, %v", b, err)
	}
	if b, err := r.ReadVetted("/f", 3, 0, func(fs.FileInfo) error { return no }); !errors.Is(err, no) || b != nil {
		t.Errorf("vetoed: %q, %v", b, err)
	}
	if _, err := r.ReadVetted("/", 3, 0, ok); err == nil {
		t.Error("a directory was read")
	}
	if _, err := r.ReadVetted("/absent", 3, 0, ok); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("absent: %v", err)
	}
	if _, err := r.ReadVetted("relative", 3, 0, ok); err == nil {
		t.Error("a relative path was read")
	}
}
