//go:build !unix

package app

import (
	"fmt"
	"os"
)

// vetDir requires a real directory; there is no owner or mode to judge here.
func vetDir(fi os.FileInfo, p string) error {
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory (%s): refused", p, fi.Mode().Type())
	}
	return nil
}

// openSecret refuses a link or a special file. Without O_NOFOLLOW a swap
// between the Lstat and the open is not caught.
func openSecret(p string) (*os.File, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (a link is refused)", p)
	}
	return os.Open(p)
}
