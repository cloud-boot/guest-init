package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/grow"
)

type noCommands struct{ ran *[]string }

func (n noCommands) Output(_ context.Context, name string, _ ...string) ([]byte, error) {
	*n.ran = append(*n.ran, name)
	return nil, errors.New("no program runs in this test")
}

func TestDiskGrow(t *testing.T) {
	var ran []string
	oldOS, oldCommander := goos, commander
	t.Cleanup(func() { goos, commander = oldOS, oldCommander })
	commander = func(io.Writer) grow.Commander { return noCommands{&ran} }

	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := RootCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	check := func(want string, args ...string) {
		t.Helper()
		out, err := run(args...)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%v: %q, %v; want %q", args, out, err, want)
		}
	}

	check("grow", "disk")

	oldAbs := absPath
	absPath = func(string) (string, error) { return "", errors.New("no working directory") }
	if out, err := run("disk", "grow"); err == nil || !strings.Contains(err.Error(), "no working directory") {
		t.Errorf("unresolvable --root: %q, %v", out, err)
	}
	absPath = oldAbs

	goos = "linux"
	check("not supported on linux", "disk", "grow")
	if len(ran) != 0 {
		t.Errorf("ran %v", ran)
	}

	goos = "openbsd"
	check("nothing changed: mount:", "disk", "grow")
	if len(ran) != 1 {
		t.Errorf("ran %v", ran)
	}

	ran = nil
	dir := t.TempDir()
	check("a dry run needs --disk", "disk", "grow", "--root", dir)
	check("a dry run needs --disk", "disk", "grow", "--root", dir, "--disk", "a/b")
	if _, err := run("disk", "grow", "--root", dir, "--disk", "sd0"); err == nil {
		t.Error("a missing image was accepted")
	}
	if err := os.Mkdir(filepath.Join(dir, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "dev", "rsd0c")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("disk", "grow", "--root", dir, "--disk", "sd0"); err == nil {
		t.Error("an empty image was accepted")
	}
	if err := os.Truncate(img, 1<<20); err != nil {
		t.Fatal(err)
	}
	check("nothing changed:", "disk", "grow", "--root", dir, "--disk", "sd0")
	if len(ran) != 0 {
		t.Errorf("a dry run ran %v", ran)
	}
}
