// Package grow enlarges the last FFS partition of an OpenBSD disk to the end of
// the disk: the MBR A6 entry, the disklabel bounds and partition, then the
// filesystem with growfs(8). It only ever grows the partition that ends last,
// never /, and it never moves a start offset, shrinks or creates a filesystem.
//
// Everything that can be decided is decided before the filesystem is unmounted.
// A refusal at that stage logs one line, changes nothing and is not an error:
// this runs during boot, where "this disk cannot be grown" is a normal answer.
package grow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/go-volumes/disklabel"
	"github.com/go-volumes/gpt"
)

const (
	sectorSize = 512
	typeA6     = 0xA6
	typeGPT    = 0xEE // the protective entry of a GPT disk

	// MinGain is the smallest enlargement worth unmounting a filesystem for,
	// in sectors (64 MiB). It also makes a second run a no-op: what cylinder
	// rounding leaves at the end of a disk is much smaller.
	MinGain = 64 << 20 / sectorSize
)

// Commander runs a program, never through a shell, and returns what it printed.
type Commander interface {
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Device is a whole disk.
type Device interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
}

// Options is one run.
type Options struct {
	// Disk is a disk name such as sd0; empty means the disk that holds /.
	Disk string
	// Open opens the raw device of the whole disk. Its reads and writes are
	// whole aligned sectors.
	Open func(disk string, write bool) (Device, error)
	// Cmd runs mount, umount, disklabel, fsck_ffs and growfs.
	Cmd Commander
	// Out receives the log lines.
	Out io.Writer
	// DryRunSectors, when not zero, is the size of the disk and makes this a
	// dry run: the plan is printed, nothing is written and no program runs.
	// Disk must then be set.
	DryRunSectors uint64
}

// refusal is a reason to change nothing that is not a failure.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

func refuse(format string, args ...any) error { return &refusal{fmt.Sprintf(format, args...)} }

// plan is everything computed before anything is changed.
type plan struct {
	disk      string
	part      string // partition name, such as sd0d
	mbr       gpt.MBRGrowth
	label     disklabel.Growth
	mount     mountEntry
	mountOpts string
}

// Run grows the disk if it can. It returns an error only when something failed
// after the filesystem had been unmounted.
func Run(ctx context.Context, o Options) error {
	p, err := prepare(ctx, o)
	if err != nil {
		// Nothing has been changed, whatever the reason.
		fmt.Fprintf(o.Out, "guest-init: disk grow: nothing changed: %v\n", err)
		return nil
	}
	gain := p.label.NewSize - p.label.OldSize
	if o.DryRunSectors != 0 {
		fmt.Fprintf(o.Out, "guest-init: disk grow: dry run, would grow %s from %d to %d sectors (MBR slot %d from %d to %d); mount points not checked, nothing written\n",
			p.part, p.label.OldSize, p.label.NewSize, p.mbr.Index, p.mbr.OldSectors, p.mbr.NewSectors)
		return nil
	}
	// From here an interrupted step must not be abandoned half way.
	ctx = context.WithoutCancel(ctx)
	if out, err := o.Cmd.Output(ctx, "/sbin/umount", p.mount.point); err != nil {
		fmt.Fprintf(o.Out, "guest-init: disk grow: nothing changed: cannot unmount %s: %v: %s\n", p.mount.point, err, oneLine(out))
		return nil
	}
	err = enlarge(ctx, o, p)
	if merr := remount(ctx, o, p); merr != nil {
		err = errors.Join(err, merr)
	}
	if err != nil {
		return fmt.Errorf("guest-init: DISK GROW FAILED on %s (%s): %w", p.part, p.mount.point, err)
	}
	fmt.Fprintf(o.Out, "guest-init: disk grow: %s on %s grew by %d MiB\n", p.part, p.mount.point, gain/2048)
	return nil
}

func prepare(ctx context.Context, o Options) (*plan, error) {
	p := &plan{disk: o.Disk}
	dry := o.DryRunSectors != 0
	var mounts []mountEntry
	if !dry {
		out, err := o.Cmd.Output(ctx, "/sbin/mount")
		if err != nil {
			return nil, fmt.Errorf("mount: %w", err)
		}
		if mounts, err = parseMounts(out); err != nil {
			return nil, err
		}
	}
	if p.disk == "" {
		if dry {
			return nil, refuse("a dry run needs --disk")
		}
		root, err := rootDisk(mounts)
		if err != nil {
			return nil, err
		}
		p.disk = root
	}
	if !diskName.MatchString(p.disk) {
		return nil, refuse("%q is not a disk name", p.disk)
	}

	geo := diskGeometry{sectors: o.DryRunSectors}
	if !dry {
		out, err := o.Cmd.Output(ctx, "/sbin/disklabel", p.disk)
		if err != nil {
			return nil, fmt.Errorf("disklabel %s: %w: %s", p.disk, err, oneLine(out))
		}
		if geo, err = parseDisklabel(out); err != nil {
			return nil, err
		}
	}
	if geo.sectors == 0 || geo.sectors > math.MaxInt64/sectorSize {
		return nil, refuse("disk of %d sectors", geo.sectors)
	}

	dev, err := o.Open(p.disk, false)
	if err != nil {
		return nil, err
	}
	defer dev.Close()
	size := int64(geo.sectors) * sectorSize
	entry, err := openbsdEntry(dev, size)
	if err != nil {
		return nil, err
	}
	start := uint64(entry.StartOffset / sectorSize)
	// gpt.List refuses an entry that ends beyond the size it was given.
	p.mbr, err = gpt.PlanGrowMBR(dev, size, entry.Index, geo.sectors-start,
		gpt.Geometry{Heads: geo.heads, Sectors: geo.track})
	if err != nil {
		return nil, err
	}
	p.label, err = disklabel.PlanGrow(dev, disklabel.Area{Start: start, Sectors: geo.sectors - start, DiskSectors: geo.sectors})
	if err != nil {
		return nil, err
	}
	if !p.label.Changed() || p.label.NewSize < p.label.OldSize || p.label.NewSize-p.label.OldSize < MinGain {
		return nil, refuse("%s: nothing to grow", p.disk)
	}
	p.part = p.disk + string(disklabel.Name(p.label.Index))
	if dry {
		return p, nil
	}
	found := 0
	for _, m := range mounts {
		if m.device == "/dev/"+p.part {
			p.mount = m
			found++
		}
	}
	switch {
	case found != 1:
		return nil, refuse("%s, the last partition, is mounted %d times, not once", p.part, found)
	case p.mount.point == "/":
		return nil, refuse("%s is the root filesystem, which cannot be grown while running", p.part)
	case p.mount.fstype != "ffs":
		return nil, refuse("%s is mounted as %s, not ffs", p.part, p.mount.fstype)
	}
	if p.mountOpts, err = mountOptions(p.mount.flags); err != nil {
		return nil, err
	}
	return p, nil
}

// openbsdEntry returns the one MBR entry of type A6.
func openbsdEntry(dev io.ReaderAt, size int64) (gpt.Partition, error) {
	parts, err := gpt.List(dev, size)
	if err != nil {
		return gpt.Partition{}, err
	}
	var found []gpt.Partition
	for _, p := range parts {
		if p.Scheme != gpt.SchemeMBR || p.MBRType == typeGPT {
			return gpt.Partition{}, refuse("GPT disks are not supported")
		}
		if p.MBRType == typeA6 {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return gpt.Partition{}, refuse("%d OpenBSD MBR partitions, not one", len(found))
	}
	return found[0], nil
}

// enlarge runs with the filesystem unmounted.
func enlarge(ctx context.Context, o Options, p *plan) error {
	raw := "/dev/r" + p.part
	if err := run(ctx, o, "/sbin/fsck_ffs", "-f", "-p", raw); err != nil {
		return fmt.Errorf("the filesystem was not checked, so nothing was written: %w", err)
	}
	dev, err := o.Open(p.disk, true)
	if err != nil {
		return err
	}
	// The MBR first: a label that bounds more than the MBR would be wrong,
	// while an MBR larger than the label is only unused space, which the next
	// run takes.
	err = p.mbr.Apply(dev)
	if err == nil {
		err = p.label.Apply(dev)
	}
	if err = errors.Join(err, dev.Close()); err != nil {
		return err
	}
	// Make the kernel read the label again (DIOCRLDINFO): growfs sizes the
	// filesystem from the kernel's copy.
	if err := run(ctx, o, "/sbin/disklabel", "-c", p.disk); err != nil {
		return err
	}
	if err := run(ctx, o, "/sbin/growfs", "-y", raw); err != nil {
		return fmt.Errorf("the partition is larger but the filesystem is not; with it unmounted, run growfs %s then fsck_ffs %s: %w", raw, raw, err)
	}
	// growfs(8) leaves the filesystem marked unclean, which mount refuses.
	return run(ctx, o, "/sbin/fsck_ffs", "-f", "-p", raw)
}

func remount(ctx context.Context, o Options, p *plan) error {
	args := []string{p.mount.device, p.mount.point}
	if p.mountOpts != "" {
		args = append([]string{"-o", p.mountOpts}, args...)
	}
	if err := run(ctx, o, "/sbin/mount", args...); err != nil {
		return fmt.Errorf("%s IS NOT MOUNTED on %s: %w", p.mount.device, p.mount.point, err)
	}
	return nil
}

func run(ctx context.Context, o Options, name string, args ...string) error {
	out, err := o.Cmd.Output(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, oneLine(out))
	}
	return nil
}

// oneLine keeps a program's output on one log line, and bounded.
func oneLine(out []byte) string {
	s := strings.Join(strings.Fields(string(out)), " ")
	if len(s) > 500 {
		s = "..." + s[len(s)-500:]
	}
	return s
}
