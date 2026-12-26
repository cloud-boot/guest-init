package grow

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	diskName   = regexp.MustCompile(`^[a-z]{1,8}[0-9]{1,4}$`)
	diskDevice = regexp.MustCompile(`^/dev/([a-z]{1,8}[0-9]{1,4})[a-p]$`)
	ramDisk    = regexp.MustCompile(`^rd[0-9]+$`)
)

type mountEntry struct {
	device, point, fstype string
	flags                 []string
}

// parseMounts reads the output of mount(8). A line it does not understand makes
// the whole table unusable: it could be the partition about to be written.
func parseMounts(out []byte) ([]mountEntry, error) {
	var mounts []mountEntry
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		device, rest, ok := strings.Cut(line, " on ")
		i := strings.LastIndex(rest, " type ")
		if !ok || i < 0 || device == "" || rest[:i] == "" {
			return nil, refuse("mount: unreadable line %q", line)
		}
		fstype, flags, ok := strings.Cut(rest[i+len(" type "):], " (")
		flags, closed := strings.CutSuffix(flags, ")")
		if !ok || !closed || fstype == "" {
			return nil, refuse("mount: unreadable line %q", line)
		}
		mounts = append(mounts, mountEntry{device, rest[:i], fstype, strings.Split(flags, ", ")})
	}
	return mounts, nil
}

// rootDisk returns the disk holding /. A RAM disk root (bsd.rd) has no system
// disk, and no other disk may be taken for it.
func rootDisk(mounts []mountEntry) (string, error) {
	var roots []string
	for _, m := range mounts {
		if m.point == "/" {
			roots = append(roots, m.device)
		}
	}
	if len(roots) != 1 {
		return "", refuse("%d filesystems mounted on /", len(roots))
	}
	s := diskDevice.FindStringSubmatch(roots[0])
	if s == nil {
		return "", refuse("root %q is not a disk partition", roots[0])
	}
	if ramDisk.MatchString(s[1]) {
		return "", refuse("root is the RAM disk %s, there is no system disk to grow", s[1])
	}
	return s[1], nil
}

// mountOptions turns the flags mount(8) prints into the -o argument that mounts
// the filesystem the same way again.
func mountOptions(flags []string) (string, error) {
	var opts []string
	for _, f := range flags {
		switch f {
		case "local":
		case "nodev", "nosuid", "noexec", "noatime", "wxallowed", "softdep", "noperm":
			opts = append(opts, f)
		case "synchronous":
			opts = append(opts, "sync")
		case "asynchronous":
			opts = append(opts, "async")
		default:
			return "", refuse("mount option %q cannot be restored", f)
		}
	}
	return strings.Join(opts, ","), nil
}

type diskGeometry struct {
	sectors      uint64
	heads, track uint32
}

// parseDisklabel reads the disk size and geometry from disklabel(8) output. The
// kernel puts the real size of the disk there, whatever the label on disk says.
func parseDisklabel(out []byte) (diskGeometry, error) {
	want := map[string]uint64{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(line, ": ")
		switch key {
		case "bytes/sector", "sectors/track", "tracks/cylinder", "total sectors":
		default:
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if _, seen := want[key]; !ok || err != nil || seen {
			return diskGeometry{}, refuse("disklabel: unreadable or repeated %q", key)
		}
		want[key] = n
	}
	if len(want) != 4 {
		return diskGeometry{}, refuse("disklabel: size or geometry missing")
	}
	if want["bytes/sector"] != sectorSize {
		return diskGeometry{}, refuse("%d-byte sectors are not supported", want["bytes/sector"])
	}
	geo := diskGeometry{sectors: want["total sectors"]}
	// The geometry only changes how the CHS address is written: an address it
	// cannot express is saturated by the MBR writer.
	if h, s := want["tracks/cylinder"], want["sectors/track"]; h <= math.MaxUint32 && s <= math.MaxUint32 {
		geo.heads, geo.track = uint32(h), uint32(s)
	}
	return geo, nil
}
