package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A .ssh directory that cannot be listed is not taken for an empty one. Linux
// refuses to list a directory that was removed while open.
func TestAdoptSSHDirThatCannotBeListed(t *testing.T) {
	e := setup(t)
	dir := filepath.Join(e.dir, "ssh")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := e.a.Root.Sub("/ssh")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	old := fileOwner
	fileOwner = func(fs.FileInfo) (int, bool) { return 0, true }
	t.Cleanup(func() { fileOwner = old })
	err = adoptSSHDir(r, "/ssh", os.Getuid()+1, os.Getgid())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want the listing to have failed", err)
	}
}
