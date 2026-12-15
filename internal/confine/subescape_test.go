package confine

import (
	"os"
	"path/filepath"
	"testing"
)

// <root>/h is an ABSOLUTE symlink to a directory outside the root. The parent
// root refuses it, and so must Sub: it is opened through the parent, never from
// a host path.
func TestSubAbsoluteSymlinkRefused(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(outside, "u"), 0o755)
	if err := os.Symlink(outside, filepath.Join(dir, "h")); err != nil {
		t.Skip(err)
	}
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Lstat("/h/u"); err == nil {
		t.Fatal("control: the parent root followed the link")
	}
	if s, err := r.Sub("/h/u"); err == nil {
		s.Close()
		t.Fatal("Sub followed an absolute symlink out of the root")
	}
	if s, err := r.Sub("/h"); err == nil {
		s.Close()
		t.Fatal("Sub opened a symlink pointing outside")
	}
}

// A relative symlink that stays inside the root is still fine.
func TestSubInsideSymlinkAllowed(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "real/u"), 0o755)
	if err := os.Symlink("real", filepath.Join(dir, "h")); err != nil {
		t.Skip(err)
	}
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s, err := r.Sub("/h/u")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}
