package datasource

import (
	"io/fs"
	"testing"
)

func TestDriveSize(t *testing.T) {
	for _, c := range []struct {
		size int64
		mode fs.FileMode
		want int64
	}{
		{0, fs.ModeDevice, maxDriveSize},
		{0, fs.ModeDevice | fs.ModeCharDevice, maxDriveSize},
		{4096, fs.ModeDevice, 4096},
		{0, 0, 0},
	} {
		if got := driveSize(c.size, c.mode); got != c.want {
			t.Errorf("driveSize(%d, %v) = %d, want %d", c.size, c.mode, got, c.want)
		}
	}
}
