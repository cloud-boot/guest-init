//go:build unix

package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type owned struct {
	os.FileInfo
	sys any
}

func (o owned) Sys() any { return o.sys }

func TestVetDir(t *testing.T) {
	dir := t.TempDir()
	di, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vetDir(di, dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := vetDir(fi, file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a file: %v", err)
	}
	for name, sys := range map[string]any{
		"another user": &syscall.Stat_t{Uid: uint32(os.Geteuid()) + 1},
		"no owner":     nil,
	} {
		if err := vetDir(owned{di, sys}, dir); err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCacheSubdirectoryWritableByOthersRefused(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCache(dir, mib, t.Logf); err == nil || !strings.Contains(err.Error(), "writable by") {
		t.Fatalf("got %v", err)
	}
}

func TestMissingSecretKeepsItsCause(t *testing.T) {
	_, err := openSecret(filepath.Join(t.TempDir(), "none"))
	if !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "open (") {
		t.Fatalf("got %v", err)
	}
}
