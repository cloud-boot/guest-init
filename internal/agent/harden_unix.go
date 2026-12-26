//go:build unix

package agent

import (
	"fmt"
	"os"
	"syscall"
)

// openExtra are the extra flags of the log open: O_NONBLOCK and O_NOCTTY keep a
// device or FIFO swapped in during a race from being waited on or made the
// controlling terminal (neither matters for a regular file). O_NOFOLLOW would
// say nothing: os.Root sets it itself and then follows a link that stays inside
// the directory, which vetName refuses.
const openExtra = syscall.O_NONBLOCK | syscall.O_NOCTTY

// vetPlatform runs the checks of the descriptor f (described by fi, from
// f.Stat) that only a unix file system has. It runs BEFORE any change of mode:
// a hard link to a file of someone else (/etc/shadow) must not be chmod-ed.
func vetPlatform(f *os.File, fi os.FileInfo, p string) error {
	if err := checkLinks(fi, p); err != nil {
		return err
	}
	// The file is ours from here on: a file left by another uid would stay
	// readable by it after the chmod, and the log may hold secrets.
	return chownFile(f, os.Geteuid(), os.Getegid())
}

// chownFile is f.Chown; a variable so a test can see what is asked of it.
var chownFile = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }

// fileOwner is the uid owning fi; a variable so a test can stand in for root.
var fileOwner = func(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// checkLinks refuses a file with more than one name: a hard link planted in the
// log directory to a file elsewhere would have that file written to.
func checkLinks(fi os.FileInfo, p string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: cannot read its link count: refused", p)
	}
	if n := uint64(st.Nlink); n != 1 {
		return fmt.Errorf("%s has %d links: refused", p, n)
	}
	return nil
}

// vetDirOwner requires the directory fi (of p) to belong to the effective user
// and to be writable by nobody else.
func vetDirOwner(fi os.FileInfo, p string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: cannot read its owner: refused", p)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("log directory %s is owned by uid %d, not %d: refused", p, st.Uid, os.Geteuid())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("log directory %s is writable by its group or others (%v): refused", p, fi.Mode().Perm())
	}
	return nil
}
