//go:build !windows

package confine

import "os"

func lchown(r *os.Root, n string, uid, gid int) error {
	return r.Lchown(n, uid, gid)
}
