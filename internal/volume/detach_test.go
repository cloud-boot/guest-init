//go:build unix

package volume

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

const hangupEnv = "GUEST_INIT_TEST_HANGUP"

// growStandIn reports its process, waits for the test, then writes to both
// outputs, which kills it by SIGPIPE if nobody reads them any more.
const growStandIn = `echo $$ >"$1/pid.tmp" && mv "$1/pid.tmp" "$1/pid"
while [ ! -e "$1/go" ]; do sleep 0.05; done
echo written; echo written >&2; : >"$1/done"`

// growUnderHangup stands for guest-init: it grows a volume with a growfs that
// is a real process, then raises SIGHUP, which has to kill it again.
func growUnderHangup(t *testing.T, dir string) {
	f, _ := grownDisk(t, -1)
	m := f.manager()
	m.Exec = execFunc(func(c context.Context, stdin, path string, args ...string) (string, error) {
		if filepath.Base(path) == "growfs" {
			out, err := SystemExec{}.Run(c, "", "/bin/sh", "-c", growStandIn, "sh", dir)
			if err != nil || out != "written\n" {
				t.Fatalf("growfs stand-in: %q, %v", out, err)
			}
		}
		return f.Run(c, stdin, path, args...)
	})
	// Read before Apply: signal.Ignored forgets it once the signal is caught.
	ignored := signal.Ignored(syscall.SIGHUP)
	v := vol()
	v.Grow = true
	if failed, err := m.Apply(context.Background(), []schema.Volume{v}); err != nil || failed != nil {
		t.Fatal(failed, err)
	}
	if !f.ran("growfs") || !f.ran("fsck_ffs -f -p") || !f.ran("mount -t") {
		t.Fatalf("not grown, checked and mounted: %q", f.calls)
	}
	if err := os.WriteFile(filepath.Join(dir, "applied"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// What SIGHUP did before Apply, it does again: ignored (as at boot), or
	// the end of the process.
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if !ignored {
		time.Sleep(10 * time.Second)
		t.Fatal("SIGHUP is still caught after Apply")
	}
	time.Sleep(200 * time.Millisecond)
}

func TestGrowSurvivesHangup(t *testing.T) {
	if dir := os.Getenv(hangupEnv); dir != "" {
		growUnderHangup(t, dir)
		return
	}
	dir := t.TempDir()
	var log bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestGrowSurvivesHangup$", "-test.v")
	// TMPDIR: the helper dies by a signal and cannot clean up after itself.
	cmd.Env = append(os.Environ(), hangupEnv+"="+dir, "TMPDIR="+dir)
	cmd.Stdout, cmd.Stderr = &log, &log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	release := func() { _ = os.WriteFile(filepath.Join(dir, "go"), nil, 0o600) }
	t.Cleanup(release)

	var pid int
	for deadline := time.Now().Add(30 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		} else if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-ended
			t.Fatalf("growfs never started:\n%s", &log)
		}
	}
	// OpenBSD answers EPERM about a process of another session.
	if group, err := syscall.Getpgid(pid); !errors.Is(err, syscall.EPERM) && (err != nil || group != pid) {
		t.Errorf("growfs is in process group %d, not in one of its own (%d): %v", group, pid, err)
	}
	// A hangup of the foreground group, where SIGHUP is not already ignored.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	release()

	var err error
	select {
	case err = <-ended:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("guest-init stand-in did not end: %v\n%s", <-ended, &log)
	}
	for _, name := range []string{"done", "applied"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%q missing:\n%s", name, &log)
		}
	}
	if signal.Ignored(syscall.SIGHUP) {
		if err != nil {
			t.Fatalf("%v\n%s", err, &log)
		}
		return
	}
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGHUP {
		t.Fatalf("after Apply, SIGHUP does not end guest-init: %v\n%s", err, &log)
	}
}
