package volume

import (
	"strings"
	"testing"
)

const sampleLabel = `# /dev/rsd1c:
type: SCSI
disk: SCSI disk
label: data
duid: 0123456789abcdef
flags:
bytes/sector: 512
sectors/track: 63
total sectors: 2048 # total bytes: 1.0M
boundstart: 64
boundend: 2048

16 partitions:
#                size           offset  fstype [fsize bsize   cpg]
  a:             1984               64  4.2BSD   2048 16384     1 # /data
  c:             2048                0  unused
`

func TestParseLabel(t *testing.T) {
	d, err := parseLabel("sd1", sampleLabel)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := d.part('a')
	if d.DUID != "0123456789abcdef" || d.Label != "data" || d.Size() != 1<<20 || len(d.Parts) != 1 || !ok || a != (Part{'a', 1984, 64, "4.2BSD"}) {
		t.Fatalf("%+v", d)
	}
	for _, bad := range [][2]string{
		{"duid: 0123456789abcdef", "duid: nope"},
		{"duid: 0123456789abcdef", "uid: x"},
		{"bytes/sector: 512", "bytes/sector: 513"},
		{"bytes/sector: 512", "bytes/sector: x"},
		{"total sectors: 2048", "total sectors: 0"},
		{"total sectors: 2048", "total sectors: 18446744073709551615"},
		{"1984               64", "1985               64"},
		{"1984               64", "18446744073709551615 64"},
		{"1984               64", "x 64"},
		{"  a:", "  ab:"},
		{"  a:             1984               64  4.2BSD   2048 16384     1 # /data", "  a: 1"},
	} {
		if _, err := parseLabel("sd1", strings.Replace(sampleLabel, bad[0], bad[1], 1)); err == nil {
			t.Fatalf("%q accepted", bad[1])
		}
	}
	// A number that does not parse is reported as such, not as a later check.
	for _, key := range []string{"bytes/sector", "total sectors"} {
		_, err := parseLabel("sd1", strings.Replace(sampleLabel, key+": ", key+": x", 1))
		if err == nil || !strings.Contains(err.Error(), "sd1: "+key+": ") {
			t.Fatal(key, err)
		}
	}
}

func TestIsDUID(t *testing.T) {
	if !isDUID("0123456789abcdef") {
		t.Fatal("a duid refused")
	}
	for _, bad := range []string{"", "0123456789abcde", "0123456789abcdef0", "0123456789abcdeg", "0123456789abcdeF", "0123456789abcde/", "0123456789abcde:", "0123456789abcde`"} {
		if isDUID(bad) {
			t.Fatalf("%q is a duid", bad)
		}
	}
}

func TestParseDiskNames(t *testing.T) {
	got, err := parseDiskNames("sd", "sd0:0123456789abcdef,cd0:,sd12:,rd0:0123456789abcdef\n")
	if err != nil || strings.Join(got, " ") != "sd0 sd12" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"sd0", "sd0:zz", "sd0:,sd0:", ":"} {
		if _, err := parseDiskNames("sd", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, not := range []string{"sd", "sda", "sd1000", "xsd1"} {
		if isDiskName("sd", not) {
			t.Errorf("%q is a disk", not)
		}
	}
}

func TestParseMounts(t *testing.T) {
	ms, err := parseMounts("/dev/sd1a (0123456789abcdef.a) on /data type ffs (local)\n/dev/rd0a on / type ffs (local)\n")
	if err != nil || len(ms) != 2 || ms[0].on != "/data" {
		t.Fatal(ms, err)
	}
	if !ms[0].uses(Disk{Name: "sd1"}) || !ms[0].uses(Disk{Name: "x", DUID: "0123456789abcdef"}) || ms[0].uses(Disk{Name: "sd"}) || ms[1].uses(Disk{Name: "sd1"}) {
		t.Fatal("uses")
	}
	// The empty origin comes first: it is the case that parses without a panic.
	for _, bad := range []string{" on / type ffs", "x", "a on b"} {
		if _, err := parseMounts(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func FuzzParseLabel(f *testing.F) {
	f.Add(sampleLabel)
	f.Fuzz(func(t *testing.T, s string) {
		d, err := parseLabel("sd1", s)
		if err != nil {
			return
		}
		if d.DUID != "" && !isDUID(d.DUID) || d.Size()/d.SectorSize != d.Sectors {
			t.Fatalf("%+v", d)
		}
		for _, p := range d.Parts {
			if p.Offset+p.Size > d.Sectors || p.Offset+p.Size < p.Offset {
				t.Fatalf("partition outside the disk: %+v", p)
			}
		}
	})
}

func FuzzParseDiskNames(f *testing.F) {
	f.Add("sd0:0123456789abcdef,sd1:,cd0:")
	f.Fuzz(func(t *testing.T, s string) {
		names, err := parseDiskNames("sd", s)
		if err != nil {
			return
		}
		for _, n := range names {
			if !isDiskName("sd", n) {
				t.Fatalf("%q", n)
			}
		}
	})
}

func FuzzParseMounts(f *testing.F) {
	f.Add("/dev/sd1a (0123456789abcdef.a) on /data type ffs (local)\n")
	f.Fuzz(func(t *testing.T, s string) {
		ms, err := parseMounts(s)
		if err != nil {
			return
		}
		for _, m := range ms {
			m.uses(Disk{Name: "sd1", DUID: "0123456789abcdef"})
		}
	})
}
