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

// openSecret refuses a link or a special file. There is no O_NOFOLLOW here, so
// what was opened is compared with what Lstat saw.
func openSecret(p string) (*os.File, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (a link is refused)", p)
	}
	// Windows reads the identity of a file on first use, by name: read it now.
	os.SameFile(fi, fi)
	return openSame(p, fi)
}
