//go:build unix

package volume

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

const (
	volSize = 1 << 20
	sectors = volSize / 512
	duidA   = "aaaaaaaaaaaaaaaa"
	duidB   = "bbbbbbbbbbbbbbbb"
)

type fakeDisk struct {
	duid, label    string
	sectors        uint64
	parts          []Part
	fsOK           bool // fsck_ffs passes
	fsSize         uint64
	unreadable     bool
	noGrow, noEdit bool
}

// fake simulates the base system tools over disks kept in memory, with their
// raw devices as files under root/dev.
type fake struct {
	t      *testing.T
	root   string
	names  []string
	disks  map[string]*fakeDisk
	mounts []string // lines of mount(8)
	calls  []string
	fail   map[string]error // keyed by the command base name
	noNote bool             // mount(8) succeeds but the table does not change
}

func newFake(t *testing.T) *fake {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, root: root, disks: map[string]*fakeDisk{}, fail: map[string]error{}}
	f.add("sd0", &fakeDisk{duid: duidB, label: "root disk", sectors: sectors,
		parts: []Part{{'a', sectors - 64, 64, "4.2BSD"}}, fsOK: true})
	f.mounts = []string{"/dev/sd0a on / type ffs (local)"}
	return f
}

func (f *fake) add(name string, d *fakeDisk) *fakeDisk {
	f.names = append(f.names, name)
	f.disks[name] = d
	f.device(name, 'c', int(d.sectors*512), -1)
	if len(d.parts) > 0 {
		f.device(name, 'a', int(d.parts[0].Size*512), -1)
	}
	return d
}

// device writes a raw device of n zero bytes, with one non-zero byte at dirty.
func (f *fake) device(name string, part byte, n, dirty int) {
	b := make([]byte, n)
	if dirty >= 0 {
		b[dirty] = 1
	}
	if err := os.WriteFile(filepath.Join(f.root, "dev", "r"+name+string(part)), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func blankDisk() *fakeDisk { return &fakeDisk{sectors: sectors} }

func dataDisk() *fakeDisk {
	return &fakeDisk{duid: duidA, label: "data", sectors: sectors,
		parts: []Part{{'a', sectors - 64, 64, "4.2BSD"}}, fsOK: true, fsSize: sectors - 64}
}

func (f *fake) ran(cmd string) bool {
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, cmd) })
}

// wrote reports whether any tool that writes to a disk ran.
func (f *fake) wrote() bool {
	return f.ran("disklabel -R") || f.ran("disklabel -E") || f.ran("newfs") || f.ran("growfs")
}

func (f *fake) Run(_ context.Context, stdin, path string, args ...string) (string, error) {
	cmd := filepath.Base(path)
	if !strings.HasPrefix(path, "/sbin/") {
		f.t.Fatalf("not an absolute system path: %s", path)
	}
	f.calls = append(f.calls, strings.Join(append([]string{cmd}, args...), " "))
	if err := f.fail[cmd]; err != nil {
		return "", err
	}
	disk := func(dev string) (string, *fakeDisk) {
		n := strings.TrimPrefix(dev, "/dev/r")
		n = n[:len(n)-1]
		return n, f.disks[n]
	}
	switch cmd {
	case "sysctl":
		var es []string
		for _, n := range f.names {
			es = append(es, n+":"+f.disks[n].duid)
		}
		return strings.Join(es, ",") + "\n", nil
	case "disklabel":
		name := args[len(args)-1]
		switch args[0] {
		case "-R":
			return "", f.restore(args[1], args[2])
		case "-E":
			return "", f.edit(name, stdin)
		}
		return f.show(name)
	case "newfs":
		_, d := disk(args[len(args)-1])
		d.fsOK, d.fsSize = true, d.parts[0].Size
		return "", nil
	case "fsck_ffs":
		n, d := disk(args[len(args)-1])
		if !d.fsOK {
			return "", &CommandError{Cmd: "fsck_ffs " + n, Err: errors.New("exit status 8"), Output: "BAD SUPER BLOCK"}
		}
		return "", nil
	case "growfs":
		_, d := disk(args[len(args)-1])
		if d.fsSize == d.parts[0].Size || d.noGrow {
			return "", &CommandError{Cmd: "growfs", Err: errors.New("exit status 1"), Output: "growfs: we are not growing (1->1)"}
		}
		d.fsSize = d.parts[0].Size
		return "", nil
	case "mount":
		if len(args) == 0 {
			return strings.Join(f.mounts, "\n") + "\n", nil
		}
		spec, on := args[len(args)-2], args[len(args)-1]
		if !f.noNote {
			for n, d := range f.disks {
				if d.duid+".a" == spec {
					f.mounts = append(f.mounts, fmt.Sprintf("/dev/%sa (%s) on %s type ffs (local, nodev, nosuid)", n, spec, on))
				}
			}
		}
		return "", nil
	}
	f.t.Fatalf("unexpected command %s", cmd)
	return "", nil
}

func (f *fake) show(name string) (string, error) {
	d := f.disks[name]
	if d.unreadable {
		return "", errors.New("disklabel: Input/output error")
	}
	duid := d.duid
	if duid == "" {
		duid = zeroDUID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# /dev/r%sc:\ntype: SCSI\ndisk: SCSI disk\nlabel: %s\nduid: %s\nflags:\nbytes/sector: 512\n", name, d.label, duid)
	fmt.Fprintf(&b, "total sectors: %d # total bytes: 1M\nboundstart: 0\nboundend: %d\n\n16 partitions:\n", d.sectors, d.sectors)
	b.WriteString("#                size           offset  fstype [fsize bsize   cpg]\n")
	for _, p := range d.parts {
		fmt.Fprintf(&b, "  %c: %16d %16d  %s   2048 16384 1\n", p.Letter, p.Size, p.Offset, p.Type)
	}
	fmt.Fprintf(&b, "  c: %16d %16d  unused\n", d.sectors, 0)
	return b.String(), nil
}

func (f *fake) restore(name, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	d := f.disks[name]
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "label: "); ok {
			d.label = v
		}
		var p Part
		if _, err := fmt.Sscanf(line, "  a: %d %d", &p.Size, &p.Offset); err == nil {
			p.Letter, p.Type = 'a', "4.2BSD"
			d.parts = []Part{p}
			f.device(name, 'a', int(p.Size*512), -1)
		}
	}
	d.duid = duidA
	return nil
}

func (f *fake) edit(name, stdin string) error {
	if stdin != "b\n\n*\nc a\n*\nw\nq\n" {
		f.t.Fatalf("editor script %q", stdin)
	}
	if d := f.disks[name]; !d.noEdit {
		d.parts[0].Size = d.sectors - d.parts[0].Offset
	}
	return nil
}

func (f *fake) manager() *Manager {
	return &Manager{
		Exec:       f,
		Root:       f.root,
		TrustedUID: uint32(os.Getuid()),
		Owner: func(n string) (int, int, error) {
			if n != "alice" {
				return 0, 0, errors.New("no such user")
			}
			return 1000, 1000, nil
		},
		chown: func(string, int, int) error { return nil },
		Logf:  f.t.Logf,
	}
}

func (f *fake) apply(v schema.Volume) ([]string, error) {
	return f.manager().Apply(context.Background(), []schema.Volume{v})
}

func vol() schema.Volume {
	return schema.Volume{Name: "data", Size: volSize, Mount: "/data", Format: true}
}

// refused checks that the volume failed, for this reason, without any write.
func refused(t *testing.T, f *fake, v schema.Volume, want string) {
	t.Helper()
	failed, err := f.apply(v)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want %q", err, want)
	}
	if !slices.Equal(failed, []string{v.Mount}) {
		t.Fatalf("failed = %v", failed)
	}
	if f.wrote() || f.ran("mount -t") {
		t.Fatalf("the disk was touched: %q", f.calls)
	}
}

func TestFirstFormatThenIdempotent(t *testing.T) {
	f := newFake(t)
	d := f.add("sd1", blankDisk())
	if failed, err := f.apply(vol()); err != nil || failed != nil {
		t.Fatal(failed, err)
	}
	for _, c := range []string{"disklabel -R sd1", "newfs -q /dev/rsd1a", "mount -t ffs -o rw,nodev,nosuid,noexec " + duidA + ".a /data"} {
		if !f.ran(c) {
			t.Fatalf("missing %q in %q", c, f.calls)
		}
	}
	if d.label != "data" || d.parts[0].Offset != 64 || d.parts[0].Size != sectors-64 {
		t.Fatalf("label %+v", d)
	}
	// The same boot again, then a reboot: nothing is written.
	for _, reboot := range []bool{false, true} {
		if reboot {
			f.mounts = f.mounts[:1]
		}
		f.calls = nil
		if failed, err := f.apply(vol()); err != nil || failed != nil {
			t.Fatal(failed, err)
		}
		if f.wrote() {
			t.Fatalf("written again: %q", f.calls)
		}
		if f.ran("mount -t") != reboot {
			t.Fatalf("reboot %v: %q", reboot, f.calls)
		}
	}
}

func TestFormatRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(f *fake, v *schema.Volume)
	}{
		{"format false", "format is false", func(f *fake, v *schema.Volume) {
			f.add("sd1", blankDisk())
			v.Format = false
		}},
		{"data at the start", "not blank", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.device("sd1", 'c', volSize, 0)
		}},
		{"data in the last byte", "not blank", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.device("sd1", 'c', volSize, volSize-1)
		}},
		{"short device", "read at byte", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.device("sd1", 'c', volSize-1, -1)
		}},
		{"no device node", "MAKEDEV", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			os.Remove(filepath.Join(f.root, "dev", "rsd1c"))
		}},
		{"two candidates", "refusing to guess", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.add("sd2", blankDisk())
		}},
		{"no candidate", "no disk", func(*fake, *schema.Volume) {}},
		{"other size", "no disk", func(f *fake, _ *schema.Volume) {
			f.add("sd1", &fakeDisk{sectors: sectors + 1})
		}},
		{"labelled disk of that size", "no disk", func(f *fake, _ *schema.Volume) {
			d := f.add("sd1", dataDisk())
			d.label = "other"
		}},
		{"mounted disk without duid", "no disk", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.mounts = append(f.mounts, "/dev/sd1i on /mnt type msdos (local)")
		}},
		{"unread disk", "could not be read", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.add("sd2", &fakeDisk{sectors: sectors, unreadable: true})
		}},
		{"unreadable mount table", "unreadable line", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.mounts = append(f.mounts, "garbage")
		}},
		{"mount fails", "boom", func(f *fake, _ *schema.Volume) {
			f.fail["mount"] = errors.New("boom")
		}},
		{"sysctl fails", "boom", func(f *fake, _ *schema.Volume) {
			f.fail["sysctl"] = errors.New("boom")
		}},
		{"something else mounted there", "something else", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			f.mounts = append(f.mounts, "mfs:123 on /data type mfs (local)")
		}},
		{"not empty", "not empty", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			os.Mkdir(filepath.Join(f.root, "data"), 0o755)
			os.WriteFile(filepath.Join(f.root, "data", "x"), nil, 0o600)
		}},
		{"symlink", "symbolic link", func(f *fake, _ *schema.Volume) {
			f.add("sd1", blankDisk())
			os.Symlink(f.t.TempDir(), filepath.Join(f.root, "data"))
		}},
		{"symlink above", "symbolic link", func(f *fake, v *schema.Volume) {
			f.add("sd1", blankDisk())
			os.Symlink(f.t.TempDir(), filepath.Join(f.root, "srv"))
			v.Mount = "/srv/data"
		}},
		{"writable parent", "writable by others", func(f *fake, v *schema.Volume) {
			f.add("sd1", blankDisk())
			p := filepath.Join(f.root, "srv")
			os.Mkdir(p, 0o755)
			os.Chmod(p, 0o777)
			v.Mount = "/srv/data"
		}},
		{"invalid path", "system directory", func(f *fake, v *schema.Volume) {
			f.add("sd1", blankDisk())
			v.Mount = "/etc"
		}},
		{"relative path", "path", func(f *fake, v *schema.Volume) {
			f.add("sd1", blankDisk())
			v.Mount = "data"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v := newFake(t), vol()
			tc.setup(f, &v)
			refused(t, f, v, tc.want)
		})
	}
}

func TestForeignOwnerOfAParent(t *testing.T) {
	f := newFake(t)
	f.add("sd1", blankDisk())
	m := f.manager()
	m.TrustedUID++
	_, err := m.Apply(context.Background(), []schema.Volume{vol()})
	if err == nil || !strings.Contains(err.Error(), "administrator") || f.wrote() {
		t.Fatal(err, f.calls)
	}
}

func TestLabelNotWrittenAsAsked(t *testing.T) {
	for _, spoil := range []string{"label:", "  a:"} {
		f := newFake(t)
		f.add("sd1", blankDisk())
		m := f.manager()
		m.Exec = execFunc(func(ctx context.Context, stdin, path string, args ...string) (string, error) {
			out, err := f.Run(ctx, stdin, path, args...)
			if len(args) == 1 && args[0] == "sd1" && f.ran("disklabel -R") {
				out = strings.ReplaceAll(out, spoil, "x"+spoil)
			}
			return out, err
		})
		_, err := m.Apply(context.Background(), []schema.Volume{vol()})
		if err == nil || f.ran("newfs") {
			t.Fatal(spoil, err, f.calls)
		}
	}
}

type execFunc func(ctx context.Context, stdin, path string, args ...string) (string, error)

func (e execFunc) Run(ctx context.Context, stdin, path string, args ...string) (string, error) {
	return e(ctx, stdin, path, args...)
}

func TestResumeAfterLabelBeforeNewfs(t *testing.T) {
	f := newFake(t)
	d := f.add("sd1", dataDisk())
	d.fsOK = false
	if failed, err := f.apply(vol()); err != nil || failed != nil {
		t.Fatal(failed, err)
	}
	if !f.ran("newfs -q /dev/rsd1a") {
		t.Fatal(f.calls)
	}
}

func TestBrokenFilesystemIsNeverRemade(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fake, d *fakeDisk, v *schema.Volume)
	}{
		{"data in a", func(f *fake, _ *fakeDisk, _ *schema.Volume) { f.device("sd1", 'a', (sectors-64)*512, 8192) }},
		{"format false", func(_ *fake, _ *fakeDisk, v *schema.Volume) { v.Format = false }},
		{"selected by duid", func(_ *fake, _ *fakeDisk, v *schema.Volume) { v.DUID, v.Size = duidA, 0 }},
		{"other partitions", func(_ *fake, d *fakeDisk, _ *schema.Volume) { d.parts = append(d.parts, Part{'d', 1, 64, "4.2BSD"}) }},
		{"no a", func(_ *fake, d *fakeDisk, _ *schema.Volume) { d.parts[0].Letter = 'd' }},
		{"a is swap", func(_ *fake, d *fakeDisk, _ *schema.Volume) { d.parts[0].Type = "swap" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v := newFake(t), vol()
			d := f.add("sd1", dataDisk())
			d.fsOK = false
			tc.setup(f, d, &v)
			refused(t, f, v, "")
		})
	}
}

func TestByDUID(t *testing.T) {
	v := schema.Volume{Name: "other", DUID: duidA, Mount: "/data"}
	f := newFake(t)
	f.add("sd1", dataDisk())
	if failed, err := f.apply(v); err != nil || failed != nil || !f.ran("mount -t") {
		t.Fatal(failed, err)
	}
	// Mounted already, recognised by the duid.
	f.calls = nil
	if failed, err := f.apply(v); err != nil || failed != nil || f.ran("mount -t") {
		t.Fatal(failed, err, f.calls)
	}
	refused(t, newFake(t), v, "no disk with duid")
}

func TestLabelledDiskMountedElsewhere(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	f.mounts = append(f.mounts, duidA+".a on /mnt type ffs (local)")
	refused(t, f, vol(), "mounted elsewhere")
	f = newFake(t)
	// The root disk named by the document.
	refused(t, f, schema.Volume{Name: "data", DUID: duidB, Mount: "/data"}, "mounted elsewhere")
}

func TestTwoDisksWithTheName(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	d := dataDisk()
	d.duid = "cccccccccccccccc"
	f.add("sd2", d)
	refused(t, f, vol(), "refusing to guess")
}

func TestGrow(t *testing.T) {
	bigger := func(t *testing.T) (*fake, *fakeDisk, schema.Volume) {
		f := newFake(t)
		d := f.add("sd1", dataDisk())
		d.sectors = 4 * sectors
		v := vol()
		v.Grow = true
		return f, d, v
	}
	t.Run("grows once", func(t *testing.T) {
		f, d, v := bigger(t)
		if failed, err := f.apply(v); err != nil || failed != nil {
			t.Fatal(failed, err)
		}
		want := []string{"disklabel -E sd1", "growfs -y /dev/rsd1a", "fsck_ffs -f -p /dev/rsd1a"}
		for _, c := range want {
			if !f.ran(c) {
				t.Fatalf("missing %q in %q", c, f.calls)
			}
		}
		if d.parts[0].Size != 4*sectors-64 || d.duid != duidA {
			t.Fatalf("%+v", d)
		}
		f.mounts, f.calls = f.mounts[:1], nil
		if _, err := f.apply(v); err != nil || f.ran("disklabel -E") || f.ran("fsck_ffs -f") {
			t.Fatal(err, f.calls)
		}
	})
	t.Run("label already extended", func(t *testing.T) {
		f, d, v := bigger(t)
		d.parts[0].Size = d.sectors - 64
		if _, err := f.apply(v); err != nil || f.ran("disklabel -E") || d.fsSize != d.parts[0].Size {
			t.Fatal(err, f.calls)
		}
	})
	t.Run("not asked", func(t *testing.T) {
		f, _, v := bigger(t)
		v.Grow = false
		if _, err := f.apply(v); err != nil || f.wrote() {
			t.Fatal(err, f.calls)
		}
	})
	for _, tc := range []struct {
		name, want string
		setup      func(f *fake, d *fakeDisk)
		mounted    bool
	}{
		{"several partitions", "several partitions", func(_ *fake, d *fakeDisk) { d.parts = append(d.parts, Part{'d', 1, 64, "4.2BSD"}) }, true},
		{"editor does nothing", "not extended", func(_ *fake, d *fakeDisk) { d.noEdit = true }, true},
		{"growfs fails", "boom", func(f *fake, _ *fakeDisk) { f.fail["growfs"] = errors.New("boom") }, true},
		{"filesystem broken", "BAD SUPER BLOCK", func(_ *fake, d *fakeDisk) { d.fsOK = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d, v := bigger(t)
			tc.setup(f, d)
			v.Format = false
			failed, err := f.apply(v)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			if (failed == nil) != tc.mounted || f.ran("mount -t") != tc.mounted {
				t.Fatal(failed, f.calls)
			}
		})
	}
}

func TestPermissions(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	v := vol()
	mode := uint32(0o750)
	v.Owner, v.Mode = "alice", &mode
	var got []string
	m := f.manager()
	m.chown = func(p string, uid, gid int) error {
		got = append(got, fmt.Sprint(p, uid, gid))
		return nil
	}
	if _, err := m.Apply(context.Background(), []schema.Volume{v}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(f.root, "data"))
	if err != nil || fi.Mode().Perm() != 0o750 || len(got) != 1 {
		t.Fatal(fi.Mode(), got, err)
	}
	// An unknown owner leaves the volume mounted and says so.
	v.Owner = "bob"
	failed, err := m.Apply(context.Background(), []schema.Volume{v})
	if failed != nil || err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatal(failed, err)
	}
	m.chown = func(string, int, int) error { return errors.New("boom") }
	v.Owner = "alice"
	if _, err := m.Apply(context.Background(), []schema.Volume{v}); err == nil {
		t.Fatal("chown failure lost")
	}
}

func TestMountNotInTheTable(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	f.noNote = true
	failed, err := f.apply(vol())
	if err == nil || failed == nil || !strings.Contains(err.Error(), "not in the mount table") {
		t.Fatal(failed, err)
	}
}

func TestOneFailureDoesNotStopTheOthers(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	lost := schema.Volume{Name: "lost", DUID: "dddddddddddddddd", Mount: "/lost"}
	failed, err := f.manager().Apply(context.Background(), []schema.Volume{lost, vol()})
	if err == nil || !slices.Equal(failed, []string{"/lost"}) || !f.ran("mount -t") {
		t.Fatal(failed, err)
	}
}

func TestDiskPrefix(t *testing.T) {
	f := newFake(t)
	f.add("vnd0", blankDisk())
	m := f.manager()
	m.DiskPrefix = "vnd"
	if _, err := m.Apply(context.Background(), []schema.Volume{vol()}); err != nil || !f.ran("newfs -q /dev/rvnd0a") {
		t.Fatal(err, f.calls)
	}
}

func TestCommandFailures(t *testing.T) {
	for _, cmd := range []string{"newfs", "disklabel -R"} {
		f := newFake(t)
		f.add("sd1", blankDisk())
		m := f.manager()
		m.Exec = execFunc(func(ctx context.Context, stdin, path string, args ...string) (string, error) {
			if strings.HasPrefix(strings.Join(append([]string{filepath.Base(path)}, args...), " "), cmd) {
				return "", errors.New("boom")
			}
			return f.Run(ctx, stdin, path, args...)
		})
		failed, err := m.Apply(context.Background(), []schema.Volume{vol()})
		if err == nil || failed == nil || f.ran("mount -t") {
			t.Fatal(cmd, err, f.calls)
		}
	}
}

// failing answers like f, except that the nth command starting with prefix
// fails after having printed its usual output.
func failing(f *fake, prefix string, nth int) Exec {
	seen := 0
	return execFunc(func(ctx context.Context, stdin, path string, args ...string) (string, error) {
		out, err := f.Run(ctx, stdin, path, args...)
		if strings.HasPrefix(f.calls[len(f.calls)-1]+" ", prefix+" ") {
			if seen++; seen == nth {
				return out, errors.New("boom")
			}
		}
		return out, err
	})
}

// Each failed command is reported as itself, and nothing that depends on it
// runs.
func TestEveryCommandFailureStops(t *testing.T) {
	grown := func(d *fakeDisk) { d.sectors = 4 * sectors }
	for _, tc := range []struct {
		name, prefix string
		nth          int
		disk         *fakeDisk
		change       func(*fakeDisk)
		never        string
	}{
		{"label after writing it", "disklabel sd1", 2, blankDisk(), nil, "newfs"},
		{"writing the label", "disklabel -R", 1, blankDisk(), nil, "newfs"},
		{"editing the label", "disklabel -E", 1, dataDisk(), grown, "growfs"},
		{"label after editing it", "disklabel sd1", 2, dataDisk(), grown, "growfs"},
		{"fsck after growth", "fsck_ffs", 3, dataDisk(), grown, "mount -t"},
		{"mounting", "mount -t", 1, dataDisk(), nil, ""},
		// "mount" counts "mount -t" too: the third is the second listing.
		{"mount table after mounting", "mount", 3, dataDisk(), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v := newFake(t), vol()
			v.Grow = true
			if tc.change != nil {
				tc.change(tc.disk)
			}
			f.add("sd1", tc.disk)
			m := f.manager()
			m.Exec = failing(f, tc.prefix, tc.nth)
			failed, err := m.Apply(context.Background(), []schema.Volume{v})
			// A growth that fails leaves a sound filesystem, which is mounted.
			mounted := tc.never == "growfs"
			if err == nil || !strings.Contains(err.Error(), "boom") || (failed == nil) != mounted {
				t.Fatal(failed, err, f.calls)
			}
			if tc.never != "" && f.ran(tc.never) {
				t.Fatalf("%q ran: %q", tc.never, f.calls)
			}
		})
	}
}

func TestLabelCommandFailureIsNotParsed(t *testing.T) {
	f := newFake(t)
	f.add("sd1", dataDisk())
	m := f.manager()
	m.Exec = failing(f, "disklabel", 1)
	if _, err := m.label(context.Background(), "sd1"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
}

func TestBadDiskNames(t *testing.T) {
	f := newFake(t)
	f.names = append(f.names, "sd1:zz")
	f.disks["sd1:zz"] = &fakeDisk{}
	refused(t, f, vol(), "hw.disknames: bad entry")
}

func TestDiskTooSmall(t *testing.T) {
	f, v := newFake(t), vol()
	f.add("sd1", &fakeDisk{sectors: firstSector})
	v.Size = firstSector * 512
	refused(t, f, v, "too small")
}

func TestZeroStops(t *testing.T) {
	f := newFake(t)
	f.add("sd1", blankDisk())
	m := f.manager()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.zero(ctx, "/dev/rsd1c", volSize); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// An open that fails for another reason than a missing node.
	err := m.zero(context.Background(), "/dev/rsd1c/x", 1)
	if err == nil || errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "read at byte") {
		t.Fatal(err)
	}
}

func TestLabelFileFailures(t *testing.T) {
	t.Run("no temporary directory", func(t *testing.T) {
		f := newFake(t)
		f.add("sd1", blankDisk())
		t.Chdir(t.TempDir())
		t.Setenv("TMPDIR", filepath.Join(f.root, "nowhere"))
		refused(t, f, vol(), "nowhere")
	})
	t.Run("label cut short", func(t *testing.T) {
		f := newFake(t)
		f.add("sd1", blankDisk())
		m := f.manager()
		m.writeFile = func(name string, data []byte, perm fs.FileMode) error {
			return errors.Join(os.WriteFile(name, data[:1], perm), errors.New("boom"))
		}
		_, err := m.Apply(context.Background(), []schema.Volume{vol()})
		if err == nil || !strings.Contains(err.Error(), "boom") || f.wrote() {
			t.Fatal(err, f.calls)
		}
	})
}

func TestMountPointErrors(t *testing.T) {
	m := newFake(t).manager()
	// A component that cannot be examined is the error returned, never a crash
	// on the information that is missing.
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatal("mountpoint panicked:", r)
			}
		}()
		if err := m.mountpoint("/" + strings.Repeat("x", 300)); !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatal("name too long:", err)
		}
	}()
	if os.Getuid() == 0 {
		t.Skip("root is not stopped by permissions")
	}
	closed := filepath.Join(m.Root, "srv")
	if err := os.Mkdir(closed, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := m.mountpoint("/srv/data"); !errors.Is(err, fs.ErrPermission) {
		t.Fatal("mkdir:", err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	if err := m.mountpoint("/srv"); !errors.Is(err, fs.ErrPermission) {
		t.Fatal("readdir:", err)
	}
}

func TestSystemExec(t *testing.T) {
	ctx := context.Background()
	out, err := SystemExec{}.Run(ctx, "hello", "/bin/cat")
	if err != nil || out != "hello" {
		t.Fatal(out, err)
	}
	// No shell: the argument is taken as it is.
	out, err = SystemExec{}.Run(ctx, "", "/bin/echo", "$(id);x")
	if err != nil || out != "$(id);x\n" {
		t.Fatal(out, err)
	}
	_, err = SystemExec{}.Run(ctx, "", "/bin/cat", "/nonexistent-file")
	var ce *CommandError
	if !errors.As(err, &ce) || !strings.Contains(ce.Output, "nonexistent") || errors.Unwrap(ce) == nil || ce.Error() == "" {
		t.Fatal(err)
	}
	_, err = SystemExec{}.Run(ctx, strings.Repeat("x", maxOutput+1), "/bin/cat")
	if err == nil || !strings.Contains(err.Error(), "output too long") {
		t.Fatal("unbounded output")
	}
	if len(err.Error()) > 2*maxReport {
		t.Fatal(len(err.Error()))
	}
}
