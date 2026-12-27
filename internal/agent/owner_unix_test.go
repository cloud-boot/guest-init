//go:build unix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// fakeRoot makes the agent believe it runs as root. Ownership changes then go to
// the kernel as this user: to its own uid and to a group it is in.
func fakeRoot(t *testing.T) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
}

// otherGID returns a group of this process other than gid.
func otherGID(t *testing.T, gid int) int {
	t.Helper()
	gs, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g != gid {
			return g
		}
	}
	t.Skip("this user is in one group only")
	return 0
}

func gidOf(t *testing.T, p string) int {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return int(fi.Sys().(*syscall.Stat_t).Gid)
}

// victimAndUser makes a file of "someone else" and an account u whose group
// differs from the file's, so that a chown of the file shows.
func victimAndUser(t *testing.T, e *env) (victim string, gid int) {
	t.Helper()
	victim = filepath.Join(e.dir, "victim")
	writeFile(t, victim, "TOPSECRET\n")
	if err := os.Chown(victim, -1, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	gid = otherGID(t, os.Getgid())
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid())+":"+strconv.Itoa(gid)+"::/home/openbsd:/bin/sh\n")
	ourHome(t, e)
	return victim, gid
}

// A process of the user replaces authorized_keys, once written, by a hard link
// to a file of root: root must not give that file away.
func TestHardLinkAfterWriteIsNotGivenAway(t *testing.T) {
	e := setup(t)
	fakeRoot(t)
	victim, gid := victimAndUser(t, e)
	ak := filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")
	ran := false
	e.a.afterWrite = func() {
		ran = true
		if err := os.Remove(ak); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(victim, ak); err != nil {
			t.Fatal(err)
		}
	}
	err := e.a.installKeys("u", []string{key1})
	if !ran {
		t.Fatalf("the hook did not run: %v", err)
	}
	if got := gidOf(t, victim); got == gid {
		t.Errorf("the victim was given to the user's group (gid %d); error %v", got, err)
	}
}

// authorized_keys already a hard link to a file of root: root must not read it
// and copy the content into a file of the user.
func TestHardLinkedKeysAreNotRead(t *testing.T) {
	e := setup(t)
	fakeRoot(t)
	victim, _ := victimAndUser(t, e)
	ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
	if err := os.Mkdir(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	ak := filepath.Join(ssh, "authorized_keys")
	if err := os.Link(victim, ak); err != nil {
		t.Fatal(err)
	}
	err := e.a.installKeys("u", []string{key1})
	a, _ := os.Stat(ak)
	v, _ := os.Stat(victim)
	if !os.SameFile(a, v) {
		t.Errorf("the linked file was copied into a new one: %q", read(t, ak))
	}
	if err == nil || !strings.Contains(err.Error(), "links") {
		t.Errorf("error = %v, want a refusal of the link count", err)
	}
}

// An account whose home is not its own (daemon and /root on OpenBSD) gets no
// keys there.
func TestForeignHomeRefused(t *testing.T) {
	e := setup(t)
	fakeRoot(t)
	passwd(t, e, "daemon:x:"+strconv.Itoa(os.Getuid()+1)+":1::/root:/bin/sh\n")
	if err := os.Mkdir(filepath.Join(e.dir, "root"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := e.a.installKeys("daemon", []string{key1})
	if es, _ := os.ReadDir(filepath.Join(e.dir, "root")); len(es) != 0 {
		t.Errorf("written into a home of another account: %v", es)
	}
	if err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Errorf("error = %v, want a refusal of the owner", err)
	}
}

// reportOwner makes the agent see uid as the owner of the files at paths. A
// path is looked up when asked for, so it may not exist yet.
func reportOwner(t *testing.T, uid int, paths ...string) {
	t.Helper()
	old := fileOwner
	fileOwner = func(fi os.FileInfo) (int, bool) {
		for _, p := range paths {
			if o, err := os.Stat(p); err == nil && os.SameFile(o, fi) {
				return uid, true
			}
		}
		return old(fi)
	}
	t.Cleanup(func() { fileOwner = old })
}

// own makes the account u of this user and another of its groups.
func own(t *testing.T, e *env) (gid int, home string) {
	t.Helper()
	fakeRoot(t)
	gid = otherGID(t, os.Getgid())
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid())+":"+strconv.Itoa(gid)+"::/home/openbsd:/bin/sh\n")
	ourHome(t, e)
	return gid, filepath.Join(e.dir, "home/openbsd")
}

// ourHome gives the home to the user running the test, for an account of that
// uid: as root, setup gave it to another.
func ourHome(t *testing.T, e *env) {
	t.Helper()
	if err := os.Chown(filepath.Join(e.dir, "home/openbsd"), os.Getuid(), -1); err != nil {
		t.Fatal(err)
	}
}

func absent(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); err == nil {
		t.Errorf("%s was created", p)
	}
}

func refused(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
}

// A missing home and its .ssh are made and given to the account, as are the
// keys, when only root can change what is above the home.
func TestRootCreatesHomeAndGivesIt(t *testing.T) {
	e := setup(t)
	gid, home := own(t, e)
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(home, ".ssh")
	reportOwner(t, 0, e.dir, filepath.Join(e.dir, "home"), ssh)
	if err := e.a.installKeys("u", []string{key1}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{home, ssh, filepath.Join(ssh, "authorized_keys")} {
		if got := gidOf(t, p); got != gid {
			t.Errorf("%s: gid %d, want %d", p, got, gid)
		}
	}
}

// A home is not created below a directory another than root can change.
func TestHomeNotCreatedBelowAnUntrustedDirectory(t *testing.T) {
	for _, c := range []struct {
		name, want string
		rootOwns   []string
		mode       os.FileMode
	}{
		{"parent of another", "owned by uid", []string{"."}, 0o755},
		{"top of another", "owned by uid", []string{"home"}, 0o755},
		{"parent writable by others", "writable", []string{".", "home"}, 0o757},
		{"parent writable by its group", "writable", []string{".", "home"}, 0o775},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			_, home := own(t, e)
			if err := os.RemoveAll(home); err != nil {
				t.Fatal(err)
			}
			var owned []string
			for _, p := range c.rootOwns {
				owned = append(owned, filepath.Join(e.dir, p))
			}
			reportOwner(t, 0, owned...)
			if err := os.Chmod(filepath.Join(e.dir, "home"), c.mode); err != nil {
				t.Fatal(err)
			}
			refused(t, e.a.installKeys("u", []string{key1}), c.want)
			absent(t, home)
		})
	}
}

// A .ssh that is not the account's is left alone, unless it is root's and empty.
func TestForeignSSHDirRefused(t *testing.T) {
	for _, c := range []struct {
		name  string
		uid   int
		holds bool
	}{
		{"of a third account", os.Getuid() + 1, false},
		{"of root, not empty", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			gid, home := own(t, e)
			ssh := filepath.Join(home, ".ssh")
			if err := os.Mkdir(ssh, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(ssh, -1, os.Getgid()); err != nil {
				t.Fatal(err)
			}
			if c.holds {
				writeFile(t, filepath.Join(ssh, "config"), "x")
			}
			reportOwner(t, c.uid, ssh)
			refused(t, e.a.installKeys("u", []string{key1}), "owned by uid")
			absent(t, filepath.Join(ssh, "authorized_keys"))
			if gidOf(t, ssh) == gid {
				t.Error(".ssh was given away")
			}
		})
	}
}

// Keys of another owner are not copied into a file of the account, whatever
// the number of their links.
func TestForeignKeysNotRead(t *testing.T) {
	e := setup(t)
	_, home := own(t, e)
	ak := filepath.Join(home, ".ssh/authorized_keys")
	if err := os.Mkdir(filepath.Dir(ak), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ak, "TOPSECRET\n")
	reportOwner(t, 0, ak)
	refused(t, e.a.installKeys("u", []string{key1}), "owned by uid")
	if got := read(t, ak); got != "TOPSECRET\n" {
		t.Errorf("authorized_keys rewritten: %q", got)
	}
}

// An owner that cannot be read is a refusal.
func TestUnreadableOwnerRefused(t *testing.T) {
	e := setup(t)
	_, home := own(t, e)
	old := fileOwner
	fileOwner = func(os.FileInfo) (int, bool) { return 0, false }
	t.Cleanup(func() { fileOwner = old })
	refused(t, e.a.installKeys("u", []string{key1}), "cannot read its owner")
	absent(t, filepath.Join(home, ".ssh"))
}

func TestInstallKeysChownError(t *testing.T) {
	skipUnixPerms(t)
	skipRoot(t)
	e := setup(t)
	fakeRoot(t)
	// Not our uid: an unprivileged chown must be refused, and reported.
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid()+1)+":"+strconv.Itoa(os.Getgid()+1)+"::/home/openbsd:/bin/sh\n")
	home := filepath.Join(e.dir, "home/openbsd")
	reportOwner(t, os.Getuid()+1, home)
	reportOwner(t, 0, filepath.Join(home, ".ssh"))
	err := e.a.installKeys("u", []string{key1})
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("error = %v, want EPERM", err)
	}
	// The same refusal on the keys, in a .ssh that is the account's.
	reportOwner(t, os.Getuid()+1, filepath.Join(home, ".ssh"))
	if err := e.a.installKeys("u", []string{key1}); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("keys: error = %v, want EPERM", err)
	}
	absent(t, filepath.Join(home, ".ssh/authorized_keys"))
	// Not root: no chown attempted, so the same entry succeeds.
	geteuid = func() int { return 1000 }
	if err := e.a.installKeys("u", []string{key1}); err != nil {
		t.Fatalf("chown attempted although not root: %v", err)
	}
}

func TestMissingHomeChownedWhenRoot(t *testing.T) {
	skipUnixPerms(t)
	skipRoot(t)
	e := setup(t)
	fakeRoot(t)
	if err := os.RemoveAll(filepath.Join(e.dir, "home/openbsd")); err != nil {
		t.Fatal(err)
	}
	passwd(t, e, "u:x:"+strconv.Itoa(os.Getuid()+1)+":"+strconv.Itoa(os.Getgid()+1)+"::/home/openbsd:/bin/sh\n")
	reportOwner(t, 0, e.dir, filepath.Join(e.dir, "home"))
	// An unprivileged chown is refused: the failure on the HOME is reported.
	if err := e.a.installKeys("u", []string{key1}); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("error = %v, want EPERM", err)
	}
	// ...and nothing below the home was attempted after it.
	if _, err := os.Lstat(filepath.Join(e.dir, "home/openbsd/.ssh")); err == nil {
		t.Error(".ssh was created after the home chown failed")
	}
}

// A FIFO as authorized_keys is refused, not waited on.
func TestFIFOKeysRefused(t *testing.T) {
	e := setup(t)
	ssh := filepath.Join(e.dir, "home/openbsd/.ssh")
	if err := os.Mkdir(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	ak := filepath.Join(ssh, "authorized_keys")
	if err := syscall.Mkfifo(ak, 0o600); err != nil {
		t.Fatal(err)
	}
	ofAccount(t, ssh, ak)
	refused(t, e.a.installKeys("openbsd", []string{key1}), "not a regular file")
}
