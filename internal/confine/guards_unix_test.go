//go:build unix

package confine

import (
	"errors"
	"io/fs"
	"testing"
)

func TestSyncMissingDirSaysNotExist(t *testing.T) {
	r, _ := open(t)
	if err := syncDir(r.r, "absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("syncDir of a missing directory: %v", err)
	}
}
