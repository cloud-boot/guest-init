package confine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// syncs records the fsyncs of Replace; fail[what] fails the one so named.
func syncs(t *testing.T, fail map[string]error) *[]string {
	t.Helper()
	var got []string
	oldFile, oldDir := syncFile, syncDirOf
	syncFile = func(f *os.File) error {
		got = append(got, "file "+filepath.Base(f.Name()))
		if err := fail["file"]; err != nil {
			return err
		}
		return oldFile(f)
	}
	syncDirOf = func(r *os.Root, n string) error {
		got = append(got, "dir "+n)
		if err := fail["dir"]; err != nil {
			return err
		}
		return oldDir(r, n)
	}
	t.Cleanup(func() { syncFile, syncDirOf = oldFile, oldDir })
	return &got
}

// The bytes are synced before they take the name, the directory after.
func TestReplaceSyncs(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := syncs(t, nil)
	if err := r.WriteFile("/etc/conf.new", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Replace("/etc/conf.new", "/etc/conf"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file conf.new", "dir etc"}; !slices.Equal(*got, want) {
		t.Errorf("syncs = %q, want %q", *got, want)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "etc/conf")); err != nil || string(b) != "x" {
		t.Errorf("replaced: %q, %v", b, err)
	}
}

func TestReplaceFailures(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.WriteFile("/a", []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"relative source": r.Replace("a", "/b"),
		"relative target": r.Replace("/a", "b"),
		"no source":       r.Replace("/missing", "/b"),
		"onto the root":   r.Replace("/a", "/"),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	boom := errors.New("boom")
	fail := map[string]error{"file": boom}
	syncs(t, fail)
	// Bytes that are not known to be on disk do not take the name.
	if err := r.Replace("/a", "/b"); !errors.Is(err, boom) {
		t.Errorf("file sync: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "b")); err == nil {
		t.Error("renamed although the file sync failed")
	}
	delete(fail, "file")
	fail["dir"] = boom
	if err := r.Replace("/a", "/b"); !errors.Is(err, boom) {
		t.Errorf("directory sync: %v", err)
	}
}
