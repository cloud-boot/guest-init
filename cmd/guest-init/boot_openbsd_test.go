package main

import (
	"bytes"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRealOpenBSDFirstBoot boots the built agent on the running system from a
// config drive directory: the whole Apply, not one step of it. It replaces the
// SSH host keys and restarts sshd, then puts the old keys back, so it runs only
// when asked (the OpenBSD VM of CI). GUESTINIT_BINARY is the agent to run.
func TestRealOpenBSDFirstBoot(t *testing.T) {
	bin := os.Getenv("GUESTINIT_BINARY")
	if bin == "" {
		t.Skip("set GUESTINIT_BINARY as root on a throwaway OpenBSD")
	}
	if os.Geteuid() != 0 {
		t.Fatal("not root")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	const (
		state = "/var/db/guest-init-boottest"
		motd  = "/var/db/gitboot.motd"
		ran   = "/var/db/gitboot.run"
		key   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl a@b"
	)
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	out := func(cmd string, args ...string) string {
		t.Helper()
		b, err := osexec.Command(cmd, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", cmd, args, err, b)
		}
		return strings.TrimSpace(string(b))
	}

	// Everything the boot changes is put back.
	saved := []string{"/etc/group", "/etc/doas.conf", "/etc/myname"}
	hostKeys, err := filepath.Glob("/etc/ssh/ssh_host_*")
	if err != nil || len(hostKeys) == 0 {
		t.Fatalf("host keys: %v %v", hostKeys, err)
	}
	saved = append(saved, hostKeys...)
	type kept struct {
		data []byte
		mode os.FileMode
	}
	old := map[string]kept{}
	for _, p := range saved {
		fi, err := os.Stat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		old[p] = kept{[]byte(read(p)), fi.Mode().Perm()}
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = osexec.Command("userdel", "-r", "gitboot").Run()
		_ = osexec.Command("userdel", "-r", "gitgone").Run()
		for _, p := range saved {
			k, ok := old[p]
			if !ok {
				_ = os.Remove(p)
				continue
			}
			if err := os.WriteFile(p, k.data, k.mode); err != nil {
				t.Errorf("restore %s: %v", p, err)
				continue
			}
			if err := os.Chmod(p, k.mode); err != nil {
				t.Errorf("restore %s: %v", p, err)
			}
		}
		_ = osexec.Command("hostname", hostname).Run()
		if b, err := osexec.Command("rcctl", "restart", "sshd").CombinedOutput(); err != nil {
			t.Errorf("restart sshd: %v: %s", err, b)
		}
		_ = os.RemoveAll(state)
		_ = os.Remove(motd)
		_ = os.Remove(ran)
	})

	// Rules that are there before the boot, one of them a deny of a user the
	// document then asks nopass for.
	mine := "permit persist :wheel\ndeny gitboot\n"
	if err := os.WriteFile("/etc/doas.conf", []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}

	boot := func(id, doc string) string {
		t.Helper()
		drive := t.TempDir()
		dir := filepath.Join(drive, "openstack", "latest")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		md, err := json.Marshal(map[string]string{"uuid": id})
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range map[string][]byte{"meta_data.json": md, "user_data": []byte("#guest-init\n" + doc)} {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var b bytes.Buffer
		cmd := osexec.Command(bin, "run", "--datasource", "configdrive", "--config-drive-dir", drive, "--state-dir", state)
		cmd.Stdout, cmd.Stderr = &b, &b
		if err := cmd.Run(); err != nil {
			t.Fatalf("boot %s: %v\n%s", id, err, b.String())
		}
		t.Logf("boot %s:\n%s", id, b.String())
		return b.String()
	}
	user := func(name, rest string) string {
		return "user \"" + name + "\" {\n" + rest + "}\n"
	}
	keys := "  ssh_authorized_keys = [\"" + key + "\"]\n"
	full := "  create = true\n  doas = \"nopass\"\n" + keys
	block := func(names ...string) string {
		s := "# BEGIN guest-init: managed block, rewritten at first boot\n"
		for _, n := range names {
			s += "permit nopass \"" + n + "\"\n"
		}
		return s + "# END guest-init\n"
	}
	doas := func(name string) (string, error) {
		b, err := osexec.Command("su", "-l", name, "-c", "doas -n /usr/bin/id -u").CombinedOutput()
		return strings.TrimSpace(string(b)), err
	}
	field := func(p, name string, i int) string {
		t.Helper()
		for _, l := range strings.Split(read(p), "\n") {
			if f := strings.Split(l, ":"); f[0] == name && len(f) > i {
				return f[i]
			}
		}
		t.Fatalf("no %s in %s", name, p)
		return ""
	}

	// First boot: two new users, and an account the system already has.
	nobodyShell := field("/etc/passwd", "nobody", 6)
	nobodyHash := field("/etc/master.passwd", "nobody", 1)
	log := boot("gitboot-1", "hostname = \"gitboot-host\"\n"+
		user("gitboot", full)+
		user("gitgone", full)+
		user("nobody", "  create = true\n  groups = [\"operator\"]\n  shell = \"/bin/sh\"\n")+
		"file \""+motd+"\" {\n  content = \"hello ${instance.id}\\n\"\n}\n"+
		"run = [[\"sh\", \"-c\", \"id -un gitboot >"+ran+"\"]]\n")
	for _, want := range []string{"hostkeys: done", "users: done", "authkeys: done", "config: done", "BEGIN SSH HOST KEY KEYS"} {
		if !strings.Contains(log, want) {
			t.Errorf("first boot: no %q", want)
		}
	}
	if got, _ := os.Hostname(); got != "gitboot-host" {
		t.Errorf("hostname = %q", got)
	}
	if got := read(motd); got != "hello gitboot-1\n" {
		t.Errorf("file block = %q", got)
	}
	if got := read(ran); got != "gitboot\n" {
		t.Errorf("run block = %q", got)
	}
	const pub = "/etc/ssh/ssh_host_ed25519_key.pub"
	if read(pub) == string(old[pub].data) {
		t.Error("the host key was not regenerated")
	}
	out("rcctl", "check", "sshd")
	for _, n := range []string{"gitboot", "gitgone"} {
		if got := read("/home/" + n + "/.ssh/authorized_keys"); got != key+"\n" {
			t.Errorf("%s authorized_keys = %q", n, got)
		}
		if got, err := doas(n); err != nil || got != "0" {
			t.Errorf("doas as %s: %q %v", n, got, err)
		}
	}
	if got := read("/etc/doas.conf"); got != mine+block("gitboot", "gitgone") {
		t.Errorf("doas.conf = %q", got)
	}
	if got := field("/etc/passwd", "nobody", 6); got != nobodyShell {
		t.Errorf("shell of nobody = %q, was %q", got, nobodyShell)
	}
	if got := field("/etc/master.passwd", "nobody", 1); got != nobodyHash {
		t.Errorf("password field of nobody = %q", got)
	}
	if g := strings.Fields(out("id", "-Gn", "nobody")); !slices.Contains(g, "operator") {
		t.Errorf("groups of nobody = %q", g)
	}

	// A new instance whose document no longer has the block of gitgone: its
	// rule goes, its account and its key stay.
	boot("gitboot-2", user("gitboot", full))
	if got := read("/etc/doas.conf"); got != mine+block("gitboot") {
		t.Errorf("doas.conf after removal = %q", got)
	}
	if got, err := doas("gitgone"); err == nil {
		t.Errorf("gitgone still has doas: %q", got)
	}
	out("id", "gitgone")
	if got := read("/home/gitgone/.ssh/authorized_keys"); got != key+"\n" {
		t.Errorf("gitgone authorized_keys = %q", got)
	}

	// No block creates a user: the managed block is left as it is.
	boot("gitboot-3", user("gitboot", keys))
	if got := read("/etc/doas.conf"); got != mine+block("gitboot") {
		t.Errorf("doas.conf without create = %q", got)
	}

	// The same instance again: a changed document does nothing.
	log = boot("gitboot-3", user("gitboot", full)+user("gitlate", full))
	// The document is not even evaluated again, so there is no users step.
	if strings.Contains(log, "users: done") {
		t.Error("the users step ran again")
	}
	if strings.Contains(read("/etc/passwd"), "gitlate:") {
		_ = osexec.Command("userdel", "-r", "gitlate").Run()
		t.Error("gitlate was created at the same instance")
	}
}
