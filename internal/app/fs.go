package app

import (
	"fmt"
	"os"
)

// openSame opens p and requires what was opened to be the regular file that
// before describes: nothing put under the name since is read.
func openSame(p string, before os.FileInfo) (*os.File, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	now, err := f.Stat()
	if err == nil && !(now.Mode().IsRegular() && os.SameFile(before, now)) {
		err = fmt.Errorf("%s changed while it was opened, or is not a regular file: refused", p)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
