//go:build unix

package app

import (
	"fmt"
	"os"
	"syscall"
)

// vetDir requires a real directory of the effective user that nobody else can
// write to.
func vetDir(fi os.FileInfo, p string) error {
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory (%s): refused", p, fi.Mode().Type())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not owned by uid %d: refused", p, os.Geteuid())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or others (%v): refused", p, fi.Mode().Perm())
	}
	return nil
}

// openSecret opens a file that holds a secret: not a symbolic link, a regular
// file of the effective user that nobody else can read.
func openSecret(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("open (a symbolic link is refused): %w", err)
	}
	fi, err := f.Stat()
	if err == nil {
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case !fi.Mode().IsRegular():
			err = fmt.Errorf("%s is not a regular file: refused", p)
		case !ok || int(st.Uid) != os.Geteuid():
			err = fmt.Errorf("%s is not owned by uid %d: refused", p, os.Geteuid())
		case fi.Mode().Perm()&0o077 != 0:
			err = fmt.Errorf("%s is accessible to its group or others (%v): refused", p, fi.Mode().Perm())
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
