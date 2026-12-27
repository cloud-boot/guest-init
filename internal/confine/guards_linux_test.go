package confine

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

// /proc/self/mem is a regular file whose first byte cannot be read: a read that
// fails must not pass for an empty file.
func TestReadVettedReadFailure(t *testing.T) {
	r, err := Open("/proc/self")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	b, err := r.ReadVetted("/mem", 16, 0, func(fs.FileInfo) error { return nil })
	if !errors.Is(err, syscall.EIO) || b != nil {
		t.Errorf("ReadVetted = %q, %v", b, err)
	}
}
