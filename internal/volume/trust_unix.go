//go:build unix

package volume

import (
	"errors"
	"io/fs"
	"syscall"
)

// trusted requires a directory that only uid can change.
func trusted(fi fs.FileInfo, uid uint32) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uid {
		return errors.New("does not belong to the administrator")
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return errors.New("is writable by others")
	}
	return nil
}
