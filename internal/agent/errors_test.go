package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
)

func skipRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission failures cannot be provoked as root")
	}
}

// readOnly makes dir unwritable until the test ends.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	skipRoot(t)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// liveRunner is fakeRunner for a Live agent: ssh-keygen -A has no -f there,
// so the root is added to keep the fake keys inside the test directory.
type liveRunner struct {
	fakeRunner
	dir string
}

func (l *liveRunner) Run(ctx context.Context, name string, args ...string) error {
	if name == "ssh-keygen" {
		args = append(append([]string{}, args...), "-f", l.dir)
	}
	return l.fakeRunner.Run(ctx, name, args...)
}

func mustContain(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

func TestMarkerWriteFailureIsReported(t *testing.T) {
	e := setup(t)
	writeFile(t, filepath.Join(e.dir, "state"), "i am a file")
	e.a.StateDir = "/state"
	err := e.a.Apply(context.Background(), data("id-1", ""))
	mustContain(t, err, "hostname: marker:")
	if strings.Contains(e.out.String(), "hostname: done") {
		t.Errorf("a step whose marker failed was logged done:\n%s", e.out.String())
	}
}

func TestHostnameEmptyIsNoop(t *testing.T) {
	e := setup(t)
	d := data("id-1", "")
	d.Meta.Hostname = ""
	if err := e.a.hostname(d, nil); err != nil {
		t.Fatalf("empty hostname must be skipped, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "etc/myname")); err == nil {
		t.Error("hostname file written for an empty name")
	}
}

func TestHostnameFileWriteError(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	e.a.Platform.HostnameFile = "/etc/passwd/myname"
	var set string
	e.a.Live = true
	e.a.Platform.SetHostname = func(n string) error { set = n; return nil }
	err := e.a.hostname(data("id-1", ""), nil)
	if err == nil || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("error = %v, want ENOTDIR", err)
	}
	if set != "" {
		t.Errorf("SetHostname called (%q) although persisting failed", set)
	}
}

func TestLiveHostnameIsSet(t *testing.T) {
	e := setup(t)
	var set string
	e.a.Live = true
	e.a.Platform.SetHostname = func(n string) error { set = n; return nil }
	if err := e.a.hostname(data("id-1", ""), nil); err != nil {
		t.Fatal(err)
	}
	if set != "vm1" {
		t.Errorf("SetHostname got %q, want vm1", set)
	}
	boom := errors.New("sethostname failed")
	e.a.Platform.SetHostname = func(string) error { return boom }
	if err := e.a.hostname(data("id-1", ""), nil); !errors.Is(err, boom) {
		t.Errorf("SetHostname error lost: %v", err)
	}
	// Not live: never called.
	e.a.Live = false
	set = ""
	e.a.Platform.SetHostname = func(n string) error { set = n; return nil }
	if err := e.a.hostname(data("id-1", ""), nil); err != nil || set != "" {
		t.Errorf("non-live: err=%v set=%q", err, set)
	}
}

func TestHostKeysReadDirError(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	if err := os.RemoveAll(filepath.Join(e.dir, "etc/ssh")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.dir, "etc/ssh"), "a file, not a directory")
	err := e.a.hostKeys(context.Background())
	// Opening a regular file succeeds everywhere; reading it as a directory
	// fails with ENOTDIR on Linux and macOS, but OpenBSD's getdents(2) answers
	// EINVAL ("readdirent …: invalid argument", seen on the openbsd lane).
	want := syscall.ENOTDIR
	if runtime.GOOS == "openbsd" {
		want = syscall.EINVAL
	}
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
	if len(e.run.calls) != 0 {
		t.Errorf("ssh-keygen ran although /etc/ssh is unreadable: %v", e.run.calls)
	}
}

func TestHostKeysMissingDirTolerated(t *testing.T) {
	e := setup(t)
	if err := os.RemoveAll(filepath.Join(e.dir, "etc/ssh")); err != nil {
		t.Fatal(err)
	}
	if err := e.a.hostKeys(context.Background()); err != nil {
		t.Fatalf("a missing /etc/ssh must be tolerated: %v", err)
	}
	if e.run.count("ssh-keygen") != 1 {
		t.Errorf("calls %v", e.run.calls)
	}
}

func TestHostKeysRemoveError(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	readOnly(t, filepath.Join(e.dir, "etc/ssh"))
	err := e.a.hostKeys(context.Background())
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("error = %v, want EACCES", err)
	}
	if len(e.run.calls) != 0 {
		t.Errorf("ssh-keygen ran after a failed removal: %v", e.run.calls)
	}
}

func TestHostKeysKeygenError(t *testing.T) {
	e := setup(t)
	e.run.fail = "ssh-keygen"
	err := e.a.hostKeys(context.Background())
	mustContain(t, err, "ssh-keygen: boom")
	if e.console.Len() != 0 {
		t.Errorf("keys announced after ssh-keygen failed:\n%s", e.console.String())
	}
}

func TestHostKeysLive(t *testing.T) {
	e := setup(t)
	lr := &liveRunner{dir: e.dir}
	e.a.Runner = lr
	e.a.Live = true
	restarts := 0
	e.a.Platform.RestartSSHD = func(ctx context.Context, run func(context.Context, string, ...string) error) error {
		restarts++
		return run(ctx, "rcctl", "restart", "sshd")
	}
	if err := e.a.hostKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	if args := lr.calls[0].args; len(args) != 3 || args[0] != "-A" {
		t.Errorf("live ssh-keygen args %v", args)
	}
	if restarts != 0 {
		t.Error("generating the keys restarted sshd")
	}
	if err := e.a.publishHostKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 || lr.count("rcctl") != 1 {
		t.Errorf("restarts=%d calls=%v", restarts, lr.calls)
	}
	e.a.Platform.RestartSSHD = func(context.Context, func(context.Context, string, ...string) error) error {
		return errors.New("no rcctl")
	}
	mustContain(t, e.a.publishHostKeys(context.Background()), "restarting sshd: no rcctl")
}

func TestAnnounceReadDirError(t *testing.T) {
	e := setup(t)
	if err := os.RemoveAll(filepath.Join(e.dir, "etc/ssh")); err != nil {
		t.Fatal(err)
	}
	err := e.a.announceHostKeys()
	if !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "no host key") {
		t.Fatalf("error = %v, want the ReadDir error", err)
	}
}

func TestAnnounceReadFileError(t *testing.T) {
	e := setup(t)
	// 16384 is the cap: one byte more is refused, not skipped.
	writeFile(t, filepath.Join(e.dir, "etc/ssh/ssh_host_big_key.pub"), strings.Repeat("x", 16385))
	writeFile(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub"), hostPub+"\n")
	err := e.a.announceHostKeys()
	if !errors.Is(err, confine.ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
}

func TestAnnounceNoUsableKey(t *testing.T) {
	e := setup(t)
	writeFile(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub"), "garbage\n")
	writeFile(t, filepath.Join(e.dir, "etc/ssh/ssh_host_dsa_key.pub"), "ssh-dss AAAA x\n")
	writeFile(t, filepath.Join(e.dir, "etc/ssh/ssh_host_rsa_key.pub"), "ssh-rsa !!!notbase64 x\n")
	err := e.a.announceHostKeys()
	mustContain(t, err, "no host key public files after ssh-keygen -A")
	if e.console.Len() != 0 {
		t.Errorf("console not empty:\n%s", e.console.String())
	}
}

func passwd(t *testing.T, e *env, lines string) {
	t.Helper()
	writeFile(t, filepath.Join(e.dir, "etc/passwd"), lines)
}

func TestLookupPasswdMissing(t *testing.T) {
	e := setup(t)
	if err := os.Remove(filepath.Join(e.dir, "etc/passwd")); err != nil {
		t.Fatal(err)
	}
	_, err := e.a.lookup("openbsd")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want the ReadFile error", err)
	}
}

func TestLookupMalformed(t *testing.T) {
	for name, line := range map[string]string{
		"uid": "u:x:abc:1000::/home/u:/bin/sh\n",
		"gid": "u:x:1000:abc::/home/u:/bin/sh\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			passwd(t, e, line)
			acc, err := e.a.lookup("u")
			if err == nil {
				t.Fatalf("accepted %q as %+v", line, acc)
			}
			mustContain(t, err, `passwd entry of "u" is malformed`)
		})
	}
}

func TestLookupHomeRefused(t *testing.T) {
	for name, home := range map[string]string{
		"root":     "/",
		"relative": "home/u",
		"dotdot":   "/home/../etc",
		"empty":    "",
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			passwd(t, e, "u:x:1000:1000::"+home+":/bin/sh\n")
			acc, err := e.a.lookup("u")
			if err == nil {
				t.Fatalf("home %q accepted: %+v", home, acc)
			}
			mustContain(t, err, "is not usable")
		})
	}
	e := setup(t)
	acc, err := e.a.lookup("openbsd")
	if err != nil || acc.home != "/home/openbsd" || acc.uid != 1000 || acc.gid != 1000 {
		t.Errorf("good entry: %+v, %v", acc, err)
	}
}

func TestMetadataKeyInvalid(t *testing.T) {
	e := setup(t)
	d := data("id-1", "")
	d.Meta.PublicKeys = map[string]string{"k": "not a key at all"}
	err := e.a.authKeys(d, nil)
	mustContain(t, err, "metadata key skipped:")
	if _, err := os.Stat(filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); err == nil {
		t.Error("invalid key was installed")
	}
	d.Meta.PublicKeys = nil
	d.Meta.Keys = []datasource.Key{{Data: "also not a key"}}
	mustContain(t, e.a.authKeys(d, nil), "metadata key skipped:")
}

func TestInstallKeysMkdirError(t *testing.T) {
	e := setup(t)
	writeFile(t, filepath.Join(e.dir, "home/openbsd/.ssh"), "a file")
	err := e.a.installKeys("openbsd", []string{key1})
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "mkdirat" {
		t.Fatalf("error = %#v, want the mkdir PathError", err)
	}
}

func TestInstallKeysReadError(t *testing.T) {
	e := setup(t)
	ak := filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")
	writeFile(t, ak, strings.Repeat("a", 1<<20+1))
	err := e.a.installKeys("openbsd", []string{key1})
	if !errors.Is(err, confine.ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
	if got := read(t, ak); len(got) != 1<<20+1 {
		t.Errorf("authorized_keys was overwritten (%d bytes)", len(got))
	}
}

func TestInstallKeysWriteError(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	skipRoot(t)
	if err := os.Chmod(ssh, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ssh, 0o700) })
	err := e.a.installKeys("openbsd", []string{key1})
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("error = %v, want EACCES", err)
	}
}

func TestInstallKeysChownError(t *testing.T) {
	skipUnixPerms(t)
	skipRoot(t)
	e := setup(t)
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
	// Not our uid: an unprivileged chown must be refused, and reported.
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid()+1)+":"+strconv.Itoa(os.Getgid()+1)+"::/home/openbsd:/bin/sh\n")
	err := e.a.installKeys("u", []string{key1})
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("error = %v, want EPERM", err)
	}
	// Not root: no chown attempted, so the same entry succeeds.
	geteuid = func() int { return 1000 }
	if err := e.a.installKeys("u", []string{key1}); err != nil {
		t.Fatalf("chown attempted although not root: %v", err)
	}
}

func TestRuncmdErrorIndex(t *testing.T) {
	e := setup(t)
	cc := "#guest-init\nrun = [[\"true\"], [\"touch\", \"/x\"], [\"never\"]]\n"
	d := data("id-1", cc)
	e.run.fail = "touch"
	err := e.a.Apply(context.Background(), d)
	mustContain(t, err, "config: run[1]: boom")
	if e.run.count("never") != 0 {
		t.Error("run continued after a failure")
	}
	// User code is marked BEFORE it runs and the failure is recorded.
	if _, err := os.Stat(filepath.Join(e.dir, "var/lib/guest-init/id-1/config")); err != nil {
		t.Error("config not marked")
	}
	mustContain(t, errors.New(read(t, filepath.Join(e.dir, "var/lib/guest-init/id-1/config.failed"))), "run[1]: boom")

	e = setup(t)
	e.run.fail = "echo"
	err = e.a.Apply(context.Background(), data("id-2", "#guest-init\nrun = [[\"echo\", \"hi\"]]\n"))
	mustContain(t, err, "run[0]: boom")
}

// A document that cannot be evaluated (here an evaluation bomb) costs the
// config step alone: the hostname, the host keys and the authorized_keys,
// which come from the metadata, are still applied; the failure is recorded
// once, and a later boot does not evaluate the document again.
func TestBrokenDocumentDoesNotStopMetadataSteps(t *testing.T) {
	for name, doc := range map[string]string{
		"bomb":   "#guest-init\nhostname = format(\"%200000000s\", \"\")\n",
		"syntax": "#guest-init\nhostname = = \n",
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			err := e.a.Apply(context.Background(), data("id-1", doc))
			mustContain(t, err, "config:")
			if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "vm1\n" {
				t.Errorf("myname = %q, want the metadata hostname", got)
			}
			if got := read(t, filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); got != key1+"\n" {
				t.Errorf("authorized_keys = %q", got)
			}
			if _, err := os.Stat(filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub")); err != nil {
				t.Errorf("host keys: %v", err)
			}
			st := filepath.Join(e.dir, "var/lib/guest-init/id-1")
			if read(t, filepath.Join(st, "config.failed")) == "" {
				t.Error("empty failure record")
			}
			// Next boot: every step done, the failure is not replayed, and the
			// document is not evaluated again.
			calls := 0
			old := parseConfig
			parseConfig = func(b []byte, d *datasource.Data) (*config.Config, error) {
				calls++
				return old(b, d)
			}
			t.Cleanup(func() { parseConfig = old })
			if err := e.a.Apply(context.Background(), data("id-1", doc)); err != nil {
				t.Fatalf("second boot: %v", err)
			}
			if calls != 0 {
				t.Errorf("the document was evaluated %d times at the second boot", calls)
			}
		})
	}
}

func TestRunScriptAbsError(t *testing.T) {
	e := setup(t)
	boom := errors.New("abs failed")
	old := rootAbs
	rootAbs = func(*confine.Root, string) (string, error) { return "", boom }
	t.Cleanup(func() { rootAbs = old })
	err := e.a.runScript(context.Background(), "id-1", []byte("#!/bin/sh\n"))
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the Abs error", err)
	}
	if len(e.run.calls) != 0 {
		t.Errorf("an empty program was run: %v", e.run.calls)
	}
}

func TestRunScriptWriteError(t *testing.T) {
	e := setup(t)
	writeFile(t, filepath.Join(e.dir, "state"), "a file")
	e.a.StateDir = "/state"
	err := e.a.runScript(context.Background(), "id-1", []byte("#!/bin/sh\n"))
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("error = %v, want ENOTDIR", err)
	}
	if len(e.run.calls) != 0 {
		t.Errorf("script ran although it could not be written: %v", e.run.calls)
	}
}
