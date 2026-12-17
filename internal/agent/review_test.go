package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
)

// crashRunner makes the program `bomb` never return normally, as a script that
// reboots the machine does: the process is gone before Run returns.
type crashRunner struct {
	fakeRunner
	bomb string
}

func (c *crashRunner) Run(ctx context.Context, name string, args ...string) error {
	if strings.HasSuffix(name, c.bomb) {
		c.calls = append(c.calls, call{name, args})
		panic("machine rebooted")
	}
	return c.fakeRunner.Run(ctx, name, args...)
}

func applyCrashing(t *testing.T, e *env, d *datasource.Data) (crashed bool) {
	t.Helper()
	defer func() { crashed = recover() != nil }()
	_ = e.a.Apply(context.Background(), d)
	return false
}

func TestScriptThatRebootsRunsOnce(t *testing.T) {
	e := setup(t)
	cr := &crashRunner{bomb: "user-data.sh"}
	e.a.Runner = cr
	d := data("id-1", "#!/bin/sh\nsyspatch\nreboot\n")
	if !applyCrashing(t, e, d) {
		t.Fatal("the script did not run")
	}
	// Next boot: the marker exists, so nothing runs again.
	before := len(cr.calls)
	if applyCrashing(t, e, d) {
		t.Fatal("the script ran again after the reboot")
	}
	if len(cr.calls) != before {
		t.Errorf("calls at the second boot: %v", cr.calls[before:])
	}
}

func TestFailingRuncmdDoesNotReplay(t *testing.T) {
	e := setup(t)
	cc := "#cloud-config\nwrite_files:\n  - path: /etc/motd\n    content: hi\nruncmd:\n  - [useradd, bob]\n  - [fail-here]\n"
	d := data("id-1", cc)
	e.run.fail = "fail-here"
	mustContain(t, e.a.Apply(context.Background(), d), "cloud-config: runcmd[1]: boom")
	n := len(e.run.calls)
	// Second boot: reported as already done, not as an error, nothing replayed.
	if err := e.a.Apply(context.Background(), d); err != nil {
		t.Fatalf("second boot: %v", err)
	}
	if len(e.run.calls) != n || e.run.count("useradd") != 1 {
		t.Errorf("runcmd replayed: %v", e.run.calls)
	}
	if !strings.Contains(e.out.String(), "failed at the first boot and is not replayed: runcmd[1]: boom") {
		t.Errorf("recorded failure not reported:\n%s", e.out.String())
	}
}

func TestCloudConfigParseErrorRecordedOnce(t *testing.T) {
	e := setup(t)
	d := data("id-1", "#cloud-config\nbogus: 1\n")
	if err := e.a.Apply(context.Background(), d); err == nil {
		t.Fatal("unknown key accepted")
	}
	if err := e.a.Apply(context.Background(), d); err != nil {
		t.Errorf("parse error repeated at the next boot: %v", err)
	}
}

func TestOnceStepMarkerFailureDoesNotRun(t *testing.T) {
	e := setup(t)
	// A state directory that is a file: no marker can be written.
	writeFile(t, filepath.Join(e.dir, "state"), "file")
	e.a.StateDir = "/state"
	err := e.a.Apply(context.Background(), data("id-1", "#!/bin/sh\necho hi\n"))
	mustContain(t, err, "user-data-script: marker:")
	for _, c := range e.run.calls {
		if strings.HasSuffix(c.name, "user-data.sh") {
			t.Error("script ran although its marker could not be written")
		}
	}
}

func TestFailureRecordWriteFailureReported(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	d := data("id-1", "#!/bin/sh\nexit 1\n")
	// The marker is written, then the failure record is blocked by a directory
	// of the same name.
	if err := os.MkdirAll(filepath.Join(e.dir, "var/lib/guest-init/id-1/user-data-script.failed"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.run.fail = filepath.Join(e.dir, "var/lib/guest-init/id-1/user-data.sh")
	mustContain(t, e.a.Apply(context.Background(), d), "user-data-script: failure record:")
}

func TestHostKeysNotRegeneratedWhenRestartFails(t *testing.T) {
	e := setup(t)
	lr := &liveRunner{dir: e.dir}
	e.a.Runner = lr
	e.a.Live = true
	e.a.Platform.SetHostname = func(string) error { return nil }
	fail := true
	restarts := 0
	e.a.Platform.RestartSSHD = func(context.Context, func(context.Context, string, ...string) error) error {
		restarts++
		if fail {
			return errors.New("rcctl failed")
		}
		return nil
	}
	d := data("id-1", "")
	mustContain(t, e.a.Apply(context.Background(), d), "hostkeys-announce: restarting sshd: rcctl failed")
	keysAfterFirst := read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub"))
	fail = false
	if err := e.a.Apply(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if lr.count("ssh-keygen") != 1 {
		t.Errorf("host keys regenerated: %d ssh-keygen runs", lr.count("ssh-keygen"))
	}
	if restarts != 2 {
		t.Errorf("restart not retried: %d", restarts)
	}
	if read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub")) != keysAfterFirst {
		t.Error("host key changed")
	}
	// Third boot: everything is done.
	if err := e.a.Apply(context.Background(), d); err != nil || restarts != 2 {
		t.Errorf("third boot: err=%v restarts=%d", err, restarts)
	}
}

func TestAnnounceFailureDoesNotRegenerate(t *testing.T) {
	e := setup(t)
	d := data("id-1", "")
	// ssh-keygen "succeeds" but leaves no usable public key: announcing fails.
	e.a.Runner = runnerFunc(func(_ context.Context, name string, _ ...string) error {
		e.run.calls = append(e.run.calls, call{name: name})
		return nil
	})
	mustContain(t, e.a.Apply(context.Background(), d), "hostkeys-announce:")
	_ = e.a.Apply(context.Background(), d)
	if e.run.count("ssh-keygen") != 1 {
		t.Errorf("ssh-keygen ran %d times", e.run.count("ssh-keygen"))
	}
}

type runnerFunc func(context.Context, string, ...string) error

func (f runnerFunc) Run(ctx context.Context, n string, a ...string) error { return f(ctx, n, a...) }

func TestPrefixWriter(t *testing.T) {
	var out bytes.Buffer
	w := NewPrefixWriter(&out, "P: ")
	w.Write([]byte("-----BEGIN SSH HOST KEY KEYS-----\nssh-ed25519 AAAA\n-----END SSH HOST KEY KEYS-----"))
	w.Write([]byte(" tail\r-----BEGIN SSH HOST KEY KEYS-----\r\n\nlast"))
	w.Flush()
	w.Flush()
	want := "P: -----BEGIN SSH HOST KEY KEYS-----\nP: ssh-ed25519 AAAA\nP: -----END SSH HOST KEY KEYS----- tail\n" +
		"P: -----BEGIN SSH HOST KEY KEYS-----\nP: \nP: last\n"
	if out.String() != want {
		t.Errorf("got %q\nwant %q", out.String(), want)
	}
	for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if !strings.HasPrefix(l, "P: ") {
			t.Errorf("unprefixed line %q", l)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestPrefixWriterError(t *testing.T) {
	if _, err := NewPrefixWriter(failWriter{}, "P: ").Write([]byte("x")); err == nil {
		t.Error("write error lost")
	}
}

// A script that prints a fake host key block must not produce a line that
// begins with the marker.
func TestExecRunnerPrefixesChildOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	var out bytes.Buffer
	err := ExecRunner{Out: &out, LogDir: t.TempDir()}.Run(context.Background(), "/bin/sh", "-c",
		"echo '-----BEGIN SSH HOST KEY KEYS-----'; echo 'ssh-ed25519 FORGED' >&2; printf '%s' '-----END SSH HOST KEY KEYS-----'")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if !strings.HasPrefix(l, "guest-init: [sh] ") {
			t.Errorf("unprefixed child line %q in\n%s", l, out.String())
		}
		if strings.HasPrefix(l, HostKeysBegin) || strings.HasPrefix(l, HostKeysEnd) {
			t.Errorf("child forged a marker line: %q", l)
		}
	}
	if strings.Count(out.String(), "\n") != 3 {
		t.Errorf("output %q", out.String())
	}
}

// The take-over of root's authorized_keys: home/u/.ssh -> ../../root/.ssh.
func TestSymlinkedSSHDirRefused(t *testing.T) {
	e := setup(t)
	rootSSH := filepath.Join(e.dir, "root/.ssh")
	if err := os.MkdirAll(rootSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(rootSSH, "authorized_keys"), "ROOT-ORIGINAL\n")
	if err := os.Symlink("../../root/.ssh", filepath.Join(e.dir, "home/openbsd/.ssh")); err != nil {
		t.Skip(err)
	}
	err := e.a.installKeys("openbsd", []string{key1})
	if !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("error = %v, want ErrSymlink", err)
	}
	if got := read(t, filepath.Join(rootSSH, "authorized_keys")); got != "ROOT-ORIGINAL\n" {
		t.Errorf("root's authorized_keys was written through the link: %q", got)
	}
	// Through the whole step, too.
	if err := e.a.Apply(context.Background(), data("id-1", "")); err == nil {
		t.Error("authkeys step did not report the refusal")
	}
	if got := read(t, filepath.Join(rootSSH, "authorized_keys")); got != "ROOT-ORIGINAL\n" {
		t.Errorf("root's authorized_keys changed: %q", got)
	}
}

func TestSymlinkedHomeAndFileRefused(t *testing.T) {
	e := setup(t)
	if err := os.MkdirAll(filepath.Join(e.dir, "elsewhere/.ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Skip(err)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("symlinked home: %v", err)
	}
	if err := os.Remove(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.dir, "home/openbsd/.ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.dir, "target"), "T\n")
	if err := os.Symlink("../../../target", filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); err != nil {
		t.Skip(err)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("symlinked authorized_keys: %v", err)
	}
	if read(t, filepath.Join(e.dir, "target")) != "T\n" {
		t.Error("target written through the link")
	}
}

func TestNoSymlinksLstatError(t *testing.T) {
	e := setup(t)
	// A path the confinement refuses is an error, not "absent".
	mustContain(t, e.a.noSymlinks("/home/openbsd/../x", "/home/openbsd/../x/y"), "..")
	// A regular file where a directory is expected is left to the caller.
	writeFile(t, filepath.Join(e.dir, "home/openbsd/.ssh"), "file")
	if err := e.a.noSymlinks("/home/openbsd", "/home/openbsd/.ssh/authorized_keys"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingHomeCreated(t *testing.T) {
	e := setup(t)
	if err := os.RemoveAll(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(e.dir, "home/openbsd"))
	if err != nil || (unixPerms() && st.Mode().Perm() != 0o755) { // Windows ACL step lifts the mode check
		t.Fatalf("home: %v %v", st, err)
	}
	if st, _ := os.Stat(filepath.Join(e.dir, "home/openbsd/.ssh")); unixPerms() && st.Mode().Perm() != 0o700 {
		t.Errorf(".ssh mode %v", st.Mode())
	}
}

func TestMissingHomeChownedWhenRoot(t *testing.T) {
	skipUnixPerms(t)
	skipRoot(t)
	e := setup(t)
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
	if err := os.RemoveAll(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid()+1)+":"+strconv.Itoa(os.Getgid()+1)+"::/home/openbsd:/bin/sh\n")
	// An unprivileged chown is refused: the failure on the HOME is reported.
	if err := e.a.installKeys("u", []string{key1}); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("error = %v, want EPERM", err)
	}
	// ...and nothing below the home was attempted after it.
	if _, err := os.Lstat(filepath.Join(e.dir, "home/openbsd/.ssh")); err == nil {
		t.Error(".ssh was created after the home chown failed")
	}
}

func TestHomeCreateError(t *testing.T) {
	e := setup(t)
	writeFile(t, filepath.Join(e.dir, "home/file"), "x")
	passwd(t, e, "u:x:1:1::/home/file/u:/bin/sh\n")
	if err := e.a.installKeys("u", []string{key1}); err == nil {
		t.Fatal("home below a file accepted")
	}
}

// Nothing is created through a symlinked home: the check comes BEFORE the mkdir.
func TestSymlinkedHomeCreatesNothing(t *testing.T) {
	e := setup(t)
	if err := os.MkdirAll(filepath.Join(e.dir, "elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Skip(err)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.dir, "elsewhere/.ssh")); err == nil {
		t.Error(".ssh was created through the symlinked home")
	}
}

// The window between the mkdir and the write: a link planted there is refused.
func TestSymlinkPlantedAfterMkdirRefused(t *testing.T) {
	e := setup(t)
	if err := os.MkdirAll(filepath.Join(e.dir, "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.a.betweenChecks = func() {
		ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
		os.Remove(ssh)
		os.Symlink("../../victim", ssh)
	}
	if err := e.a.installKeys("openbsd", []string{key1}); !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("error = %v, want ErrSymlink", err)
	}
	if _, err := os.Lstat(filepath.Join(e.dir, "victim/authorized_keys")); err == nil {
		t.Error("written through the planted link")
	}
}

func TestNoSymlinksWalk(t *testing.T) {
	e := setup(t)
	// from == p: only from is looked at.
	if err := e.a.noSymlinks("/home/openbsd", "/home/openbsd"); err != nil {
		t.Fatal(err)
	}
	// A link in the MIDDLE of the walk is found, not only at the ends.
	if err := os.MkdirAll(filepath.Join(e.dir, "x/real/c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(e.dir, "x/link")); err != nil {
		t.Skip(err)
	}
	if err := e.a.noSymlinks("/x", "/x/link/c"); !errors.Is(err, confine.ErrSymlink) {
		t.Fatalf("middle link: %v", err)
	}
	if err := e.a.noSymlinks("/x", "/x/real/c"); err != nil {
		t.Fatal(err)
	}
}

func TestHomeMkdirErrorReported(t *testing.T) {
	skipUnixPerms(t)
	skipRoot(t)
	e := setup(t)
	if err := os.Chmod(filepath.Join(e.dir, "home"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(e.dir, "home"), 0o755) })
	passwd(t, e, "u:x:1:1::/home/newuser:/bin/sh\n")
	err := e.a.installKeys("u", []string{key1})
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("error = %v, want EACCES", err)
	}
	mustContain(t, err, "create home /home/newuser")
}

func TestOneInvalidMetadataKeyDoesNotBlockOthers(t *testing.T) {
	e := setup(t)
	d := data("id-1", "")
	d.Meta.PublicKeys = map[string]string{"a": "garbage", "b": key1}
	mustContain(t, e.a.authKeys(d, nil), "metadata key skipped:")
	if got := read(t, filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); got != key1+"\n" {
		t.Errorf("authorized_keys = %q", got)
	}
}
