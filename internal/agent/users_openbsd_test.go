package agent

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/platform"
)

// TestRealOpenBSDUsers creates a user on the running system, with the real
// useradd(8), usermod(8) and doas(1). It changes the system, so it runs only
// when asked (the OpenBSD VM of CI). It calls the user and key steps alone:
// a whole Apply would replace the VM's host keys under the CI connection.
func TestRealOpenBSDUsers(t *testing.T) {
	if os.Getenv("GUESTINIT_REAL_USERS") != "1" {
		t.Skip("set GUESTINIT_REAL_USERS=1 as root on a throwaway OpenBSD")
	}
	if os.Geteuid() != 0 {
		t.Fatal("not root")
	}
	const name = "gitest"
	out := func(cmd string, args ...string) string {
		t.Helper()
		b, err := exec.Command(cmd, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", cmd, args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	file := func(p string) string {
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
	before := file("/etc/doas.conf")
	t.Cleanup(func() {
		_ = exec.Command("userdel", "-r", name).Run()
		if before == "" {
			_ = os.Remove("/etc/doas.conf")
		} else {
			_ = os.WriteFile("/etc/doas.conf", []byte(before), 0o600)
		}
	})

	root, err := confine.Open("/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	logs := &strings.Builder{}
	a := &Agent{
		Root: root, Platform: platform.Platform{Name: "openbsd", Users: platform.OpenBSDUsers()},
		// Without a log directory ExecRunner runs nothing.
		Runner: ExecRunner{Out: logs, LogDir: logDir(t)}, Out: logs, Live: true,
	}
	d := &datasource.Data{}
	parse := func(groups string) *config.Config {
		t.Helper()
		cc, err := config.Parse([]byte("#guest-init\nuser \""+name+"\" {\n  create = true\n  doas = \"nopass\"\n"+
			"  groups = ["+groups+"]\n  shell = \"/bin/sh\"\n  ssh_authorized_keys = [\""+key1+"\"]\n}\n"), d)
		if err != nil {
			t.Fatal(err)
		}
		return cc
	}
	apply := func(cc *config.Config) {
		t.Helper()
		if err := a.users(context.Background(), cc); err != nil {
			t.Fatalf("users: %v\n%s", err, logs)
		}
		if err := a.authKeys(d, cc); err != nil {
			t.Fatalf("authkeys: %v\n%s", err, logs)
		}
	}

	cc := parse(`"operator"`)
	apply(cc)

	if uid := out("id", "-u", name); uid == "0" {
		t.Error("uid 0")
	}
	if g := strings.Fields(out("id", "-Gn", name)); !slices.Contains(g, "operator") || slices.Contains(g, "wheel") {
		t.Errorf("groups = %q", g)
	}
	field := func(p string, i int) string {
		t.Helper()
		for _, l := range strings.Split(file(p), "\n") {
			if f := strings.Split(l, ":"); f[0] == name && len(f) > i {
				return f[i]
			}
		}
		t.Fatalf("no %s in %s", name, p)
		return ""
	}
	if s := field("/etc/passwd", 6); s != "/bin/sh" {
		t.Errorf("shell = %q", s)
	}
	if p := field("/etc/master.passwd", 1); p != "*************" {
		t.Errorf("password field = %q", p)
	}
	uid := out("id", "-u", name)
	for p, mode := range map[string]os.FileMode{"/home/" + name + "/.ssh": 0o700, "/home/" + name + "/.ssh/authorized_keys": 0o600} {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if fi.Mode().Perm() != mode || strconv.Itoa(int(st.Uid)) != uid {
			t.Errorf("%s: mode %v, uid %d", p, fi.Mode().Perm(), st.Uid)
		}
	}
	fi, err := os.Lstat("/etc/doas.conf")
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); fi.Mode().Perm() != 0o600 || st.Uid != 0 || st.Gid != 0 {
		t.Errorf("doas.conf: mode %v, owner %d:%d", fi.Mode().Perm(), st.Uid, st.Gid)
	}
	if !strings.HasPrefix(file("/etc/doas.conf"), before) {
		t.Error("existing doas rules were not kept")
	}
	out("doas", "-C", "/etc/doas.conf")
	if got := out("su", "-l", name, "-c", "doas /usr/bin/id -u"); got != "0" {
		t.Errorf("doas as %s printed %q", name, got)
	}

	files := []string{"/etc/passwd", "/etc/master.passwd", "/etc/group", "/etc/doas.conf", "/home/" + name + "/.ssh/authorized_keys"}
	var was []string
	for _, p := range files {
		was = append(was, file(p))
	}
	apply(cc)
	for i, p := range files {
		if file(p) != was[i] {
			t.Errorf("%s changed on the second run", p)
		}
	}

	// The account exists: a group asked for since is added, the others stay.
	apply(parse(`"operator", "wheel"`))
	if g := strings.Fields(out("id", "-Gn", name)); !slices.Contains(g, "operator") || !slices.Contains(g, "wheel") {
		t.Errorf("groups after = %q", g)
	}
}
