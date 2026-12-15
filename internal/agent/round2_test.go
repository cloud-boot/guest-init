package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/confine"
)

// A backgrounded grandchild keeps the output pipe open: Run must not wait for
// it past WaitDelay, and must still have written what the child printed.
func TestExecRunnerBackgroundGrandchildDoesNotHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	var out bytes.Buffer
	start := time.Now()
	err := ExecRunner{Out: &out, WaitDelay: 300 * time.Millisecond}.Run(context.Background(),
		"/bin/sh", "-c", "sleep 6 & echo started")
	if err != nil {
		t.Fatalf("a lingering background process is not a failure: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Run waited %v for the background process", d)
	}
	s := out.String()
	if !strings.Contains(s, "guest-init: [sh] started\n") {
		t.Errorf("child output lost: %q", s)
	}
	if !strings.Contains(s, "a background process still holds its output") {
		t.Errorf("no note about the background process: %q", s)
	}
}

func TestExecRunnerDefaultWaitDelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	// Only the default is exercised, on a child that exits cleanly.
	var out bytes.Buffer
	if err := (ExecRunner{Out: &out}).Run(context.Background(), "/bin/sh", "-c", "echo hi"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "background") {
		t.Errorf("spurious note: %q", out.String())
	}
}

// ~/.ssh swapped for a link AFTER the last check: the write must stay inside the
// home (the kernel refuses the escape) and the target must stay untouched.
func TestSSHDirSwappedAfterChecksStaysConfined(t *testing.T) {
	e := setup(t)
	victim := filepath.Join(e.dir, "victim")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	e.a.afterChecks = func() {
		ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
		os.RemoveAll(ssh)
		os.Symlink(filepath.Join(e.dir, "victim"), ssh)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); err == nil {
		t.Fatal("installKeys followed the swapped link")
	}
	es, err := os.ReadDir(victim)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 0 {
		t.Errorf("target of the swapped link was written: %v", es)
	}
}

// A reboot in the middle of a user-code step leaves a failure record at the
// next boot, not a silent "done".
func TestInterruptedStepRecorded(t *testing.T) {
	e := setup(t)
	cr := &crashRunner{bomb: "user-data.sh"}
	e.a.Runner = cr
	d := data("id-1", "#!/bin/sh\nreboot\n")
	if !applyCrashing(t, e, d) {
		t.Fatal("the script did not run")
	}
	state := filepath.Join(e.dir, "var/lib/guest-init/id-1")
	if _, err := os.Stat(filepath.Join(state, "user-data-script.running")); err != nil {
		t.Fatalf("no in-progress record: %v", err)
	}
	if applyCrashing(t, e, d) {
		t.Fatal("replayed")
	}
	if got := read(t, filepath.Join(state, "user-data-script.failed")); !strings.Contains(got, "interrupted") {
		t.Errorf("failure record = %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "user-data-script.running")); err == nil {
		t.Error("in-progress record not cleared")
	}
	if !strings.Contains(e.out.String(), "it failed at the first boot and is not replayed: interrupted") {
		t.Errorf("not reported: %s", e.out.String())
	}
}

// A completed step leaves no in-progress record, and an existing failure record
// is not overwritten by the interrupted note.
func TestRunningRecordCleared(t *testing.T) {
	e := setup(t)
	d := data("id-1", "#!/bin/sh\ntrue\n")
	if err := e.a.Apply(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(e.dir, "var/lib/guest-init/id-1")
	if _, err := os.Stat(filepath.Join(state, "user-data-script.running")); err == nil {
		t.Error("in-progress record left after a clean step")
	}
	// A stale running record next to a real failure record: the failure stays.
	os.WriteFile(filepath.Join(state, "user-data-script.running"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(state, "user-data-script.failed"), []byte("real failure\n"), 0o600)
	if err := e.a.Apply(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(state, "user-data-script.failed")); got != "real failure\n" {
		t.Errorf("failure record overwritten: %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "user-data-script.running")); err == nil {
		t.Error("stale in-progress record kept")
	}
}

// ssh-keygen failing must leave the old host keys in place.
func TestHostKeysSurviveKeygenFailure(t *testing.T) {
	e := setup(t)
	e.run.fail = "ssh-keygen"
	mustContain(t, e.a.Apply(context.Background(), data("id-1", "")), "ssh-keygen")
	if got := read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key")); got != "BAKED" {
		t.Errorf("private key = %q", got)
	}
	if got := read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub")); got != "ssh-ed25519 BAKED\n" {
		t.Errorf("public key = %q", got)
	}
	assertNoAside(t, e.dir)
}

func TestHostKeysAsideRemovedOnSuccess(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), data("id-1", "")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key")); got != "PRIVATE" {
		t.Errorf("key not regenerated: %q", got)
	}
	assertNoAside(t, e.dir)
}

func assertNoAside(t *testing.T, dir string) {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(dir, "etc/ssh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".guest-init.old") {
			t.Errorf("leftover %s", e.Name())
		}
	}
}

func TestConfineSub(t *testing.T) {
	dir := t.TempDir()
	r, err := confine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.MkdirAll(filepath.Join(dir, "h/x"), 0o755)
	os.WriteFile(filepath.Join(dir, "f"), []byte("F"), 0o644)
	s, err := r.Sub("/h")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Lstat("/x"); err != nil {
		t.Error(err)
	}
	if _, err := r.Sub("h"); err == nil {
		t.Error("relative path accepted")
	}
	if _, err := r.Sub("/f"); err == nil {
		t.Error("a file opened as a root")
	}
}

// A home that is not a directory is an error, not a write elsewhere.
func TestHomeNotADirectory(t *testing.T) {
	e := setup(t)
	os.RemoveAll(filepath.Join(e.dir, "home/openbsd"))
	os.WriteFile(filepath.Join(e.dir, "home/openbsd"), []byte("x"), 0o644)
	if err := e.a.installKeys("openbsd", []string{key1}); err == nil {
		t.Fatal("a file home was accepted")
	}
}

// The in-progress record cannot be written: the step is marked but must not run.
func TestRunningRecordWriteFailureDoesNotRun(t *testing.T) {
	e := setup(t)
	state := filepath.Join(e.dir, "var/lib/guest-init/id-1")
	if err := os.MkdirAll(filepath.Join(state, "user-data-script.running"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustContain(t, e.a.Apply(context.Background(), data("id-1", "#!/bin/sh\ntrue\n")), "user-data-script: running record:")
	if n := e.run.count(filepath.Join(state, "user-data.sh")); n != 0 {
		t.Errorf("the script ran %d times", n)
	}
}

func TestConfineRename(t *testing.T) {
	dir := t.TempDir()
	r, err := confine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.WriteFile(filepath.Join(dir, "a"), []byte("A"), 0o644)
	os.WriteFile(filepath.Join(dir, "b"), []byte("B"), 0o644)
	if err := r.Rename("/a", "/b"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "b")); got != "A" {
		t.Errorf("b = %q", got)
	}
	if r.Rename("a", "/b") == nil || r.Rename("/b", "../c") == nil {
		t.Error("a relative or .. path was accepted")
	}
	if r.Rename("/missing", "/c") == nil {
		t.Error("missing source accepted")
	}
}
