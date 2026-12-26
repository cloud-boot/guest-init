package volume

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// Choice is the one disk a volume designates.
type Choice struct {
	Disk Disk
	// Blank is set when the disk has no label: it is only a candidate for a
	// first format, and nothing is known yet about its content.
	Blank bool
}

// Selector picks the disk of a volume among the candidates, or refuses. It
// never guesses: zero or several matches are an error. mounted reports whether
// a disk is in use.
type Selector interface {
	Select(v schema.Volume, disks []Disk, mounted func(Disk) bool) (Choice, error)
}

// selectorFor returns the selector the volume names.
func selectorFor(v schema.Volume) Selector {
	if v.DUID != "" {
		return byDUID{}
	}
	return bySize{}
}

type byDUID struct{}

func (byDUID) Select(v schema.Volume, disks []Disk, _ func(Disk) bool) (Choice, error) {
	var found []Disk
	for _, d := range disks {
		if d.DUID == v.DUID {
			found = append(found, d)
		}
	}
	return one(found, "with duid "+v.DUID)
}

// bySize finds a volume by the pack name an earlier first format gave its
// label, and at first contact by its expected size.
type bySize struct{}

func (bySize) Select(v schema.Volume, disks []Disk, mounted func(Disk) bool) (Choice, error) {
	var named []Disk
	for _, d := range disks {
		if d.DUID != "" && d.Label == v.Name {
			named = append(named, d)
		}
	}
	if len(named) > 0 {
		return one(named, "labelled "+v.Name)
	}
	var blank []Disk
	for _, d := range disks {
		if d.DUID == "" && d.Size() == v.Size && !mounted(d) {
			blank = append(blank, d)
		}
	}
	c, err := one(blank, fmt.Sprintf("without a label of %d bytes (and none is labelled %s)", v.Size, v.Name))
	c.Blank = true
	return c, err
}

var errNoDisk = errors.New("no disk")

func one(found []Disk, what string) (Choice, error) {
	switch len(found) {
	case 0:
		return Choice{}, fmt.Errorf("%w %s", errNoDisk, what)
	case 1:
		return Choice{Disk: found[0]}, nil
	}
	names := make([]string, len(found))
	for i, d := range found {
		names[i] = d.Name
	}
	return Choice{}, fmt.Errorf("several disks %s: %s; refusing to guess", what, strings.Join(names, ", "))
}
