package volume

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Part is one partition of a disklabel, in sectors.
type Part struct {
	Letter       byte
	Size, Offset uint64
	Type         string
}

// Disk is one candidate disk, as disklabel(8) describes it.
type Disk struct {
	Name       string // "sd1"
	DUID       string // 16 lower-case hex digits, "" when the disk has no label
	Label      string // the pack name of the label
	SectorSize uint64
	Sectors    uint64
	Parts      []Part // every partition of non-zero size except "c"

	// PCIAddress and Serial identify a disk to the hypervisor. Nothing fills
	// them yet: the mapping from a PCI address to sdN is not proven on
	// OpenBSD, and no source of the host's serial is read.
	PCIAddress, Serial string
}

// Size is the capacity in bytes. parseLabel refuses a product that overflows.
func (d Disk) Size() uint64 { return d.SectorSize * d.Sectors }

// part returns the partition with this letter.
func (d Disk) part(l byte) (Part, bool) {
	for _, p := range d.Parts {
		if p.Letter == l {
			return p, true
		}
	}
	return Part{}, false
}

// parseLabel reads the output of "disklabel sdN".
func parseLabel(name, out string) (Disk, error) {
	d := Disk{Name: name}
	var haveDUID, inParts bool
	for _, line := range strings.Split(out, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		val = strings.TrimSpace(val)
		if inParts {
			p, err := parsePart(key, val)
			if err != nil {
				return d, fmt.Errorf("%s: %w", name, err)
			}
			if p.Letter != 'c' {
				d.Parts = append(d.Parts, p)
			}
			continue
		}
		var err error
		switch key {
		case "label":
			d.Label = val
		case "duid":
			if !isDUID(val) {
				return d, fmt.Errorf("%s: bad duid %q", name, val)
			}
			haveDUID = true
			if val != zeroDUID {
				d.DUID = val
			}
		case "bytes/sector":
			d.SectorSize, err = strconv.ParseUint(val, 10, 32)
		case "total sectors":
			n, _, _ := strings.Cut(val, " ")
			d.Sectors, err = strconv.ParseUint(n, 10, 64)
		default:
			if strings.HasSuffix(key, " partitions") {
				inParts = true
			}
		}
		if err != nil {
			return d, fmt.Errorf("%s: %s: %w", name, key, err)
		}
	}
	switch d.SectorSize {
	case 512, 1024, 2048, 4096:
	default:
		return d, fmt.Errorf("%s: sector size %d", name, d.SectorSize)
	}
	if !haveDUID || d.Sectors == 0 || d.Sectors > math.MaxInt64/d.SectorSize {
		return d, errors.New(name + ": unreadable disklabel")
	}
	for _, p := range d.Parts {
		if p.Offset > d.Sectors || p.Size > d.Sectors-p.Offset {
			return d, fmt.Errorf("%s: partition %c is outside the disk", name, p.Letter)
		}
	}
	return d, nil
}

// parsePart reads "  a:   2097088   64  4.2BSD 2048 16384 12960 # /data".
func parsePart(key, val string) (Part, error) {
	key = strings.TrimSpace(key)
	f := strings.Fields(val)
	if len(key) != 1 || len(f) < 3 {
		return Part{}, fmt.Errorf("bad partition line %q", key)
	}
	size, e1 := strconv.ParseUint(f[0], 10, 64)
	off, e2 := strconv.ParseUint(f[1], 10, 64)
	if e1 != nil || e2 != nil {
		return Part{}, fmt.Errorf("partition %s: bad numbers", key)
	}
	return Part{Letter: key[0], Size: size, Offset: off, Type: f[2]}, nil
}

const zeroDUID = "0000000000000000"

func isDUID(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// isDiskName reports whether s is prefix followed by a unit number.
func isDiskName(prefix, s string) bool {
	n, ok := strings.CutPrefix(s, prefix)
	if !ok || n == "" || len(n) > 3 {
		return false
	}
	for i := 0; i < len(n); i++ {
		if n[i] < '0' || n[i] > '9' {
			return false
		}
	}
	return true
}

// parseDiskNames reads hw.disknames ("sd0:e85d,sd1:") and returns the disks of
// the wanted kind, in order.
func parseDiskNames(prefix, out string) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	for _, f := range strings.Split(strings.TrimSpace(out), ",") {
		if f == "" {
			continue
		}
		name, duid, ok := strings.Cut(f, ":")
		if !ok || duid != "" && !isDUID(duid) || name == "" || seen[name] {
			return nil, fmt.Errorf("hw.disknames: bad entry %q", f)
		}
		seen[name] = true
		if isDiskName(prefix, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// mount is one line of mount(8).
type mountEntry struct {
	from, spec, on string
}

// parseMounts reads "/dev/sd1a (duid.a) on /data type ffs (local)". A line it
// cannot read is an error: which disks are in use would be unknown.
func parseMounts(out string) ([]mountEntry, error) {
	var ms []mountEntry
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		from, rest, ok := strings.Cut(line, " on ")
		i := strings.LastIndex(rest, " type ")
		if !ok || i <= 0 || from == "" {
			return nil, fmt.Errorf("mount: unreadable line %q", line)
		}
		m := mountEntry{from: from, on: rest[:i]}
		if f, spec, ok := strings.Cut(from, " ("); ok {
			m.from, m.spec = f, strings.TrimSuffix(spec, ")")
		}
		ms = append(ms, m)
	}
	return ms, nil
}

// uses reports whether the entry is a partition of d.
func (m mountEntry) uses(d Disk) bool {
	for _, s := range []string{m.from, m.spec} {
		if n, ok := strings.CutPrefix(s, "/dev/"); ok && len(n) == len(d.Name)+1 && strings.HasPrefix(n, d.Name) {
			return true
		}
		if d.DUID != "" && len(s) == 18 && strings.HasPrefix(s, d.DUID+".") {
			return true
		}
	}
	return false
}
