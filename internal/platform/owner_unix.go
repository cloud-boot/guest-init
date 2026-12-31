//go:build unix

package platform

import (
	"fmt"
	"io/fs"
	"syscall"
)

// fileIDs are the owner and group of the file fi describes, -1 where unknown.
func fileIDs(fi fs.FileInfo) (uid, gid int) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return -1, -1
}

// vetOwner requires p (described by fi) to belong to the effective user, root
// on a live system, and to be writable by nobody else.
func vetOwner(fi fs.FileInfo, p string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: cannot read its owner: refused", p)
	}
	if int(st.Uid) != geteuid() {
		return fmt.Errorf("%s is owned by uid %d, not %d: refused", p, st.Uid, geteuid())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or others (%v): refused", p, fi.Mode().Perm())
	}
	return nil
}
