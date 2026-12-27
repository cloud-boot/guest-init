//go:build !windows

package confine

import "os"

func lchown(r *os.Root, n string, uid, gid int) error {
	return r.Lchown(n, uid, gid)
}

// syncDir makes the entries of the directory n durable.
func syncDir(r *os.Root, n string) error {
	d, err := r.Open(n)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
