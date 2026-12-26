package grow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-volumes/disklabel"
)

const (
	areaStart = 64
	oldSize   = 2 << 20 // 1 GiB, the installed image
	newSize   = 4 << 20 // 2 GiB, the virtual disk
	swapStart = areaStart + 1<<19
	lastStart = areaStart + 1<<20
)

// disk is a sparse disk: sectors never written read as zeroes.
type disk struct {
	sectors  uint64
	data     map[int64][]byte
	writes   []int64
	writeErr map[int64]error
	closeErr error
}

func (d *disk) ReadAt(p []byte, off int64) (int, error) {
	for i := range p {
		at := off + int64(i)
		if at >= int64(d.sectors)*sectorSize {
			return i, io.EOF
		}
		p[i] = 0
		if s := d.data[at/sectorSize]; s != nil {
			p[i] = s[at%sectorSize]
		}
	}
	return len(p), nil
}

func (d *disk) WriteAt(p []byte, off int64) (int, error) {
	n := off / sectorSize
	if err := d.writeErr[n]; err != nil {
		return 0, err
	}
	d.writes = append(d.writes, n)
	d.data[n] = slices.Clone(p)
	return len(p), nil
}

func (d *disk) Close() error { return d.closeErr }

type part struct {
	slot         int
	offset, size uint64
	fstype       byte
}

// newDisk is an installed image on a larger virtual disk: MBR with one A6
// entry, and a label with the given partitions besides 'c'.
func newDisk(parts ...part) *disk {
	d := &disk{sectors: newSize, data: map[int64][]byte{}, writeErr: map[int64]error{}}
	le := binary.LittleEndian

	mbr := make([]byte, sectorSize)
	mbr[0] = 0xEB // boot code that must survive
	e := mbr[446+3*16:]
	e[0], e[4] = 0x80, typeA6
	le.PutUint32(e[8:], areaStart)
	le.PutUint32(e[12:], oldSize-areaStart)
	mbr[510], mbr[511] = 0x55, 0xAA
	d.data[0] = mbr

	l := make([]byte, sectorSize)
	le.PutUint32(l[0:], 0x82564557)   // d_magic
	le.PutUint32(l[132:], 0x82564557) // d_magic2
	le.PutUint16(l[114:], 1)          // d_version
	le.PutUint32(l[40:], sectorSize)
	le.PutUint32(l[44:], 63)     // d_nsectors
	le.PutUint32(l[56:], 63*255) // d_secpercyl
	le.PutUint32(l[60:], oldSize)
	le.PutUint32(l[80:], areaStart) // d_bstart
	le.PutUint32(l[84:], oldSize)   // d_bend
	le.PutUint16(l[138:], 16)       // d_npartitions
	for _, p := range append(parts, part{slot: 2, size: oldSize}) {
		e := l[148+p.slot*16:]
		le.PutUint32(e[0:], uint32(p.size))
		le.PutUint32(e[4:], uint32(p.offset))
		e[12] = p.fstype
	}
	var sum uint16
	for i := 0; i < 148+16*16; i += 2 {
		sum ^= le.Uint16(l[i:])
	}
	le.PutUint16(l[136:], sum)
	d.data[areaStart+1] = l
	for _, p := range parts {
		if p.fstype == 7 {
			d.putSuperblock(p.offset, sbOffUFS2, superblockBytes(p.size/4, true))
		}
	}
	return d
}

// superblockBytes is an FFS2 superblock of the given number of 2 KiB fragments,
// in cylinder groups of 16384 fragments (32 MiB).
func superblockBytes(frags uint64, clean bool) []byte {
	le := binary.LittleEndian
	b := make([]byte, sbSize)
	le.PutUint32(b[offMagic:], magicUFS2)
	le.PutUint64(b[offSblockloc:], sbOffUFS2)
	le.PutUint32(b[offBSize:], 16384)
	le.PutUint32(b[offFSize:], 2048)
	le.PutUint32(b[offFrag:], 8)
	le.PutUint32(b[offFsbtodb:], 2)
	le.PutUint32(b[offFPG:], 16384)
	le.PutUint32(b[offNCG:], uint32((frags+16383)/16384))
	le.PutUint64(b[offSize:], frags)
	if clean {
		b[offClean] = 1
	}
	return b
}

func (d *disk) putSuperblock(partStart, at uint64, b []byte) {
	for i := 0; i < len(b); i += sectorSize {
		d.data[int64(partStart+at/sectorSize)+int64(i/sectorSize)] = slices.Clone(b[i : i+sectorSize])
	}
}

// grown is what growfs leaves in the last partition of layout() on a disk of
// newSize sectors: a whole number of groups.
const grown = (newSize - lastStart) / 4 / 16384 * 16384

// layout is / then swap then /home last, as obimage's auto layout ends.
func layout() *disk {
	return newDisk(
		part{0, areaStart, 1 << 19, 7},
		part{1, swapStart, 1 << 19, 1},
		part{3, lastStart, oldSize - lastStart, 7},
	)
}

const mountOutput = `/dev/sd0a on / type ffs (local)
/dev/sd0d on /home type ffs (local, nodev, nosuid)
`

func labelOutput(sectors uint64) string {
	return fmt.Sprintf("# /dev/rsd0c:\ntype: SCSI\nbytes/sector: 512\nsectors/track: 63\ntracks/cylinder: 255\ntotal sectors: %d\n", sectors)
}

// fake records the programs run and fails those listed in fail.
type fake struct {
	outputs map[string]string
	fail    map[string]error // keyed by "name" or "name#n", n counting from 1
	calls   []string
	seen    map[string]int
	ctxErr  error
	growfs  func() // what a successful growfs does to the disk
}

func newFake() *fake {
	return &fake{
		outputs: map[string]string{"/sbin/mount": mountOutput, "/sbin/disklabel": labelOutput(newSize)},
		fail:    map[string]error{},
		seen:    map[string]int{},
	}
}

func (f *fake) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	f.seen[name]++
	f.ctxErr = errors.Join(f.ctxErr, ctx.Err())
	err := f.fail[name]
	if e := f.fail[fmt.Sprintf("%s#%d", name, f.seen[name])]; e != nil {
		err = e
	}
	if err != nil {
		return []byte("it\nfailed"), err
	}
	if name == "/sbin/growfs" && f.growfs != nil {
		f.growfs()
	}
	// Listing calls return text; the others say nothing.
	if len(args) == 0 || (name == "/sbin/disklabel" && args[0] != "-c") {
		return []byte(f.outputs[name]), nil
	}
	return nil, nil
}

func options(d *disk, f *fake, out io.Writer) Options {
	return Options{
		Cmd:  f,
		Out:  out,
		Open: func(string, bool) (Device, error) { return d, nil },
	}
}

var boom = errors.New("boom")

func TestGrow(t *testing.T) {
	d, f := layout(), newFake()
	f.growfs = func() { d.putSuperblock(lastStart, sbOffUFS2, superblockBytes(grown, false)) }
	bootCode := slices.Clone(d.data[0][:446])
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	o := options(d, f, &out)
	open := o.Open
	o.Open = func(name string, write bool) (Device, error) {
		if write {
			cancel() // an interrupt half way must not stop the remaining steps
		}
		return open(name, write)
	}
	if err := Run(ctx, o); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/sbin/mount",
		"/sbin/disklabel sd0",
		"/sbin/umount /home",
		"/sbin/fsck_ffs -f -p /dev/rsd0d",
		"/sbin/disklabel -c sd0",
		"/sbin/growfs -y /dev/rsd0d",
		"/sbin/fsck_ffs -f -p /dev/rsd0d",
		"/sbin/mount -o nodev,nosuid /dev/sd0d /home",
	}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	if f.ctxErr != nil {
		t.Errorf("a step ran under a cancelled context: %v", f.ctxErr)
	}
	if !slices.Equal(d.writes, []int64{0, areaStart + 1}) {
		t.Errorf("wrote sectors %v", d.writes)
	}
	le := binary.LittleEndian
	e := d.data[0][446+3*16:]
	if le.Uint32(e[8:]) != areaStart || le.Uint32(e[12:]) != newSize-areaStart || !bytes.Equal(d.data[0][:446], bootCode) {
		t.Errorf("MBR entry % x", e[:16])
	}
	p := d.data[areaStart+1][148+3*16:]
	if le.Uint32(p[4:]) != lastStart || le.Uint32(p[0:]) <= oldSize-lastStart {
		t.Errorf("partition d: offset %d size %d", le.Uint32(p[4:]), le.Uint32(p[0:]))
	}
	if !strings.Contains(out.String(), "sd0d on /home grew by 992 MiB") {
		t.Errorf("log %q", out.String())
	}

	// The second run finds nothing to do and unmounts nothing.
	out.Reset()
	f2, writes := newFake(), len(d.writes)
	if err := Run(context.Background(), options(d, f2, &out)); err != nil {
		t.Fatal(err)
	}
	if len(f2.calls) != 2 || len(d.writes) != writes || !strings.Contains(out.String(), "nothing to grow") {
		t.Errorf("second run: %v, %q", f2.calls, out.String())
	}
}

// A disk larger than an MBR can describe is used up to that limit.
func TestGrowStopsAtTheMBRLimit(t *testing.T) {
	d, f := layout(), newFake()
	d.sectors = 1 << 33
	f.outputs["/sbin/disklabel"] = labelOutput(d.sectors)
	var out bytes.Buffer
	if err := Run(context.Background(), options(d, f, &out)); err != nil {
		t.Fatal(err)
	}
	size := binary.LittleEndian.Uint32(d.data[0][446+3*16+12:])
	if size != math.MaxUint32-areaStart {
		t.Errorf("MBR size %d", size)
	}
	if !strings.Contains(out.String(), "beyond 2 TiB: using 4294967295 of its 8589934592 sectors") ||
		!strings.Contains(out.String(), "sd0d on /home grew by ") {
		t.Errorf("log %q", out.String())
	}
}

func TestInterruptedGrowIsFinished(t *testing.T) {
	d, f := layout(), newFake()
	f.fail["/sbin/growfs"] = boom
	var out bytes.Buffer
	if err := Run(context.Background(), options(d, f, &out)); err == nil {
		t.Fatal("growfs failed and Run did not")
	}
	// The label is grown, the filesystem is not.
	f, writes := newFake(), len(d.writes)
	out.Reset()
	if err := Run(context.Background(), options(d, f, &out)); err != nil {
		t.Fatal(err)
	}
	if f.seen["/sbin/growfs"] != 1 || f.seen["/sbin/fsck_ffs"] != 2 || len(d.writes) != writes ||
		!strings.Contains(out.String(), "sd0d on /home grew by 992 MiB") {
		t.Errorf("%v, writes %v, %q", f.calls, d.writes, out.String())
	}
}

func TestUncleanAndUnmountedFailsLoudly(t *testing.T) {
	const onlyRoot = "/dev/sd0a on / type ffs (local)\n"
	// Whatever the size says: growfs may have written it and stopped there.
	for _, frags := range []uint64{(oldSize - lastStart) / 4, grown} {
		d, f := layout(), newFake()
		if err := Run(context.Background(), options(d, f, io.Discard)); err != nil {
			t.Fatal(err)
		}
		d.putSuperblock(lastStart, sbOffUFS2, superblockBytes(frags, false))
		f, writes := newFake(), len(d.writes)
		f.outputs["/sbin/mount"] = onlyRoot
		var out bytes.Buffer
		err := Run(context.Background(), options(d, f, &out))
		if err == nil || !strings.Contains(err.Error(), "DISK GROW FAILED") ||
			!strings.Contains(err.Error(), "fsck_ffs -f /dev/rsd0d; growfs /dev/rsd0d; fsck_ffs -f /dev/rsd0d; mount /dev/sd0d") {
			t.Errorf("%d fragments: %v", frags, err)
		}
		if len(f.calls) != 2 || len(d.writes) != writes || out.Len() != 0 {
			t.Errorf("%v %q", f.calls, out.String())
		}
	}
}

// superblockOnly is a partition that holds nothing but superblocks.
func superblockOnly(sectors uint64, at map[uint64][]byte) *disk {
	d := &disk{sectors: sectors, data: map[int64][]byte{}}
	for off, b := range at {
		d.putSuperblock(0, off, b)
	}
	return d
}

func ufs1(frags uint32, flags byte) []byte {
	le := binary.LittleEndian
	b := superblockBytes(uint64(frags), true)
	le.PutUint32(b[offMagic:], magicUFS1)
	le.PutUint32(b[offFFS1Size:], frags)
	le.PutUint64(b[offSize:], 1) // stale, unless flags say otherwise
	if flags != 0 {
		le.PutUint32(b[offNCG:], 1)
	}
	b[offFFS1Flags] = flags
	return b
}

func TestReadSuperblock(t *testing.T) {
	const sectors = 1 << 20
	le := binary.LittleEndian
	edit := func(off int, v uint32) []byte {
		b := superblockBytes(100000, true)
		le.PutUint32(b[off:], v)
		return b
	}
	moved := superblockBytes(100000, true)
	le.PutUint64(moved[offSblockloc:], 8192)
	for _, c := range []struct {
		name  string
		at    map[uint64][]byte
		frags uint64
		say   string
	}{
		{name: "FFS2", at: map[uint64][]byte{sbOffUFS2: superblockBytes(100000, true)}, frags: 100000},
		{name: "FFS1", at: map[uint64][]byte{sbOffUFS1: ufs1(100000, 0)}, frags: 100000},
		{name: "FFS1 with 64-bit size", at: map[uint64][]byte{sbOffUFS1: ufs1(100000, flagUpdated)}, frags: 1},
		{name: "FFS1 copy at 65536", at: map[uint64][]byte{sbOffUFS2: ufs1(5, 0), sbOffUFS1: ufs1(100000, 0)}, frags: 100000},
		{name: "nothing", say: "no FFS superblock"},
		{name: "FFS2 elsewhere", at: map[uint64][]byte{sbOffUFS2: moved}, say: "no FFS superblock"},
		{name: "block size", at: map[uint64][]byte{sbOffUFS2: edit(offBSize, 16385)}, say: "block 16385"},
		{name: "fragment size", at: map[uint64][]byte{sbOffUFS2: edit(offFSize, 0)}, say: "fragment 0"},
		{name: "frag", at: map[uint64][]byte{sbOffUFS2: edit(offFrag, 4)}, say: "frag 4"},
		{name: "fsbtodb", at: map[uint64][]byte{sbOffUFS2: edit(offFsbtodb, 64)}, say: "fsbtodb 64"},
		{name: "no size", at: map[uint64][]byte{sbOffUFS2: edit(offSize, 0)}, say: "0 fragments"},
		{name: "larger than the partition", at: map[uint64][]byte{sbOffUFS2: superblockBytes(sectors/4+1, true)}, say: "in a partition of"},
		{name: "negative size", at: map[uint64][]byte{sbOffUFS2: superblockBytes(1<<63, true)}, say: "in a partition of"},
		{name: "no group size", at: map[uint64][]byte{sbOffUFS2: edit(offFPG, 0)}, say: "groups of 0"},
		{name: "negative group size", at: map[uint64][]byte{sbOffUFS2: edit(offFPG, 1<<31)}, say: "groups of"},
		{name: "group count", at: map[uint64][]byte{sbOffUFS2: edit(offNCG, 6)}, say: "in 6 groups"},
	} {
		sb, err := readSuperblock(superblockOnly(sectors, c.at), 0, sectors)
		switch {
		case c.say != "":
			if err == nil || !strings.Contains(err.Error(), c.say) {
				t.Errorf("%s: %+v, %v", c.name, sb, err)
			}
		case err != nil || sb.frags != c.frags || sb.fsize != 2048 || sb.fpg != 16384 || !sb.clean:
			t.Errorf("%s: %+v, %v", c.name, sb, err)
		}
	}
	if _, err := readSuperblock(superblockOnly(16, nil), 0, sectors); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("short disk: %v", err)
	}
	if _, err := readSuperblock(superblockOnly(16, nil), 0, 16); err == nil || !strings.Contains(err.Error(), "no FFS superblock") {
		t.Errorf("small partition: %v", err)
	}
}

func FuzzSuperblock(f *testing.F) {
	f.Add(superblockBytes(100000, true)[:offMagic+4], uint64(1<<20))
	f.Add(ufs1(100000, 0)[:offMagic+4], uint64(1<<20))
	f.Fuzz(func(t *testing.T, data []byte, sectors uint64) {
		b := make([]byte, sbSize)
		copy(b, data)
		sectors %= 1 << 54
		sb, err := parseSuperblock(b, sectors)
		if err != nil {
			return
		}
		per := sb.fsize / sectorSize
		if sb.frags == 0 || sb.frags*per > sectors || sb.grownFrags(sectors)*per > sectors {
			t.Fatalf("%+v in %d sectors", sb, sectors)
		}
	})
}

func TestSmallGainIsLeftAlone(t *testing.T) {
	d, f := layout(), newFake()
	d.sectors = oldSize + MinGain - 1
	f.outputs["/sbin/disklabel"] = labelOutput(d.sectors)
	var out bytes.Buffer
	if err := Run(context.Background(), options(d, f, &out)); err != nil {
		t.Fatal(err)
	}
	if len(d.writes) != 0 || len(f.calls) != 2 || !strings.Contains(out.String(), "nothing to grow") {
		t.Errorf("%v, %q", f.calls, out.String())
	}
}

// The label could take MinGain more, but growfs stops at a whole cylinder
// group, which leaves less than that for the filesystem.
func TestGainLostToCylinderGroups(t *testing.T) {
	d, f := layout(), newFake()
	d.sectors = oldSize + MinGain
	f.outputs["/sbin/disklabel"] = labelOutput(d.sectors)
	var out bytes.Buffer
	untouched(t, d, f, options(d, f, &out), &out, "nothing to grow")
}

// A disk already grown says so, also when the last partition could not be
// grown while running.
func TestNothingToGrowComesBeforeTheMountChecks(t *testing.T) {
	d, f := layout(), newFake()
	d.sectors = oldSize
	f.outputs["/sbin/disklabel"] = labelOutput(d.sectors)
	f.outputs["/sbin/mount"] = "/dev/sd0d on / type ffs (local)\n"
	var out bytes.Buffer
	untouched(t, d, f, options(d, f, &out), &out, "nothing to grow")
}

func TestLibraryPlanningAShrinkIsRefused(t *testing.T) {
	real := planLabel
	defer func() { planLabel = real }()
	planLabel = func(r io.ReaderAt, a disklabel.Area) (disklabel.Growth, error) {
		g, err := real(r, a)
		g.NewSize = g.OldSize - 1
		return g, err
	}
	d, f := layout(), newFake()
	var out bytes.Buffer
	untouched(t, d, f, options(d, f, &out), &out, "the last partition ends beyond the disk")
}

// untouched runs o and checks that it refused: one line, no write, no unmount.
func untouched(t *testing.T, d *disk, f *fake, o Options, out *bytes.Buffer, say string) {
	t.Helper()
	if err := Run(context.Background(), o); err != nil {
		t.Fatalf("a refusal is not an error: %v", err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "guest-init: disk grow: nothing changed: ") ||
		strings.Count(got, "\n") != 1 || !strings.Contains(got, say) {
		t.Errorf("log %q, want one line with %q", got, say)
	}
	if len(d.writes) != 0 {
		t.Errorf("wrote sectors %v", d.writes)
	}
	for _, c := range f.calls {
		switch name, _, _ := strings.Cut(c, " "); name {
		case "/sbin/mount", "/sbin/disklabel", "/sbin/umount":
		default:
			t.Errorf("ran %q", c)
		}
	}
}

func TestRAMDiskRoot(t *testing.T) {
	// bsd.rd with a data volume that could be grown: it must not be picked.
	d, f := layout(), newFake()
	f.outputs["/sbin/mount"] = "/dev/rd0a on / type ffs (local)\n/dev/sd0d on /mnt type ffs (local)\n"
	var out bytes.Buffer
	o := options(d, f, &out)
	o.Open = func(name string, _ bool) (Device, error) {
		t.Errorf("opened %s", name)
		return d, nil
	}
	untouched(t, d, f, o, &out, "root is the RAM disk rd0")
	if len(f.calls) != 1 {
		t.Errorf("calls %v", f.calls)
	}
}

func TestUnreadableMountLines(t *testing.T) {
	for _, line := range []string{
		"/dev/sd0a / type ffs (local)",
		"/dev/sd0a on / (local)",
		" on / type ffs (local)",
		"/dev/sd0a on  type ffs (local)",
		"/dev/sd0a on / type ffs",
		"/dev/sd0a on / type ffs (local",
		"/dev/sd0a on / type  (local)",
	} {
		if m, err := parseMounts([]byte(line + "\n")); err == nil || !strings.Contains(err.Error(), "unreadable line") {
			t.Errorf("%q: %v, %v", line, m, err)
		}
	}
}

func TestUnreadableDisklabel(t *testing.T) {
	good := labelOutput(newSize)
	for _, c := range []struct{ out, say string }{
		{good + "total sectors: 1\n", `repeated "total sectors"`},
		{strings.Replace(good, "sectors/track: 63", "sectors/track: many", 1), `unreadable or repeated "sectors/track"`},
		{strings.Replace(good, "bytes/sector: 512", "bytes/sector: 4096", 1), "4096-byte sectors are not supported"},
	} {
		if geo, err := parseDisklabel([]byte(c.out)); err == nil || !strings.Contains(err.Error(), c.say) {
			t.Errorf("%+v, %v, want %q", geo, err, c.say)
		}
	}
}

func TestRefusals(t *testing.T) {
	gptDisk := func() *disk {
		d := layout()
		d.data[0][446+3*16+4] = 0xEE
		return d
	}
	twoA6 := func() *disk {
		d := layout()
		copy(d.data[0][446:446+16], d.data[0][446+3*16:446+4*16])
		return d
	}
	beyond := func() *disk {
		d := layout()
		binary.LittleEndian.PutUint32(d.data[0][446+3*16+12:], newSize)
		return d
	}
	// Another MBR partition sits after the OpenBSD one, where it would grow.
	followed := func() *disk {
		d := layout()
		e := d.data[0][446 : 446+16]
		e[4] = 0x83
		binary.LittleEndian.PutUint32(e[8:], oldSize)
		binary.LittleEndian.PutUint32(e[12:], 2048)
		return d
	}
	mounts := func(s string) func(*fake) {
		return func(f *fake) { f.outputs["/sbin/mount"] = s }
	}
	for _, c := range []struct {
		name, say string
		disk      func() *disk
		fake      func(*fake)
		opts      func(*Options)
	}{
		{name: "mount fails", say: "mount: boom", fake: func(f *fake) { f.fail["/sbin/mount"] = boom }},
		{name: "mount unreadable", say: "unreadable line", fake: mounts("garbage\n")},
		{name: "no root", say: "0 filesystems mounted on /", fake: mounts("/dev/sd0d on /home type ffs (local)\n")},
		{name: "nfs root", say: "not a disk partition", fake: mounts("srv:/x on / type nfs (v3)\n")},
		{name: "bad disk name", say: "not a disk name", opts: func(o *Options) { o.Disk = "../sd0" }},
		{name: "disklabel fails", say: "disklabel sd0: boom: it failed", fake: func(f *fake) { f.fail["/sbin/disklabel"] = boom }},
		{name: "disklabel unreadable", say: "size or geometry missing", fake: func(f *fake) { f.outputs["/sbin/disklabel"] = "x\n" }},
		{name: "no sectors", say: "disk of 0 sectors", fake: func(f *fake) { f.outputs["/sbin/disklabel"] = labelOutput(0) }},
		{name: "absurd size", say: "disk of", fake: func(f *fake) { f.outputs["/sbin/disklabel"] = labelOutput(1 << 62) }},
		{name: "open fails", say: "boom", opts: func(o *Options) {
			o.Open = func(string, bool) (Device, error) { return nil, boom }
		}},
		{name: "no table", say: "no partition table", disk: func() *disk { d := layout(); delete(d.data, 0); return d }},
		{name: "GPT", say: "GPT", disk: gptDisk},
		{name: "two OpenBSD entries", say: "2 OpenBSD MBR partitions", disk: twoA6},
		{name: "entry beyond disk", say: "exceeds device size", disk: beyond},
		{name: "partition after OpenBSD", say: "gpt: ", disk: followed},
		{name: "no label", say: "no label", disk: func() *disk { d := layout(); delete(d.data, areaStart+1); return d }},
		{name: "no filesystem", say: "sd0d: no FFS superblock", disk: func() *disk {
			d := layout()
			delete(d.data, lastStart+sbOffUFS2/sectorSize+2) // where the magic is
			return d
		}},
		{name: "last partition beyond the disk", say: "partition d ends at", disk: func() *disk {
			return newDisk(part{0, areaStart, 1 << 19, 7}, part{3, lastStart, newSize, 7})
		}},
		{name: "swap last", say: "not 4.2BSD", disk: func() *disk {
			return newDisk(part{0, areaStart, 1 << 19, 7}, part{1, swapStart, oldSize - swapStart, 1})
		}},
		{name: "root last", say: "root filesystem", disk: func() *disk {
			return newDisk(part{0, areaStart, oldSize - areaStart, 7})
		}, fake: mounts("/dev/sd0a on / type ffs (local)\n")},
		{name: "not mounted", say: "mounted 0 times", fake: mounts("/dev/sd0a on / type ffs (local)\n")},
		{name: "mounted twice", say: "mounted 2 times", fake: mounts(mountOutput + "/dev/sd0d on /x type ffs (local)\n")},
		{name: "not ffs", say: "mounted as mfs", fake: mounts("/dev/sd0a on / type ffs (local)\n/dev/sd0d on /home type mfs (local)\n")},
		{name: "read-only", say: `"read-only" cannot be restored`, fake: mounts("/dev/sd0a on / type ffs (local)\n/dev/sd0d on /home type ffs (local, read-only)\n")},
		{name: "busy", say: "cannot unmount /home: boom: it failed", fake: func(f *fake) { f.fail["/sbin/umount"] = boom }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, f := layout(), newFake()
			if c.disk != nil {
				d = c.disk()
			}
			if c.fake != nil {
				c.fake(f)
			}
			var out bytes.Buffer
			o := options(d, f, &out)
			if c.opts != nil {
				c.opts(&o)
			}
			untouched(t, d, f, o, &out, c.say)
		})
	}
}

func TestFailuresAfterUnmount(t *testing.T) {
	remount := "/sbin/mount -o nodev,nosuid /dev/sd0d /home"
	for _, c := range []struct {
		name, say string
		writes    int
		grows     bool
		set       func(*disk, *fake, *Options)
	}{
		{"first fsck", "nothing was written", 0, false, func(_ *disk, f *fake, _ *Options) { f.fail["/sbin/fsck_ffs"] = boom }},
		{"open for writing", "boom", 0, false, func(d *disk, _ *fake, o *Options) {
			o.Open = func(_ string, write bool) (Device, error) {
				if write {
					return nil, boom
				}
				return d, nil
			}
		}},
		{"MBR write", "boom", 0, false, func(d *disk, _ *fake, _ *Options) { d.writeErr[0] = boom }},
		{"label write", "boom", 1, false, func(d *disk, _ *fake, _ *Options) { d.writeErr[areaStart+1] = boom }},
		{"close", "boom", 2, false, func(d *disk, _ *fake, o *Options) {
			o.Open = func(_ string, write bool) (Device, error) {
				if write {
					d.closeErr = boom
				}
				return d, nil
			}
		}},
		{"label reload", "disklabel -c sd0: boom", 2, false, func(_ *disk, f *fake, _ *Options) { f.fail["/sbin/disklabel#2"] = boom }},
		{"growfs", "run growfs /dev/rsd0d then fsck_ffs /dev/rsd0d", 2, true, func(_ *disk, f *fake, _ *Options) { f.fail["/sbin/growfs"] = boom }},
		{"last fsck", "fsck_ffs -f -p /dev/rsd0d: boom", 2, true, func(_ *disk, f *fake, _ *Options) { f.fail["/sbin/fsck_ffs#2"] = boom }},
		{"remount", "/dev/sd0d IS NOT MOUNTED on /home", 2, true, func(_ *disk, f *fake, _ *Options) { f.fail["/sbin/mount#2"] = boom }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, f := layout(), newFake()
			var out bytes.Buffer
			o := options(d, f, &out)
			c.set(d, f, &o)
			err := Run(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), "DISK GROW FAILED on sd0d") || !strings.Contains(err.Error(), c.say) {
				t.Fatalf("error %v", err)
			}
			if f.calls[len(f.calls)-1] != remount {
				t.Errorf("last call %q, want the remount", f.calls[len(f.calls)-1])
			}
			if len(d.writes) != c.writes || (f.seen["/sbin/growfs"] != 0) != c.grows {
				t.Errorf("writes %v, growfs %d", d.writes, f.seen["/sbin/growfs"])
			}
			if strings.Contains(out.String(), "grew") {
				t.Errorf("log claims success: %q", out.String())
			}
			// The whole way to finish is logged before growfs runs.
			const byHand = "fsck_ffs -f /dev/rsd0d; growfs /dev/rsd0d; fsck_ffs -f /dev/rsd0d; mount /dev/sd0d"
			if c.grows && !strings.Contains(out.String(), byHand) {
				t.Errorf("no way to finish in %q", out.String())
			}
		})
	}
}

func TestDryRun(t *testing.T) {
	d, f := layout(), newFake()
	var out bytes.Buffer
	o := options(d, f, &out)
	o.Disk, o.DryRunSectors = "sd0", newSize
	if err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || len(d.writes) != 0 || !strings.Contains(out.String(), "would grow sd0d from") {
		t.Errorf("%v %v %q", f.calls, d.writes, out.String())
	}
	out.Reset()
	o.Disk = ""
	untouched(t, d, f, o, &out, "needs --disk")
}

// A dry run does not promise a growth that growfs would not make.
func TestDryRunGainLostToCylinderGroups(t *testing.T) {
	d, f := layout(), newFake()
	d.sectors = oldSize + MinGain
	var out bytes.Buffer
	o := options(d, f, &out)
	o.Disk, o.DryRunSectors = "sd0", d.sectors
	untouched(t, d, f, o, &out, "nothing to grow")
}

func TestOpenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "img")
	data := make([]byte, 4*sectorSize)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(path+"x", false); err == nil {
		t.Error("opened a missing file")
	}
	d, err := OpenFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	got := make([]byte, 600)
	if n, err := d.ReadAt(got, 500); n != 600 || err != nil || !bytes.Equal(got, data[500:1100]) {
		t.Errorf("unaligned read: %d, %v", n, err)
	}
	if n, err := d.ReadAt(got, 4*sectorSize-100); n != 100 || err != io.EOF || !bytes.Equal(got[:n], data[len(data)-100:]) {
		t.Errorf("read across the end: %d, %v", n, err)
	}
	if n, err := d.ReadAt(got, 8*sectorSize+1); n != 0 || err != io.EOF {
		t.Errorf("read beyond the end: %d, %v", n, err)
	}
	if _, err := d.ReadAt(got, -1); err == nil {
		t.Error("negative offset accepted")
	}
	if n, err := d.ReadAt(nil, 0); n != 0 || err != nil {
		t.Errorf("empty read: %d, %v", n, err)
	}
	if _, err := d.WriteAt(data[:sectorSize], sectorSize); err != nil {
		t.Error(err)
	}
}

// short returns less than asked without saying why.
type short struct{ disk }

func (s *short) ReadAt([]byte, int64) (int, error) { return 0, nil }

func TestShortReadIsAnError(t *testing.T) {
	if _, err := (aligned{&short{}}).ReadAt(make([]byte, 1), 0); err != io.ErrUnexpectedEOF {
		t.Error(err)
	}
}

func TestExec(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	got, err := Exec{Out: &out}.Output(context.Background(), self, "-test.list", "^TestExec$")
	if err != nil || !strings.Contains(string(got), "TestExec") || out.String() != string(got) {
		t.Errorf("%q %q %v", got, out.String(), err)
	}
	if _, err := (Exec{}).Output(context.Background(), self+"-missing"); err == nil {
		t.Error("ran a missing program")
	}
}

func FuzzParseMounts(f *testing.F) {
	f.Add([]byte(mountOutput))
	f.Add([]byte("/dev/rd0a on / type ffs (local)\n"))
	f.Add([]byte("a on b on c type d type ffs (local, nodev)\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		mounts, err := parseMounts(data)
		if err != nil {
			return
		}
		for _, m := range mounts {
			if m.device == "" || m.point == "" || m.fstype == "" {
				t.Fatalf("empty field: %+v", m)
			}
			mountOptions(m.flags)
		}
		if name, err := rootDisk(mounts); err == nil && (!diskName.MatchString(name) || ramDisk.MatchString(name)) {
			t.Fatalf("root disk %q", name)
		}
	})
}

func FuzzParseDisklabel(f *testing.F) {
	f.Add([]byte(labelOutput(newSize)))
	f.Add([]byte("total sectors: 18446744073709551615\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if geo, err := parseDisklabel(data); err != nil && geo != (diskGeometry{}) {
			t.Fatalf("%+v with %v", geo, err)
		}
	})
}
