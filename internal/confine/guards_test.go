package confine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A refused path is Clean's refusal: nothing was tried on the filesystem.
func TestLaterMethodsRefuseWithCleanError(t *testing.T) {
	r, d := open(t)
	if err := os.WriteFile(filepath.Join(d, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	check := func(name string, err error) {
		t.Helper()
		if !fromClean(err) {
			t.Errorf("%s: %v (%T)", name, err, err)
		}
	}
	bad := "relative"
	_, err := r.Readlink(bad)
	check("Readlink", err)
	_, err = r.ReadVetted(bad, 1, 0, func(fs.FileInfo) error { return nil })
	check("ReadVetted", err)
	check("Replace old", r.Replace(bad, "/x"))
	check("Replace new", r.Replace("/x", bad))
	if b, err := os.ReadFile(filepath.Join(d, "x")); err != nil || string(b) != "x" {
		t.Errorf("x was touched: %q %v", b, err)
	}
}

func TestReplaceMissingSourceSaysNotExist(t *testing.T) {
	r, _ := open(t)
	if err := r.Replace("/absent", "/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Replace of a missing file: %v", err)
	}
}

func TestChownSelfClosedRoot(t *testing.T) {
	r, _ := open(t)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.ChownSelf(-1, -1); !errors.Is(err, os.ErrClosed) {
		t.Errorf("ChownSelf on a closed root: %v", err)
	}
}

// A file that cannot be described is not vetted and not read.
func TestReadVettedStatFailure(t *testing.T) {
	r, d := open(t)
	if err := os.WriteFile(filepath.Join(d, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	old := statFile
	t.Cleanup(func() { statFile = old })
	// The description comes back beside the error: ignoring the error would
	// go on to read the file.
	statFile = func(f *os.File) (fs.FileInfo, error) {
		fi, err := old(f)
		if err != nil {
			t.Fatal(err)
		}
		return fi, boom
	}
	vetted := false
	b, err := r.ReadVetted("/x", 10, 0, func(fs.FileInfo) error { vetted = true; return nil })
	if !errors.Is(err, boom) || b != nil || vetted {
		t.Errorf("ReadVetted = %q, %v, vetted %v", b, err, vetted)
	}
}
