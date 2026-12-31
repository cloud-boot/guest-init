package platform

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/netdata"
	"github.com/go-openbsd/kernel/ifnet"
)

// noInterfaces answers only the listing, with nothing in it.
type noInterfaces struct{ Kernel }

func (noInterfaces) Interfaces() ([]ifnet.Interface, error) { return nil, nil }

// twins lists two interfaces with one MAC.
type twins struct {
	Kernel
	mac net.HardwareAddr
}

func (k twins) Interfaces() ([]ifnet.Interface, error) {
	return []ifnet.Interface{ifnet.NewInterface(1, "vio0", k.mac, 0, 0), ifnet.NewInterface(2, "vio1", k.mac, 0, 0)}, nil
}

// A link matching two interfaces is refused, not given to the first.
func TestNamesAmbiguous(t *testing.T) {
	mac := net.HardwareAddr{0xfa, 0x16, 0x3e, 0, 0, 1}
	got, err := names(twins{mac: mac}, &netdata.Config{Links: []netdata.Link{{ID: "a", MAC: mac}}})
	if err == nil || !strings.Contains(err.Error(), "matches 2 physical interfaces") {
		t.Fatalf("%q %v", got, err)
	}
}

// What a file holds beyond the description is tolerated only where nothing
// fixed is wanted, and only as autoconfiguration.
func TestSatisfiedExtraLines(t *testing.T) {
	address := []netip.Prefix{netip.MustParsePrefix("10.0.0.5/24")}
	for current, f := range map[string]*iface{
		"inet 10.0.0.5 255.255.255.0\ninet autoconf\n": {lines: []string{"inet 10.0.0.5 255.255.255.0"}, static: address},
		"vnetid 7 parent vio0\nup\ninet autoconf\n":    {lines: []string{"vnetid 7 parent vio0", "up"}, vlan: true},
		"inet autoconf\ninet 10.9.9.9 255.0.0.0\n":     {lines: []string{"inet autoconf"}},
	} {
		if satisfied([]byte(current), f) {
			t.Errorf("%q satisfies %q", current, f.lines)
		}
	}
}

// The plan alone says that a family is autoconfigured: nothing has to be read
// from the system to know what the files about to be written hold.
func TestAutoconfFromPlan(t *testing.T) {
	for a, f := range []*iface{{auto4: true}, {auto6: true}} {
		got, err := autoconf(noInterfaces{}, Host{}, &netPlan{ifaces: []*iface{f}}, a)
		if err != nil || !got {
			t.Errorf("family %d: %v %v", a, got, err)
		}
	}
}
