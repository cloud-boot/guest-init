//go:build openbsd || linux

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
)

// These tests need real root: the account's part is done by a process running
// as uid 1000, and ownership is read back from the file system. Run on a
// throwaway machine:
//
//	GUESTINIT_REAL_ROOT=1 go test -run Takeover ./internal/agent
const userID = 1000

type machine struct {
	*env
	home, victim string
}

// realMachine is a root-owned tree with a home of uid 1000 and, outside it on
// the same file system, a 0600 file of root.
func realMachine(t *testing.T) *machine {
	t.Helper()
	if os.Getenv("GUESTINIT_REAL_ROOT") != "1" || os.Geteuid() != 0 {
		t.Skip("needs root and GUESTINIT_REAL_ROOT=1")
	}
	e := setup(t)
	for p := e.dir; p != "/" && p != os.TempDir(); p = filepath.Dir(p) {
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := &machine{env: e, home: filepath.Join(e.dir, "home/openbsd"), victim: filepath.Join(e.dir, "secret")}
	if err := os.Chown(m.home, userID, userID); err != nil {
		t.Fatal(err)
	}
	writeFile(t, m.victim, "ROOT SECRET\n")
	if err := os.Chmod(m.victim, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

// asUser runs a shell command as the account.
func asUser(t *testing.T, script string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: userID, Gid: userID, Groups: []uint32{userID}}}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (m *machine) mustAsUser(t *testing.T, script string) {
	t.Helper()
	if out, err := asUser(t, script); err != nil {
		t.Fatalf("as the user: %s: %v: %s", script, err, out)
	}
}

// untouched fails unless the victim is still root's, 0600, with its content,
// and unreadable by the account.
func (m *machine) untouched(t *testing.T) {
	t.Helper()
	fi, err := os.Stat(m.victim)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid != 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("TAKEN: the root file is now uid %d, mode %v", st.Uid, fi.Mode().Perm())
	}
	if out, err := asUser(t, "cat "+m.victim); err == nil {
		t.Errorf("TAKEN: the user reads the root file: %q", out)
	}
}

// noCopy fails if the account can read the content of the root file from its
// authorized_keys.
func (m *machine) noCopy(t *testing.T) {
	t.Helper()
	if out, err := asUser(t, "grep 'ROOT SECRET' "+m.home+"/.ssh/authorized_keys"); err == nil {
		t.Errorf("TAKEN: the user reads a copy of the root file: %q", out)
	}
}

func TestTakeoverByHardLinkedKeys(t *testing.T) {
	m := realMachine(t)
	k := m.home + "/.ssh/authorized_keys"
	// The account already has its .ssh: in one root makes, it could swap nothing.
	m.mustAsUser(t, "mkdir -m 700 "+m.home+"/.ssh")
	m.a.afterWrite = func() { m.mustAsUser(t, "rm "+k+" && ln "+m.victim+" "+k) }
	t.Logf("installKeys: %v", m.a.installKeys("openbsd", []string{key1}))
	m.untouched(t)
}

func TestTakeoverByHardLinkedSSHDir(t *testing.T) {
	m := realMachine(t)
	d := m.home + "/.ssh"
	m.mustAsUser(t, "mkdir -m 700 "+d)
	m.a.afterWrite = func() {
		m.mustAsUser(t, "rm "+d+"/authorized_keys && rmdir "+d+" && ln "+m.victim+" "+d)
	}
	t.Logf("installKeys: %v", m.a.installKeys("openbsd", []string{key1}))
	m.untouched(t)
}

// No race: the link is there before guest-init runs.
func TestTakeoverByPlantedKeysLink(t *testing.T) {
	m := realMachine(t)
	d := m.home + "/.ssh"
	m.mustAsUser(t, "mkdir "+d+" && ln "+m.victim+" "+d+"/authorized_keys")
	t.Logf("installKeys: %v", m.a.installKeys("openbsd", []string{key1}))
	m.untouched(t)
	m.noCopy(t)
}

func TestTakeoverOfRootHomeByDaemon(t *testing.T) {
	m := realMachine(t)
	passwd(t, m.env, "daemon:*:1:1::/root:/sbin/nologin")
	ssh := filepath.Join(m.dir, "root/.ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Logf("installKeys: %v", m.a.installKeys("daemon", []string{key1}))
	for _, p := range []string{filepath.Dir(ssh), ssh, ssh + "/authorized_keys"} {
		fi, err := os.Stat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 {
			t.Errorf("TAKEN: %s is now uid %d", p, st.Uid)
		}
	}
	if b, err := os.ReadFile(ssh + "/authorized_keys"); err == nil {
		t.Errorf("TAKEN: a key for daemon is in root's authorized_keys: %q", b)
	}
}

// The account's link must not choose the directory a write_files entry of root
// lands in.
func TestTakeoverByWriteFilesLink(t *testing.T) {
	m := realMachine(t)
	m.mustAsUser(t, "ln -s ../../etc "+m.home+"/conf")
	cc := &config.Config{}
	cc.WriteFiles = []config.WriteFile{{Path: "/home/openbsd/conf/app.rc", Data: []byte("x\n"), Perm: 0o644}}
	t.Logf("applyConfig: %v", m.a.applyConfig(context.Background(), cc))
	if _, err := os.Stat(filepath.Join(m.dir, "etc/app.rc")); err == nil {
		t.Errorf("TAKEN: the file was written into etc")
	}
}

// Root's link /srv/www leads into the home, where the account replaces www by a
// link to etc: neither a write_files entry nor a new home may land there.
func TestTakeoverByLinkBehindARootLink(t *testing.T) {
	m := realMachine(t)
	if err := os.Mkdir(filepath.Join(m.dir, "srv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../home/openbsd/www", filepath.Join(m.dir, "srv/www")); err != nil {
		t.Fatal(err)
	}
	m.mustAsUser(t, "ln -s ../../etc "+m.home+"/www")
	cc := &config.Config{}
	cc.WriteFiles = []config.WriteFile{{Path: "/srv/www/evil", Data: []byte("x\n"), Perm: 0o644}}
	t.Logf("applyConfig: %v", m.a.applyConfig(context.Background(), cc))
	t.Logf("createHome: %v", m.a.createHome("/srv/www/evilhome", userID, userID))
	for _, p := range []string{"etc/evil", "etc/evilhome"} {
		if fi, err := os.Stat(filepath.Join(m.dir, p)); err == nil {
			t.Errorf("TAKEN: %s was made, uid %d", p, fi.Sys().(*syscall.Stat_t).Uid)
		}
	}
}
