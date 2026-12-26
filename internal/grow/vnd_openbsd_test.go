//go:build openbsd

package grow

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// -vnd runs the test below, which needs root and takes the vnd0 device. Every
// run names that disk: it must never pick the machine's own.
var vndFlag = flag.Bool("vnd", false, "run the vnd(4) test, on a file-backed disk")

const (
	mib   = 1 << 20
	aSize = 131072
)

func command(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	t.Logf("$ %s %s\n%s", name, strings.Join(args, " "), out)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(out)
}

func mbr(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("/dev/rvnd0c")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sector := make([]byte, sectorSize)
	if _, err := f.ReadAt(sector, 0); err != nil {
		t.Fatal(err)
	}
	return sector
}

// a6 returns the MBR entry of type A6.
func a6(t *testing.T, sector []byte) (start, size uint32) {
	t.Helper()
	for i := range 4 {
		e := sector[446+i*16:]
		if e[4] == typeA6 {
			return binary.LittleEndian.Uint32(e[8:]), binary.LittleEndian.Uint32(e[12:])
		}
	}
	t.Fatal("no A6 partition")
	return 0, 0
}

// filesystemSize is what the superblock of vnd0d says, in KiB.
func filesystemSize(t *testing.T) uint64 {
	t.Helper()
	var start, size uint64
	for _, line := range strings.Split(command(t, "disklabel", "vnd0"), "\n") {
		if f := strings.Fields(line); len(f) > 3 && f[0] == "d:" {
			size, _ = strconv.ParseUint(f[1], 10, 64)
			start, _ = strconv.ParseUint(f[2], 10, 64)
		}
	}
	d, err := OpenFile("/dev/rvnd0c", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sb, err := readSuperblock(d, start, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("vnd0d: partition of %d sectors, superblock %+v", size, sb)
	return sb.frags * sb.fsize / 1024
}

// noGrowfs runs everything but growfs: what an interrupted run leaves.
type noGrowfs struct{ Exec }

func (n noGrowfs) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "/sbin/growfs" {
		return nil, errors.New("not run")
	}
	return n.Exec.Output(ctx, name, args...)
}

// installed makes a 256 MiB disk image with 'a' and a last partition 'd' of
// type last, then extends it to 768 MiB, as a larger virtual disk would be.
// newfs gets the extra arguments for 'd'.
func installed(t *testing.T, last string, newfs ...string) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 256*mib); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, c := range [][]string{{"umount", "/dev/vnd0d"}, {"umount", "/dev/vnd0a"}, {"vnconfig", "-u", "vnd0"}} {
			_ = exec.Command(c[0], c[1:]...).Run() // already undone on success
		}
	})
	command(t, "vnconfig", "vnd0", img)
	command(t, "fdisk", "-iy", "vnd0")
	start, size := a6(t, mbr(t))
	var proto strings.Builder
	for _, line := range strings.Split(command(t, "disklabel", "vnd0"), "\n") {
		// Keep the header and 'c'; the other partitions are ours.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "  c:") {
			continue
		}
		proto.WriteString(line + "\n")
	}
	fmt.Fprintf(&proto, "  a: %d %d 4.2BSD 2048 16384 1\n", aSize, start)
	fmt.Fprintf(&proto, "  d: %d %d %s\n", size-aSize, start+aSize, last)
	path := filepath.Join(t.TempDir(), "proto")
	if err := os.WriteFile(path, []byte(proto.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "disklabel", "-R", "vnd0", path)
	command(t, "newfs", "vnd0a")
	if last != "swap" {
		command(t, "newfs", append(newfs, "vnd0d")...)
	}
	command(t, "vnconfig", "-u", "vnd0")
	if err := os.Truncate(img, 768*mib); err != nil {
		t.Fatal(err)
	}
	command(t, "vnconfig", "vnd0", img)
}

// growVnd0 runs the real thing and returns its log.
func growVnd0(t *testing.T) string {
	t.Helper()
	var log, programs bytes.Buffer
	err := Run(context.Background(), Options{
		Disk: "vnd0",
		Out:  &log,
		Cmd:  Exec{Out: &programs},
		Open: func(disk string, write bool) (Device, error) { return OpenFile("/dev/r"+disk+"c", write) },
	})
	t.Logf("%s%s", programs.String(), log.String())
	if err != nil {
		t.Fatal(err)
	}
	return log.String()
}

func TestVnd(t *testing.T) {
	if !*vndFlag {
		t.Skip("needs -vnd, root and a free vnd0")
	}
	t.Run("grow", func(t *testing.T) {
		installed(t, "4.2BSD 2048 16384 1")
		mnt := t.TempDir()
		content := make([]byte, 4*mib)
		if _, err := rand.Read(content); err != nil {
			t.Fatal(err)
		}
		command(t, "mount", "/dev/vnd0a", t.TempDir())
		command(t, "mount", "-o", "nodev,nosuid", "/dev/vnd0d", mnt)
		if err := os.WriteFile(filepath.Join(mnt, "file"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		before := mbr(t)
		start, size := a6(t, before)

		if log := growVnd0(t); !strings.Contains(log, "vnd0d on ") || !strings.Contains(log, "grew by ") {
			t.Fatalf("log %q", log)
		}

		after := mbr(t)
		if s, n := a6(t, after); s != start || n <= size {
			t.Errorf("MBR entry from %d+%d to %d+%d", start, size, s, n)
		}
		if !bytes.Equal(after[:446], before[:446]) {
			t.Error("boot code changed")
		}
		got, err := os.ReadFile(filepath.Join(mnt, "file"))
		if err != nil || !bytes.Equal(got, content) {
			t.Fatal("content changed", err)
		}
		lines := strings.Fields(strings.Split(command(t, "df", "-k", mnt), "\n")[1])
		// The partition is about 700 MiB; growfs stops at a whole cylinder group.
		if kib, err := strconv.Atoi(lines[1]); err != nil || kib < 450*1024 {
			t.Errorf("filesystem of %s KiB did not grow", lines[1])
		}
		for _, line := range strings.Split(command(t, "mount"), "\n") {
			if strings.HasPrefix(line, "/dev/vnd0d ") && !strings.Contains(line, "nodev, nosuid") {
				t.Errorf("remounted as %q", line)
			}
		}

		if log := growVnd0(t); !strings.Contains(log, "nothing to grow") {
			t.Errorf("second run: %q", log)
		}
		if !bytes.Equal(mbr(t), after) {
			t.Error("the second run wrote")
		}

		command(t, "umount", mnt)
		// -n answers no to every question, so a question is a damaged filesystem.
		if out := command(t, "fsck_ffs", "-f", "-n", "/dev/rvnd0d"); strings.Contains(out, "?") {
			t.Error("not clean")
		}
	})

	// The label is grown and growfs has not run; the next run finishes. Once
	// for each filesystem format.
	for _, format := range []string{"1", "2"} {
		t.Run("interrupted FFS"+format, func(t *testing.T) {
			installed(t, "4.2BSD 2048 16384 1", "-O", format)
			mnt := t.TempDir()
			content := make([]byte, 4*mib)
			if _, err := rand.Read(content); err != nil {
				t.Fatal(err)
			}
			command(t, "mount", "/dev/vnd0a", t.TempDir())
			command(t, "mount", "/dev/vnd0d", mnt)
			if err := os.WriteFile(filepath.Join(mnt, "file"), content, 0o600); err != nil {
				t.Fatal(err)
			}
			old := filesystemSize(t)

			var log, programs bytes.Buffer
			err := Run(context.Background(), Options{
				Disk: "vnd0",
				Out:  &log,
				Cmd:  noGrowfs{Exec{Out: &programs}},
				Open: func(disk string, write bool) (Device, error) { return OpenFile("/dev/r"+disk+"c", write) },
			})
			t.Logf("%s%s%v", programs.String(), log.String(), err)
			if err == nil || !strings.Contains(err.Error(), "growfs /dev/rvnd0d") {
				t.Fatal("growfs was skipped and Run did not say so")
			}
			if size := filesystemSize(t); size != old {
				t.Fatalf("filesystem of %d KiB, was %d", size, old)
			}
			after := mbr(t)

			if log := growVnd0(t); !strings.Contains(log, "grew by ") {
				t.Fatalf("second run: %q", log)
			}
			if size := filesystemSize(t); size < 450*1024 {
				t.Errorf("filesystem of %d KiB did not grow", size)
			}
			if !bytes.Equal(mbr(t), after) {
				t.Error("the MBR was written again")
			}
			got, err := os.ReadFile(filepath.Join(mnt, "file"))
			if err != nil || !bytes.Equal(got, content) {
				t.Fatal("content changed", err)
			}
			if log := growVnd0(t); !strings.Contains(log, "nothing to grow") {
				t.Errorf("third run: %q", log)
			}
			command(t, "umount", mnt)
			if out := command(t, "fsck_ffs", "-f", "-n", "/dev/rvnd0d"); strings.Contains(out, "?") {
				t.Error("not clean")
			}
		})
	}

	t.Run("swap last is refused", func(t *testing.T) {
		installed(t, "swap")
		command(t, "mount", "/dev/vnd0a", t.TempDir())
		before := mbr(t)
		if log := growVnd0(t); !strings.Contains(log, "nothing changed: disklabel: last partition is not 4.2BSD") {
			t.Errorf("log %q", log)
		}
		if !bytes.Equal(mbr(t), before) {
			t.Error("a refusal wrote")
		}
	})
}
