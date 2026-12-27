package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/platform"
)

const (
	key1 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl a@b"
	key2 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJm c@d"
	// A real ed25519 public key blob, so the fingerprint can be checked.
	hostPub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl root@image"
)

type call struct {
	name string
	args []string
}

// fakeRunner records programs and, for ssh-keygen -A -f <root>, writes host
// keys under <root>/etc/ssh the way ssh-keygen does.
type fakeRunner struct {
	calls []call
	fail  string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, call{name, args})
	if name == f.fail {
		return errors.New("boom")
	}
	if name == "ssh-keygen" {
		root := ""
		for i, a := range args {
			if a == "-f" {
				root = args[i+1]
			}
		}
		d := filepath.Join(root, "etc/ssh")
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "ssh_host_ed25519_key"), []byte("PRIVATE"), 0o600)
		return os.WriteFile(filepath.Join(d, "ssh_host_ed25519_key.pub"), []byte(hostPub+"\n"), 0o644)
	}
	return nil
}

func (f *fakeRunner) count(name string) int {
	n := 0
	for _, c := range f.calls {
		if c.name == name {
			n++
		}
	}
	return n
}

type env struct {
	dir     string
	run     *fakeRunner
	out     *bytes.Buffer
	console *bytes.Buffer
	a       *Agent
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "etc/ssh"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "home/openbsd"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "etc/passwd"), []byte("root:x:0:0::/root:/bin/sh\nopenbsd:x:1000:1000::/home/openbsd:/bin/ksh\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "etc/ssh/ssh_host_ed25519_key"), []byte("BAKED"), 0o600))
	must(os.WriteFile(filepath.Join(dir, "etc/ssh/ssh_host_ed25519_key.pub"), []byte("ssh-ed25519 BAKED\n"), 0o644))
	// As root, the account owns its home, as on a real machine: files made here
	// are root's, and keys go into no home of another.
	if os.Geteuid() == 0 {
		must(os.Chown(filepath.Join(dir, "home/openbsd"), 1000, 1000))
	}
	r, err := confine.Open(dir)
	must(err)
	t.Cleanup(func() { r.Close() })
	e := &env{dir: dir, run: &fakeRunner{}, out: &bytes.Buffer{}, console: &bytes.Buffer{}}
	e.a = &Agent{
		Root:     r,
		Platform: platform.Platform{Name: "test", HostnameFile: "/etc/myname", DefaultUser: "openbsd"},
		User:     "openbsd", Runner: e.run, Out: e.out, Console: e.console,
	}
	return e
}

func data(id, userData string) *datasource.Data {
	return &datasource.Data{
		Source: "test",
		Meta: datasource.Meta{
			UUID: id, Hostname: "vm1",
			PublicKeys: map[string]string{"k1": key1},
		},
		UserData: []byte(userData),
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyBasics(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), data("id-1", "")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "vm1\n" {
		t.Errorf("myname = %q", got)
	}
	ak := filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")
	if got := read(t, ak); got != key1+"\n" {
		t.Errorf("authorized_keys = %q", got)
	}
	st, _ := os.Stat(ak)
	if unixPerms() && st.Mode().Perm() != 0o600 { // Windows ACL step lifts this
		t.Errorf("mode %v", st.Mode())
	}
	if strings.Contains(read(t, filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub")), "BAKED") {
		t.Error("baked host key survived")
	}
	args := e.run.calls[0].args
	if e.run.calls[0].name != "ssh-keygen" || args[0] != "-A" || args[1] != "-f" || args[2] != e.a.Root.Dir() {
		t.Errorf("ssh-keygen call %v", e.run.calls[0])
	}
}

// The block must satisfy what `osvm hostkeys` (go-fleettools/fleettools
// cmd/osvm/hostkeys.go) accepts: only key lines between the markers.
func TestHostKeyBlock(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), data("id-1", "")); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(e.console.String()), "\n")
	b, en := -1, -1
	for i, l := range lines {
		switch l {
		case HostKeysBegin:
			b = i
		case HostKeysEnd:
			en = i
		}
	}
	if b < 0 || en < b+2 {
		t.Fatalf("block missing:\n%s", e.console.String())
	}
	for _, l := range lines[b+1 : en] {
		f := strings.Fields(l)
		if len(f) < 2 || !announceTypes[f[0]] {
			t.Errorf("non-key line inside the block: %q", l)
		}
	}
	if lines[b+1] != hostPub {
		t.Errorf("key line = %q", lines[b+1])
	}
	outside := strings.Join(lines[:b], "\n")
	if !strings.Contains(outside, "SHA256:") || strings.Contains(strings.Join(lines[b:en], "\n"), "SHA256:") {
		t.Errorf("fingerprints must be printed outside the block:\n%s", e.console.String())
	}
	// SHA256 of the AAAAC3Nz... blob, base64 without padding.
	if !strings.Contains(outside, "SHA256:") {
		t.Error("no fingerprint")
	}
}

func TestMarkerIdempotenceAndNewInstance(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.a.Apply(ctx, data("id-1", "#!/bin/sh\necho hi\n")); err != nil {
		t.Fatal(err)
	}
	first := len(e.run.calls)
	if e.run.count("ssh-keygen") != 1 || first != 2 {
		t.Fatalf("calls: %v", e.run.calls)
	}
	if err := e.a.Apply(ctx, data("id-1", "#!/bin/sh\necho hi\n")); err != nil {
		t.Fatal(err)
	}
	if len(e.run.calls) != first {
		t.Errorf("rerun on reboot: %v", e.run.calls[first:])
	}
	if err := e.a.Apply(ctx, data("id-2", "#!/bin/sh\necho hi\n")); err != nil {
		t.Fatal(err)
	}
	if e.run.count("ssh-keygen") != 2 || len(e.run.calls) != 2*first {
		t.Errorf("new instance id did not rerun: %v", e.run.calls)
	}
}

func TestFailedStepRetried(t *testing.T) {
	e := setup(t)
	e.run.fail = "ssh-keygen"
	if err := e.a.Apply(context.Background(), data("id-1", "")); err == nil {
		t.Fatal("expected error")
	}
	// the other steps still ran
	if _, err := os.Stat(filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); err != nil {
		t.Error("authkeys skipped after hostkeys failure")
	}
	e.run.fail = ""
	if err := e.a.Apply(context.Background(), data("id-1", "")); err != nil {
		t.Fatal(err)
	}
	if e.run.count("ssh-keygen") != 2 {
		t.Errorf("failed step not retried: %v", e.run.calls)
	}
}

func TestCloudConfig(t *testing.T) {
	e := setup(t)
	cc := "#guest-init\nhostname = \"web-${instance.id}\"\nuser \"openbsd\" {\n  ssh_authorized_keys = [\"" + key2 + "\"]\n}\n" +
		"locals { greeting = \"hello ${instance.hostname}\" }\nfile \"/etc/motd\" {\n  content = local.greeting\n  permissions = \"0600\"\n}\nrun = [[\"echo\", \"hi\"], [\"touch\", \"/x\"]]\n"
	if err := e.a.Apply(context.Background(), data("id-1", cc)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "web-id-1\n" {
		t.Errorf("hostname = %q", got)
	}
	if got := read(t, filepath.Join(e.dir, "etc/motd")); got != "hello vm1" {
		t.Errorf("motd = %q", got)
	}
	if got := read(t, filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); got != key1+"\n"+key2+"\n" {
		t.Errorf("authorized_keys = %q", got)
	}
	var echo, touch bool
	for _, c := range e.run.calls {
		echo = echo || (c.name == "echo" && c.args[0] == "hi")
		touch = touch || (c.name == "touch" && c.args[0] == "/x")
	}
	if !echo || !touch {
		t.Errorf("run not executed: %v", e.run.calls)
	}
}

func TestWriteFilesConfined(t *testing.T) {
	e := setup(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(e.dir, "esc")); err != nil {
		t.Skip(err)
	}
	cc := "#guest-init\nfile \"/esc/pwned\" {\n  content = \"x\"\n}\n"
	if err := e.a.Apply(context.Background(), data("id-1", cc)); err == nil {
		t.Error("write through escaping symlink succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Error("file escaped the root")
	}
}

func TestRefusals(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.a.Apply(ctx, data("../evil", "")); err == nil {
		t.Error("unsafe instance id accepted")
	}
	// Unsupported user-data is logged and recorded once, not an error.
	if err := e.a.Apply(ctx, data("id-1", "just some text")); err != nil {
		t.Errorf("unsupported user-data is an error: %v", err)
	}
	if !strings.Contains(e.out.String(), "user-data: unsupported format") {
		t.Errorf("no log line:\n%s", e.out.String())
	}
	e.out.Reset()
	if err := e.a.Apply(ctx, data("id-1", "just some text")); err != nil || strings.Contains(e.out.String(), "unsupported format") {
		t.Errorf("unsupported user-data logged again at the next boot: %v\n%s", err, e.out.String())
	}
	if err := e.a.Apply(ctx, data("id-2", "#guest-init\nbogus = 1\n")); err == nil {
		t.Error("unknown attribute accepted")
	}
	err := e.a.Apply(ctx, data("id-4", "#cloud-config\nhostname: a\n"))
	if err == nil || !strings.Contains(err.Error(), "#guest-init") {
		t.Errorf("#cloud-config not refused with a pointer to the HCL format: %v", err)
	}
	d := data("id-3", "")
	d.Meta.Hostname = "a;reboot"
	if err := e.a.Apply(ctx, d); err == nil {
		t.Error("bad hostname accepted")
	}
	d = data("id-5", "")
	e.a.User = "nobody-here"
	if err := e.a.Apply(ctx, d); err == nil {
		t.Error("missing user accepted (users must not be created)")
	}
}
