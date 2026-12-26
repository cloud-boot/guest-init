//go:build unix

package volume

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// grownDisk is a data disk the hypervisor made four times larger, with one
// non-zero byte at dirty on its raw device.
func grownDisk(t *testing.T, dirty int) (*fake, *fakeDisk) {
	f := newFake(t)
	d := f.add("sd1", dataDisk())
	d.sectors = 4 * sectors
	f.device("sd1", 'c', 4*volSize, dirty)
	return f, d
}

// notGrown applies the volume and requires it mounted, growth refused and
// nothing written by growth.
func notGrown(t *testing.T, f *fake, d *fakeDisk, want string) error {
	t.Helper()
	v := vol()
	v.Grow = true
	failed, err := f.apply(v)
	if err == nil || !strings.Contains(err.Error(), "not known to be free") || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want %q", err, want)
	}
	if failed != nil || !f.ran("mount -t") {
		t.Fatalf("not mounted: %v %q", failed, f.calls)
	}
	if f.wrote() || d.parts[0].Size != sectors-64 {
		t.Fatalf("growth wrote: %q", f.calls)
	}
	return err
}

func TestGrowRefusesDataInTail(t *testing.T) {
	// Partition "a" ends where the disk used to.
	for _, at := range []int{volSize, 2*volSize + 12345, 4*volSize - 1} {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			f, d := grownDisk(t, at)
			err := notGrown(t, f, d, fmt.Sprintf("there is data at byte %d", at))
			if !errors.Is(err, errNotBlank) {
				t.Fatal(err)
			}
		})
	}
	// The last byte of "a" is not part of the tail.
	f, d := grownDisk(t, volSize-1)
	v := vol()
	v.Grow = true
	if failed, err := f.apply(v); err != nil || failed != nil || !f.ran("growfs") || d.parts[0].Size != d.sectors-64 {
		t.Fatal(failed, err, f.calls)
	}
}

func TestGrowRefusesUnreadTail(t *testing.T) {
	t.Run("short device", func(t *testing.T) {
		f, d := grownDisk(t, -1)
		f.device("sd1", 'c', 4*volSize-1, -1)
		notGrown(t, f, d, "read at byte")
	})
	t.Run("read error", func(t *testing.T) {
		f, d := grownDisk(t, -1)
		dev := filepath.Join(f.root, "dev", "rsd1c")
		if err := errors.Join(os.Remove(dev), os.Mkdir(dev, 0o700)); err != nil {
			t.Fatal(err)
		}
		notGrown(t, f, d, "read at byte")
	})
	t.Run("no device node", func(t *testing.T) {
		f, d := grownDisk(t, -1)
		if err := os.Remove(filepath.Join(f.root, "dev", "rsd1c")); err != nil {
			t.Fatal(err)
		}
		notGrown(t, f, d, "MAKEDEV")
	})
	t.Run("timeout", func(t *testing.T) {
		f, _ := grownDisk(t, -1)
		d := Disk{Name: "sd1", SectorSize: 512, Sectors: 4 * sectors}
		err := f.manager().freeTail(context.Background(), d, Part{'a', sectors - 64, 64, "4.2BSD"}, time.Duration(0))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}

func TestZeroRangeBounds(t *testing.T) {
	f, _ := grownDisk(t, -1)
	m := f.manager()
	ctx := context.Background()
	for _, r := range [][2]uint64{{2, 1}, {0, math.MaxInt64 + 1}, {math.MaxUint64, math.MaxUint64}} {
		if err := m.zeroRange(ctx, "/dev/rsd1c", r[0], r[1]); err == nil || !strings.Contains(err.Error(), "bad range") {
			t.Fatal(r, err)
		}
	}
	// An open that fails for another reason than a missing node.
	err := m.zeroRange(ctx, "/dev/rsd1c/x", 0, 1)
	if err == nil || strings.Contains(err.Error(), "MAKEDEV") || strings.Contains(err.Error(), "read at byte") {
		t.Fatal(err)
	}
}

// A boot that stopped after the label was extended runs growfs at the next one,
// without reading the space again: it was read before the label was written.
func TestGrowAfterInterruptedGrowth(t *testing.T) {
	f, d := grownDisk(t, -1)
	v := vol()
	v.Grow = true
	f.fail["growfs"] = errors.New("power cut")
	if _, err := f.apply(v); err == nil || d.parts[0].Size != d.sectors-64 || d.fsSize != sectors-64 {
		t.Fatal(err, f.calls)
	}
	delete(f.fail, "growfs")
	f.mounts, f.calls = f.mounts[:1], nil
	if failed, err := f.apply(v); err != nil || failed != nil {
		t.Fatal(failed, err)
	}
	if f.ran("disklabel -E") || !f.ran("growfs -y /dev/rsd1a") || d.fsSize != d.parts[0].Size {
		t.Fatal(f.calls)
	}
}

// growfs cannot be stopped once started, and is not started by a run that is
// already over.
func TestGrowfsIsNotKilled(t *testing.T) {
	f, _ := grownDisk(t, -1)
	m := f.manager()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := false
	m.Exec = execFunc(func(c context.Context, stdin, path string, args ...string) (string, error) {
		if filepath.Base(path) == "growfs" {
			seen = true
			cancel()
			if _, ok := c.Deadline(); ok || c.Err() != nil || c.Done() != nil {
				t.Errorf("growfs can be killed: %v", c.Err())
			}
		}
		return f.Run(c, stdin, path, args...)
	})
	d, err := m.label(ctx, "sd1")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.grow(ctx, d); err != nil || !seen {
		t.Fatal(err, f.calls)
	}
	// The label is extended now: only growfs is left, and it does not start.
	if d, err = m.label(ctx, "sd1"); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := m.grow(ctx, d); !errors.Is(err, context.Canceled) || len(f.calls) != 0 {
		t.Fatal(err, f.calls)
	}
}
