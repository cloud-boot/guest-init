package grow

import (
	"context"
	"io"
	"os"
	"os/exec"
)

// Exec runs programs directly and copies what they print to Out.
type Exec struct{ Out io.Writer }

// Output implements [Commander].
func (e Exec) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// The output is parsed: no translated messages, whatever the caller set.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if e.Out != nil {
		e.Out.Write(out)
	}
	return out, err
}

// OpenFile opens a disk at path, a raw device or an image of one.
func OpenFile(path string, write bool) (Device, error) {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return nil, err
	}
	return aligned{f}, nil
}

// aligned makes reads whole sectors, which is all a raw device accepts. Writes
// are passed through: every writer here writes whole sectors.
type aligned struct{ Device }

func (a aligned) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || len(p) == 0 {
		return a.Device.ReadAt(p, off)
	}
	first := off - off%sectorSize
	length := (off - first + int64(len(p)) + sectorSize - 1) / sectorSize * sectorSize
	buf := make([]byte, length)
	n, err := a.Device.ReadAt(buf, first)
	got := copy(p, buf[min(off-first, int64(n)):n])
	if got == len(p) {
		return got, nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return got, err
}
