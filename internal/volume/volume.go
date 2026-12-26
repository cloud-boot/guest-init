// Package volume recognises, optionally formats, grows and mounts attached data
// volumes on OpenBSD, with the tools of the base system (bsd.rd ships all of
// them). A volume is a plain disk to the guest.
//
// The rule it keeps: a disk is written on only when the document asks for it
// (format), it is the only disk without a label of the expected size, and every
// byte of it has been read and is zero.
//
// References: disklabel(8), newfs(8), growfs(8), mount(8), securelevel(7).
package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

const (
	sysctlCmd    = "/sbin/sysctl"
	disklabelCmd = "/sbin/disklabel"
	newfsCmd     = "/sbin/newfs"
	growfsCmd    = "/sbin/growfs"
	fsckCmd      = "/sbin/fsck_ffs"
	mountCmd     = "/sbin/mount"

	mountOptions = "rw,nodev,nosuid,noexec"
	// firstSector is where partition "a" starts.
	firstSector = 64
	// growSlack is the unused end of a disk below which partition "a" is left
	// alone.
	growSlack = 1 << 20

	quick = time.Minute
	slow  = 30 * time.Minute
)

// Manager applies the volumes of a document.
type Manager struct {
	Exec Exec
	// Root prefixes device nodes and mount points; "" is the running system.
	// The commands are always given the unprefixed mount points.
	Root string
	// DiskPrefix is the kind of disk considered, "sd" when empty.
	DiskPrefix string
	// TrustedUID owns every directory above a mount point: 0 on a system.
	TrustedUID uint32
	// Owner resolves an account name.
	Owner func(name string) (uid, gid int, err error)
	Logf  func(format string, v ...any)

	// chown is a seam, nil for os.Lchown.
	chown func(name string, uid, gid int) error
	// writeFile is a seam, nil for os.WriteFile.
	writeFile func(name string, data []byte, perm fs.FileMode) error
}

func (m *Manager) prefix() string {
	if m.DiskPrefix == "" {
		return "sd"
	}
	return m.DiskPrefix
}

func (m *Manager) logf(f string, v ...any) {
	if m.Logf != nil {
		m.Logf(f, v...)
	}
}

func (m *Manager) run(ctx context.Context, limit time.Duration, stdin, cmd string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return m.Exec.Run(ctx, stdin, cmd, args...)
}

// Apply handles every volume: one that fails does not stop the others. It
// returns the mount points that are not mounted, with the errors.
func (m *Manager) Apply(ctx context.Context, vols []schema.Volume) (failed []string, err error) {
	// The tools run in their own session (detach) and write to pipes that
	// guest-init reads: it has to outlive a SIGHUP too, or they would be killed
	// by SIGPIPE, and nothing would check and mount the filesystem afterwards.
	// The signal is caught and dropped, not ignored, so that Stop restores it.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	var errs []error
	for _, v := range vols {
		mounted, err := m.apply(ctx, v)
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", v.Name, err))
		}
		if !mounted {
			failed = append(failed, v.Mount)
		}
	}
	return failed, errors.Join(errs...)
}

func (m *Manager) mounts(ctx context.Context) ([]mountEntry, error) {
	out, err := m.run(ctx, quick, "", mountCmd)
	if err != nil {
		return nil, err
	}
	return parseMounts(out)
}

func (m *Manager) label(ctx context.Context, name string) (Disk, error) {
	out, err := m.run(ctx, quick, "", disklabelCmd, name)
	if err != nil {
		return Disk{Name: name}, err
	}
	return parseLabel(name, out)
}

// disks describes every candidate. unread lists those that could not be.
func (m *Manager) disks(ctx context.Context) (disks []Disk, unread []string, err error) {
	out, err := m.run(ctx, quick, "", sysctlCmd, "-n", "hw.disknames")
	if err != nil {
		return nil, nil, err
	}
	names, err := parseDiskNames(m.prefix(), out)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range names {
		d, err := m.label(ctx, n)
		if err != nil {
			m.logf("volume: %s: not considered: %v", n, err)
			unread = append(unread, n)
			continue
		}
		disks = append(disks, d)
	}
	return disks, unread, nil
}

// apply brings one volume to its mounted state. mounted is true when the mount
// point holds the volume, even if a later step failed.
func (m *Manager) apply(ctx context.Context, v schema.Volume) (mounted bool, err error) {
	ms, err := m.mounts(ctx)
	if err != nil {
		return false, err
	}
	disks, unread, err := m.disks(ctx)
	if err != nil {
		return false, err
	}
	inUse := func(d Disk) bool {
		for _, e := range ms {
			if e.uses(d) {
				return true
			}
		}
		return false
	}
	for _, e := range ms {
		if e.on != v.Mount {
			continue
		}
		for _, d := range disks {
			if e.uses(d) && (v.DUID != "" && d.DUID == v.DUID || v.DUID == "" && d.Label == v.Name) {
				m.logf("volume %s: already mounted on %s", v.Name, v.Mount)
				return true, m.permissions(v)
			}
		}
		return false, fmt.Errorf("%s: something else is mounted there (%s)", v.Mount, e.from)
	}

	c, err := selectorFor(v).Select(v, disks, inUse)
	if err != nil {
		return false, err
	}
	d := c.Disk
	if inUse(d) {
		return false, fmt.Errorf("%s is mounted elsewhere", d.Name)
	}
	// The mount point is judged before anything is written to a disk.
	if err := m.mountpoint(v.Mount); err != nil {
		return false, err
	}

	var growErr error
	if c.Blank {
		if !v.Format {
			return false, fmt.Errorf("%s has no label and format is false", d.Name)
		}
		if len(unread) > 0 {
			return false, fmt.Errorf("not formatting: %s could not be read, so %s may not be the only candidate", strings.Join(unread, ", "), d.Name)
		}
		if d, err = m.format(ctx, v, d); err != nil {
			return false, err
		}
	} else {
		if err := m.check(ctx, v, d); err != nil {
			return false, err
		}
		if v.Grow {
			growErr = m.grow(ctx, d)
			// Whatever growth did, only a filesystem that passes is mounted.
			if err := m.fsck(ctx, d, "-p"); err != nil {
				return false, errors.Join(growErr, err)
			}
		}
	}

	if _, err := m.run(ctx, quick, "", mountCmd, "-t", "ffs", "-o", mountOptions, d.DUID+".a", v.Mount); err != nil {
		return false, errors.Join(growErr, err)
	}
	if ms, err = m.mounts(ctx); err != nil {
		return false, errors.Join(growErr, err)
	}
	for _, e := range ms {
		if e.on == v.Mount && e.uses(d) {
			m.logf("volume %s: %s (%s) mounted on %s", v.Name, d.Name, d.DUID, v.Mount)
			return true, errors.Join(growErr, m.permissions(v))
		}
	}
	return false, errors.Join(growErr, fmt.Errorf("%s is not in the mount table after mount(8)", v.Mount))
}

func (m *Manager) raw(d Disk, part byte) string { return "/dev/r" + d.Name + string(part) }

// zero reads exactly size bytes of the raw device and reports the first thing
// that is not a zero byte. A short device or a read error is a refusal too.
func (m *Manager) zero(ctx context.Context, dev string, size uint64) error {
	f, err := os.Open(m.Root + dev)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no device node %s (on bsd.rd: run \"sh MAKEDEV <disk>\" in /dev)", dev)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	var done uint64
	for done < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := buf
		if left := size - done; left < uint64(len(b)) {
			b = b[:left]
		}
		if _, err := io.ReadFull(f, b); err != nil {
			return fmt.Errorf("%s: read at byte %d: %w", dev, done, err)
		}
		for i, c := range b {
			if c != 0 {
				return fmt.Errorf("%s: %w at byte %d", dev, errNotBlank, done+uint64(i))
			}
		}
		done += uint64(len(b))
	}
	return nil
}

var errNotBlank = errors.New("not blank: there is data")

// format labels and formats a disk without a label, after reading all of it.
func (m *Manager) format(ctx context.Context, v schema.Volume, d Disk) (Disk, error) {
	if d.Sectors <= firstSector {
		return d, fmt.Errorf("%s is too small", d.Name)
	}
	m.logf("volume %s: reading all of %s before formatting it", v.Name, d.Name)
	scan, cancel := context.WithTimeout(ctx, slow)
	defer cancel()
	if err := m.zero(scan, m.raw(d, 'c'), d.Size()); err != nil {
		return d, err
	}
	// -R gives the disk a new DUID, which a disk without one loses nothing by;
	// it is used here only. The pack name is what a later boot finds it by.
	dir, err := os.MkdirTemp("", "guest-init-label-*")
	if err != nil {
		return d, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "label")
	write := m.writeFile
	if write == nil {
		write = os.WriteFile
	}
	label := fmt.Sprintf("label: %s\n  a: %d %d 4.2BSD 0\n", v.Name, d.Sectors-firstSector, firstSector)
	// A label cut short must never reach disklabel.
	if err := write(file, []byte(label), 0o600); err != nil {
		return d, err
	}
	if _, err := m.run(ctx, quick, "", disklabelCmd, "-R", d.Name, file); err != nil {
		return d, err
	}
	n, err := m.label(ctx, d.Name)
	if err != nil {
		return d, err
	}
	a, ok := n.part('a')
	if n.DUID == "" || n.Label != v.Name || !ok || a.Type != "4.2BSD" {
		return d, fmt.Errorf("%s: the label was not written as asked", d.Name)
	}
	return n, m.newfs(ctx, v, n)
}

func (m *Manager) newfs(ctx context.Context, v schema.Volume, d Disk) error {
	m.logf("volume %s: newfs on %sa", v.Name, d.Name)
	_, err := m.run(ctx, slow, "", newfsCmd, "-q", m.raw(d, 'a'))
	return err
}

func (m *Manager) fsck(ctx context.Context, d Disk, flags ...string) error {
	_, err := m.run(ctx, slow, "", fsckCmd, append(flags, m.raw(d, 'a'))...)
	return err
}

// check requires a filesystem on partition "a" of a labelled disk. The one
// case it repairs is a first format that stopped between the label and newfs:
// the label carries the name of the volume, holds nothing but "a", and "a" is
// still entirely zero.
func (m *Manager) check(ctx context.Context, v schema.Volume, d Disk) error {
	a, ok := d.part('a')
	if !ok || a.Type != "4.2BSD" {
		return fmt.Errorf("%s has a label without a 4.2BSD partition \"a\": left alone", d.Name)
	}
	fsckErr := m.fsck(ctx, d, "-p")
	if fsckErr == nil {
		return nil
	}
	if !v.Format || v.DUID != "" || d.Label != v.Name || len(d.Parts) != 1 {
		return fsckErr
	}
	scan, cancel := context.WithTimeout(ctx, slow)
	defer cancel()
	if err := m.zero(scan, m.raw(d, 'a'), a.Size*d.SectorSize); err != nil {
		return errors.Join(fsckErr, err)
	}
	return m.newfs(ctx, v, d)
}

// grow extends partition "a" and its filesystem to the end of the disk. The
// label is edited with disklabel -E, which keeps the DUID. growfs runs even
// when the label already reaches the end: a boot may have stopped between both.
//
// The space is read before the label is edited (freeTail), so a label this
// function extended covers space that was found free, and growfs does not read
// it again. That does not hold for a label something else extended: what its
// partition "a" covers beyond the filesystem is taken to be free.
//
// growfs rewrites a filesystem that holds data and cannot be resumed, so once
// started it has no deadline and is not cancelled: the boot waits for it.
func (m *Manager) grow(ctx context.Context, d Disk) error {
	a, _ := d.part('a')
	if len(d.Parts) != 1 {
		return fmt.Errorf("%s: not growing a label with several partitions", d.Name)
	}
	slack := uint64(growSlack) / d.SectorSize
	if d.Sectors-a.Offset-a.Size > slack {
		if err := m.freeTail(ctx, d, a, slow); err != nil {
			return err
		}
		m.logf("volume: growing partition %sa", d.Name)
		// b: the boundaries of the label stay at the old size of the disk until
		// they are set again. c a: change the size of "a" to the maximum.
		if _, err := m.run(ctx, quick, "b\n\n*\nc a\n*\nw\nq\n", disklabelCmd, "-E", d.Name); err != nil {
			return err
		}
		n, err := m.label(ctx, d.Name)
		if err != nil {
			return err
		}
		na, ok := n.part('a')
		if !ok || n.DUID != d.DUID || na.Offset != a.Offset || na.Size <= a.Size {
			return fmt.Errorf("%s: partition \"a\" was not extended", d.Name)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := m.Exec.Run(context.WithoutCancel(ctx), "", growfsCmd, "-y", m.raw(d, 'a'))
	if err != nil {
		var ce *CommandError
		if errors.As(err, &ce) && strings.Contains(ce.Output, "we are not growing") {
			return nil
		}
		return err
	}
	m.logf("volume: filesystem of %sa grown", d.Name)
	return m.fsck(ctx, d, "-f", "-p")
}

// mountpoint creates the directory if needed and refuses one that a user other
// than the administrator could redirect: every component must be a real
// directory, owned by TrustedUID and writable by it alone. The directory itself
// must be empty, so that the mount hides nothing.
func (m *Manager) mountpoint(p string) error {
	if err := schema.ValidMountPath(p); err != nil {
		return err
	}
	cur := "/"
	for _, name := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		cur = path.Join(cur, name)
		fi, err := os.Lstat(m.Root + cur)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(m.Root+cur, 0o755); err != nil {
				return err
			}
			fi, err = os.Lstat(m.Root + cur)
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("mount point %s: %s is not a directory (a symbolic link is refused)", p, cur)
		}
		if err := trusted(fi, m.TrustedUID); err != nil {
			return fmt.Errorf("mount point %s: %s %w", p, cur, err)
		}
	}
	es, err := os.ReadDir(m.Root + p)
	if err != nil {
		return err
	}
	if len(es) > 0 {
		return fmt.Errorf("mount point %s is not empty", p)
	}
	return nil
}

// permissions sets the owner and mode of the root directory of the mounted
// volume.
func (m *Manager) permissions(v schema.Volume) error {
	p := m.Root + v.Mount
	if v.Owner != "" {
		uid, gid, err := m.Owner(v.Owner)
		if err != nil {
			return fmt.Errorf("owner: %w", err)
		}
		chown := m.chown
		if chown == nil {
			chown = os.Lchown
		}
		if err := chown(p, uid, gid); err != nil {
			return err
		}
	}
	if v.Mode != nil {
		return os.Chmod(p, fs.FileMode(*v.Mode))
	}
	return nil
}
