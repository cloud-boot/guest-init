package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRootAbsError(t *testing.T) {
	boom := errors.New("getwd failed")
	old := absPath
	absPath = func(string) (string, error) { return "", boom }
	defer func() { absPath = old }()
	_, _, err := exec(t, "run", "--root", t.TempDir(), "--datasource", "bogus")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the Abs error", err)
	}
}

func TestRootMissing(t *testing.T) {
	// --datasource bogus would fail later with another message: the root
	// error must come first.
	_, _, err := exec(t, "run", "--root", filepath.Join(t.TempDir(), "absent"), "--datasource", "bogus")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}

func TestNoDatasourceAnswered(t *testing.T) {
	_, _, err := exec(t, "run", "--root", t.TempDir(), "--datasource", "configdrive",
		"--config-drive-dir", filepath.Join(t.TempDir(), "absent"))
	if err == nil || !strings.Contains(err.Error(), "no datasource answered") || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}

func TestConsoleOpenError(t *testing.T) {
	drive := t.TempDir()
	if err := os.MkdirAll(filepath.Join(drive, "openstack/latest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(drive, "openstack/latest/meta_data.json"), []byte(metaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	out, _, err := exec(t, "run", "--root", root, "--datasource", "configdrive",
		"--config-drive-dir", drive, "--console", filepath.Join(t.TempDir(), "absent"))
	if err == nil || !strings.HasPrefix(err.Error(), "--console:") || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(root, "etc")); serr == nil {
		t.Error("actions were applied although --console failed")
	}
	if !strings.Contains(out, "instance cli-test-1") {
		t.Errorf("out = %q", out)
	}
}
