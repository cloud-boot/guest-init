package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/platform"
)

const metaJSON = `{"uuid":"cli-test-1","hostname":"clihost","public_keys":{"k":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl a@b"}}`

func exec(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	c := RootCmd()
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&errb)
	err := c.Execute()
	return out.String(), errb.String(), err
}

func TestVersion(t *testing.T) {
	out, _, err := exec(t, "version")
	if err != nil || strings.TrimSpace(out) != version {
		t.Fatalf("%q %v", out, err)
	}
}

func TestRunWithRootAndConfigDriveDir(t *testing.T) {
	root, drive := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(drive, "openstack/latest"), 0o755))
	must(os.WriteFile(filepath.Join(drive, "openstack/latest/meta_data.json"), []byte(metaJSON), 0o644))
	must(os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	must(os.MkdirAll(filepath.Join(root, "home/u"), 0o755))
	must(os.WriteFile(filepath.Join(root, "etc/passwd"), []byte("u:x:1000:1000::/home/u:/bin/sh\n"), 0o644))

	out, _, err := exec(t, "run", "--root", root, "--user", "u", "--datasource", "configdrive", "--config-drive-dir", drive)
	// ssh-keygen is not executed with a non-/ root, so no host key exists and
	// that step reports it; every other action must still have been applied.
	if err == nil || !strings.Contains(err.Error(), "hostkeys") {
		t.Errorf("err = %v\n%s", err, out)
	}
	b, rerr := os.ReadFile(filepath.Join(root, platform.Current().HostnameFile))
	if rerr != nil || string(b) != "clihost\n" {
		t.Errorf("myname %q %v", b, rerr)
	}
	if _, serr := os.Stat(filepath.Join(root, "home/u/.ssh/authorized_keys")); serr != nil {
		t.Error(serr)
	}
	if !strings.Contains(out, "not executed") {
		t.Errorf("dry runner not used:\n%s", out)
	}
}

func TestBadFlags(t *testing.T) {
	if _, _, err := exec(t, "run", "--datasource", "bogus", "--root", t.TempDir()); err == nil {
		t.Error("bogus datasource accepted")
	}
	if _, _, err := exec(t, "run", "--network", "static", "--root", t.TempDir()); err == nil || !strings.Contains(err.Error(), "--network") {
		t.Error("unknown --network accepted", err)
	}
	if _, _, err := exec(t, "nope"); err == nil {
		t.Error("unknown subcommand accepted")
	}
}
