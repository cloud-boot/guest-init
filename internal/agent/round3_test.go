package agent

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func needSh(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
}

// The program exits while a background child still holds its stdout: Run must
// return at once, the exit status must survive, and the child must NOT die of a
// SIGPIPE: its later line lands in the log file.
func TestExecRunnerBackgroundChildSurvivesAndLogs(t *testing.T) {
	needSh(t)
	logs := t.TempDir()
	var out bytes.Buffer
	start := time.Now()
	err := ExecRunner{Out: &out, LogDir: logs}.Run(context.Background(), "/bin/sh", "-c",
		"(sleep 1; echo late; echo late-err >&2) & echo started")
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Fatalf("Run waited %v for the background child", d)
	}
	if !strings.Contains(out.String(), "guest-init: [sh] started\n") {
		t.Errorf("child output lost: %q", out.String())
	}
	if strings.Contains(out.String(), "late") {
		t.Errorf("a line written after Run returned was echoed: %q", out.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(logs, "sh.log"))
		if strings.Contains(string(b), "late\n") && strings.Contains(string(b), "late-err\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the background child's later lines never reached the log: %q", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	fi, err := os.Stat(filepath.Join(logs, "sh.log"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %v", fi.Mode().Perm())
	}
}

// The exit status of the direct child is reported even with a lingering child.
func TestExecRunnerExitStatusWithBackground(t *testing.T) {
	needSh(t)
	var out bytes.Buffer
	start := time.Now()
	err := ExecRunner{Out: &out, LogDir: t.TempDir()}.Run(context.Background(), "/bin/sh", "-c", "sleep 6 & exit 3")
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("Run hung on the background child")
	}
}

// Only what the run wrote is echoed, not the earlier content of the log.
func TestExecRunnerEchoesOnlyThisRun(t *testing.T) {
	needSh(t)
	logs := t.TempDir()
	r := ExecRunner{LogDir: logs}
	var a, b bytes.Buffer
	r.Out = &a
	if err := r.Run(context.Background(), "/bin/sh", "-c", "echo first"); err != nil {
		t.Fatal(err)
	}
	r.Out = &b
	if err := r.Run(context.Background(), "/bin/sh", "-c", "echo second"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "first") || !strings.Contains(b.String(), "second") {
		t.Errorf("echo = %q", b.String())
	}
}

// With no LogDir the program does not run: its output would have nowhere to go.
func TestExecRunnerNoLogDir(t *testing.T) {
	needSh(t)
	var out bytes.Buffer
	err := (ExecRunner{Out: &out}).Run(context.Background(), "/bin/sh", "-c", "echo hi")
	if err == nil || !strings.Contains(err.Error(), "no log directory") {
		t.Fatalf("err = %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("the program ran: %q", out.String())
	}
}

// A stale leftover next to its current key does not survive a successful run.
func TestHostKeysLeftoverDroppedOnSuccess(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "etc/ssh")
	os.WriteFile(filepath.Join(ssh, ".ssh_host_ed25519_key.guest-init.old"), []byte("STALE"), 0o600)
	if err := e.a.hostKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertNoAside(t, e.dir)
}

// A leftover restored by a crashed-run cleanup is replaced like any image key.
func TestHostKeysLeftoverRestoredAndReplaced(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "etc/ssh")
	os.WriteFile(filepath.Join(ssh, ".ssh_host_rsa_key.guest-init.old"), []byte("OLDRSA"), 0o600)
	if err := e.a.Apply(context.Background(), data("id-1", "")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(ssh, "ssh_host_ed25519_key")); got != "PRIVATE" {
		t.Errorf("ed25519 = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(ssh, "ssh_host_rsa_key")); err == nil {
		t.Error("the restored rsa key was kept next to the new ones")
	}
	assertNoAside(t, e.dir)
}

// An unusable log directory is an error, not a silent loss of the output.
func TestExecRunnerLogDirUnusable(t *testing.T) {
	needSh(t)
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o600)
	err := ExecRunner{Out: &bytes.Buffer{}, LogDir: filepath.Join(f, "sub")}.Run(context.Background(), "/bin/sh", "-c", "true")
	if err == nil || !strings.Contains(err.Error(), "log file") {
		t.Fatalf("err = %v", err)
	}
}

// A log directory that cannot be made is reported with its cause, not with the
// "no such file" of the open that would follow: for a run-once step this text is
// all that is kept.
func TestExecRunnerLogDirNotCreatable(t *testing.T) {
	skipUnixPerms(t)
	parent := t.TempDir()
	readOnly(t, parent)
	err := ExecRunner{Out: &bytes.Buffer{}, LogDir: filepath.Join(parent, "logs")}.Run(context.Background(), "/bin/sh", "-c", "true")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want a permission error", err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, the open was tried in a directory that does not exist", err)
	}
}

// A host key moved aside by a crashed run: restored when no key exists.
func TestHostKeysLeftoverRestoredThenReplaced(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "etc/ssh")
	os.Rename(filepath.Join(ssh, "ssh_host_ed25519_key"), filepath.Join(ssh, ".ssh_host_ed25519_key.guest-init.old"))
	os.Rename(filepath.Join(ssh, "ssh_host_ed25519_key.pub"), filepath.Join(ssh, ".ssh_host_ed25519_key.pub.guest-init.old"))
	e.run.fail = "ssh-keygen"
	mustContain(t, e.a.Apply(context.Background(), data("id-1", "")), "ssh-keygen")
	if got := read(t, filepath.Join(ssh, "ssh_host_ed25519_key")); got != "BAKED" {
		t.Errorf("leftover not restored after a failed run: %q", got)
	}
	assertNoAside(t, e.dir)
}

// When a current key exists the leftover is dropped, never put over it.
func TestHostKeysLeftoverDroppedWhenKeyExists(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "etc/ssh")
	os.WriteFile(filepath.Join(ssh, ".ssh_host_ed25519_key.guest-init.old"), []byte("STALE"), 0o600)
	e.run.fail = "ssh-keygen"
	mustContain(t, e.a.Apply(context.Background(), data("id-1", "")), "ssh-keygen")
	if got := read(t, filepath.Join(ssh, "ssh_host_ed25519_key")); got != "BAKED" {
		t.Errorf("current key replaced by the leftover: %q", got)
	}
	assertNoAside(t, e.dir)
}

// An absolute symlink /home in an offline root points at the HOST: Sub must
// refuse it and the outside target must stay untouched.
func TestInstallKeysAbsoluteSymlinkHomeRefused(t *testing.T) {
	e := setup(t)
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(outside, "openbsd"), 0o755)
	os.RemoveAll(filepath.Join(e.dir, "home"))
	if err := os.Symlink(outside, filepath.Join(e.dir, "home")); err != nil {
		t.Skip(err)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); err == nil {
		t.Fatal("installKeys followed an absolute symlink out of the root")
	}
	es, _ := os.ReadDir(filepath.Join(outside, "openbsd"))
	if len(es) != 0 {
		t.Errorf("outside target modified: %v", es)
	}
}
