//go:build !unix

package volume

import (
	"errors"
	"io/fs"
)

// trusted refuses: ownership cannot be read here.
func trusted(fs.FileInfo, uint32) error {
	return errors.New("cannot be judged on this system")
}
