//go:build openbsd

package volume

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// The test below writes to real devices and needs root:
//
//	sudo ./volume.test -test.run=VND -vnd
//
// It runs the real tools on vnd(4) disks backed by files. That proves the
// commands and their output; it does not prove anything about a virtio disk.
var vnd = flag.Bool("vnd", false, "run the vnd(4) test (root, OpenBSD)")

func system(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
}

func digest(t *testing.T, name string) [sha256.Size]byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func blocks(t *testing.T, dir string) uint64 {
	t.Helper()
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	return uint64(st.F_blocks) * uint64(st.F_bsize)
}

func TestVND(t *testing.T) {
	if !*vnd {
		t.Skip("needs -vnd")
	}
	const size = 64 << 20
	const mnt = "/guestinit-vnd"
	ctx := context.Background()
	img := filepath.Join(t.TempDir(), "data.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, size); err != nil {
		t.Fatal(err)
	}
	attach := func(file string) { system(t, "/sbin/vnconfig", "vnd0", file) }
	detach := func() {
		_ = exec.Command("/sbin/umount", mnt).Run()
		_ = exec.Command("/sbin/vnconfig", "-u", "vnd0").Run()
	}
	t.Cleanup(func() {
		detach()
		_ = os.Remove(mnt)
	})

	m := &Manager{Exec: SystemExec{}, DiskPrefix: "vnd", Logf: t.Logf}
	v := schema.Volume{Name: "vndtest", Size: size, Mount: mnt, Format: true, Grow: true}
	apply := func(step string) Disk {
		t.Helper()
		failed, err := m.Apply(ctx, []schema.Volume{v})
		if err != nil || len(failed) != 0 {
			t.Fatalf("%s: not mounted %v: %v", step, failed, err)
		}
		d, err := m.label(ctx, "vnd0")
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		return d
	}
	file := filepath.Join(mnt, "kept")
	want := []byte("data that must survive")
	kept := func(step string) {
		t.Helper()
		got, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: data lost: %q %v", step, got, err)
		}
	}

	attach(img)
	first := apply("first format")
	if first.DUID == "" || first.Label != v.Name {
		t.Fatalf("label %+v", first)
	}
	if err := os.WriteFile(file, want, 0o600); err != nil {
		t.Fatal(err)
	}
	apply("already mounted")
	kept("already mounted")

	detach()
	attach(img)
	if d := apply("second boot"); d.DUID != first.DUID {
		t.Fatalf("duid changed: %s, was %s", d.DUID, first.DUID)
	}
	kept("second boot")
	small := blocks(t, mnt)

	detach()
	if err := os.Truncate(img, 2*size); err != nil {
		t.Fatal(err)
	}
	attach(img)
	if d := apply("growth"); d.DUID != first.DUID {
		t.Fatalf("duid changed by growth: %s, was %s", d.DUID, first.DUID)
	}
	kept("growth")
	if grown := blocks(t, mnt); grown < small+small/2 {
		t.Fatalf("filesystem not grown: %d bytes, was %d", grown, small)
	}
	apply("after growth")

	// The disk grows again, but the space added holds a byte of data.
	before2, err := m.label(ctx, "vnd0")
	if err != nil {
		t.Fatal(err)
	}
	detach()
	poke := func(b byte) {
		t.Helper()
		f, err := os.OpenFile(img, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, werr := f.WriteAt([]byte{b}, 3*size-1)
		if err := errors.Join(werr, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Truncate(img, 3*size); err != nil {
		t.Fatal(err)
	}
	poke(1)
	attach(img)
	failed, err := m.Apply(ctx, []schema.Volume{v})
	if !errors.Is(err, errNotBlank) || len(failed) != 0 {
		t.Fatalf("data after \"a\": not mounted %v: %v", failed, err)
	}
	t.Logf("refused: %v", err)
	held, err := m.label(ctx, "vnd0")
	if err != nil {
		t.Fatal(err)
	}
	was, _ := before2.part('a')
	is, _ := held.part('a')
	if held.Sectors <= before2.Sectors || was != is {
		t.Fatalf("the label was edited: %+v, was %+v", held, before2)
	}
	kept("data after a")
	// The same space, zero again, is taken.
	detach()
	poke(0)
	attach(img)
	if d := apply("growth once the tail is zero"); d.Parts[0].Size <= was.Size {
		t.Fatalf("not extended: %+v", d)
	}
	kept("growth once the tail is zero")

	// A disk of the expected size with one byte of data in the middle.
	detach()
	other := filepath.Join(t.TempDir(), "other.img")
	f, err := os.Create(other)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.WriteAt([]byte{1}, 20<<20)
	if err := errors.Join(werr, f.Truncate(size/2), f.Close()); err != nil {
		t.Fatal(err)
	}
	before := digest(t, other)
	attach(other)
	v = schema.Volume{Name: "other", Size: size / 2, Mount: mnt, Format: true}
	_, err = m.Apply(ctx, []schema.Volume{v})
	if !errors.Is(err, errNotBlank) {
		t.Fatalf("non-blank disk: %v", err)
	}
	detach()
	if digest(t, other) != before {
		t.Fatal("a non-blank disk was written to")
	}
}
