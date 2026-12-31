package platform_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/netdata"
	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/go-openbsd/kernel/ifnet"
)

var (
	lease  = netip.MustParsePrefix("10.0.0.5/24")
	leased = netip.MustParseAddr("10.0.0.1")
)

type nic struct {
	name         string
	index        int
	mac          string
	up           bool
	auto4, auto6 bool
	mtu          int
	addrs        []netip.Prefix
	parent       string
	tag          int
}

// fakeNet is an OpenBSD kernel, as far as the network step can see it.
type fakeNet struct {
	t      *testing.T
	dir    string
	nics   []*nic
	routes []ifnet.Route
	// withdraw holds the interfaces whose leased address dhcpleased has yet
	// to remove: it does so asynchronously, before a later event.
	withdraw map[string]bool
	stuck    bool // dhcpleased never does
	// nextErr is returned, once, by the event that reports the withdrawal.
	nextErr error
	// failOn fails every kernel change starting with it.
	failOn string
	// deafOn makes every kernel change starting with it succeed with no effect.
	deafOn string
	ran    []string
	// op counts writes and kernel changes; the failAt-th fails (or panics).
	op, failAt int
	crash      bool
	// deaf makes that many AddAddress calls succeed with no effect.
	deaf int
	// attach makes adding an IPv6 address also attach the derived link-local
	// to an interface that has none, as in6_ifattach does.
	attach bool
	// noVLAN fails reading any VLAN; a deaf AddAddress sets it to afterDeaf.
	noVLAN, afterDeaf error
	// durable makes Replace the real, synced one.
	durable  bool
	replaced []string // what was made durable
	// reads counts questions and file reads; the failRead-th fails.
	reads, failRead int
	// autoAddr are the IPv6 addresses slaacd put there; vanish is removed as
	// its flags are asked.
	autoAddr []netip.Prefix
	vanish   netip.Addr
	// duplicated is an IPv6 address another host on the link already holds.
	duplicated netip.Addr
	// later are what happens once nothing is left to withdraw, one an event.
	later   []func() error
	chowned [][2]int
}

var errInjected = errors.New("injected")

// cloned matches the names of a cloner's interfaces. The kernel hides
// IFXF_CLONED from programs, so ifnet marks an interface from its name and the
// list of cloners, and the fake does the same: nothing else tells a VLAN from
// the hardware whose MAC it carries.
var cloned = regexp.MustCompile(`^(bridge|carp|enc|lo|pflog|svlan|trunk|veb|vlan|vport|wg)(0|[1-9][0-9]*)$`)

func (f *fakeNet) tick() error {
	f.op++
	if f.op == f.failAt {
		if f.crash {
			panic(errInjected)
		}
		return errInjected
	}
	return nil
}

func (f *fakeNet) do(format string, args ...any) error {
	what := fmt.Sprintf(format, args...)
	f.ran = append(f.ran, what)
	if f.failOn != "" && strings.HasPrefix(what, f.failOn) {
		return errInjected
	}
	return f.tick()
}

type faultFiles struct {
	*confine.Root
	f *fakeNet
}

func (r faultFiles) WriteFile(p string, b []byte, m fs.FileMode) error {
	if err := r.f.tick(); err != nil {
		return err
	}
	return r.Root.WriteFile(p, b, m)
}

func (r faultFiles) Replace(o, n string) error {
	if err := r.f.tick(); err != nil {
		return err
	}
	// The sync itself is confine's, and tested there. Here it is what takes the
	// minutes: the fault tests apply the step hundreds of times.
	r.f.replaced = append(r.f.replaced, n)
	if r.f.durable {
		return r.Root.Replace(o, n)
	}
	return r.Root.Rename(o, n)
}

func (f *fakeNet) file(p string) string {
	b, err := os.ReadFile(filepath.Join(f.dir, p))
	if errors.Is(err, fs.ErrNotExist) {
		return "<none>"
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fakeNet) put(p, s string) {
	p = filepath.Join(f.dir, p)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o640); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeNet) nic(name string) *nic {
	for _, n := range f.nics {
		if n.name == name {
			return n
		}
	}
	return nil
}

func (f *fakeNet) must(name string) (*nic, error) {
	if n := f.nic(name); n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("no interface %s", name)
}

func (f *fakeNet) remove(name string) {
	n := f.nic(name)
	f.nics = slices.DeleteFunc(f.nics, func(m *nic) bool { return m == n })
	f.routes = slices.DeleteFunc(f.routes, func(r ifnet.Route) bool { return r.Index == n.index })
}

func (f *fakeNet) plug(name, mac string) *nic {
	n := &nic{name: name, index: 1, mac: mac, mtu: 1500}
	for _, m := range f.nics {
		n.index = max(n.index, m.index+1)
	}
	f.nics = append(f.nics, n)
	return n
}

func (f *fakeNet) Interfaces() ([]ifnet.Interface, error) {
	if err := f.read(); err != nil {
		return nil, err
	}
	var out []ifnet.Interface
	for _, n := range f.nics {
		m, err := net.ParseMAC(n.mac)
		if err != nil {
			return nil, err
		}
		var flags, x uint32
		if n.up {
			flags |= ifnet.FlagUp
		}
		if n.auto4 {
			x |= ifnet.XFlagAutoconf4
		}
		if n.auto6 {
			x |= ifnet.XFlagAutoconf6
		}
		if cloned.MatchString(n.name) {
			x |= ifnet.XFlagCloned
		}
		i := ifnet.NewInterface(n.index, n.name, m, flags, x)
		i.MTU = n.mtu
		out = append(out, i)
	}
	return out, nil
}

func (f *fakeNet) Addresses() ([]ifnet.Address, error) {
	if err := f.read(); err != nil {
		return nil, err
	}
	var out []ifnet.Address
	for _, n := range f.nics {
		for _, p := range n.addrs {
			out = append(out, ifnet.Address{Index: n.index, Prefix: p})
		}
	}
	return out, nil
}

func (f *fakeNet) AddressFlags6(name string, a netip.Addr) (uint32, error) {
	if err := f.read(); err != nil {
		return 0, err
	}
	is := func(p netip.Prefix) bool { return p.Addr() == a }
	if a == f.vanish {
		n := f.nic(name)
		n.addrs = slices.DeleteFunc(n.addrs, is)
		return 0, syscall.EADDRNOTAVAIL
	}
	if slices.ContainsFunc(f.autoAddr, is) {
		return ifnet.Addr6Autoconf, nil
	}
	if a == f.duplicated {
		return ifnet.Addr6Duplicated, nil
	}
	return 0, nil
}

func (f *fakeNet) Routes(v6 bool) ([]ifnet.Route, error) {
	if err := f.read(); err != nil {
		return nil, err
	}
	var out []ifnet.Route
	for _, r := range f.routes {
		if r.Dst.Addr().Is6() == v6 {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeNet) change(name, what string, set func(*nic)) error {
	if err := f.do("%s", what); err != nil {
		return err
	}
	n, err := f.must(name)
	if err == nil && (f.deafOn == "" || !strings.HasPrefix(what, f.deafOn)) {
		set(n)
	}
	return err
}

func (f *fakeNet) SetUp(name string, up bool) error {
	return f.change(name, fmt.Sprintf("up %s %v", name, up), func(n *nic) { n.up = up })
}

func (f *fakeNet) SetMTU(name string, mtu int) error {
	return f.change(name, fmt.Sprintf("mtu %s %d", name, mtu), func(n *nic) { n.mtu = mtu })
}

func (f *fakeNet) SetMAC(name string, mac net.HardwareAddr) error {
	return f.change(name, fmt.Sprintf("lladdr %s %s", name, mac), func(n *nic) { n.mac = mac.String() })
}

func (f *fakeNet) SetAutoconf4(name string, on bool) error {
	return f.change(name, fmt.Sprintf("autoconf4 %s %v", name, on), func(n *nic) {
		n.auto4 = on
		if !on {
			f.withdraw[name+"/4"] = true
			return
		}
		delete(f.withdraw, name+"/4")
		if !slices.Contains(n.addrs, lease) {
			n.addrs = append(n.addrs, lease)
		}
		dhcp := ifnet.NewRoute(netip.MustParsePrefix("0.0.0.0/0"), leased, n.index, true)
		if !slices.Contains(f.routes, dhcp) {
			f.routes = append(f.routes, dhcp)
		}
	})
}

func (f *fakeNet) SetAutoconf6(name string, on bool) error {
	return f.change(name, fmt.Sprintf("autoconf6 %s %v", name, on), func(n *nic) {
		n.auto6 = on
		if !on {
			f.withdraw[name+"/6"] = true
		}
	})
}

func (f *fakeNet) Create(name string) error {
	if err := f.do("create %s", name); err != nil {
		return err
	}
	f.plug(name, "fe:e1:ba:d0:00:00")
	return nil
}

func (f *fakeNet) Destroy(name string) error {
	if err := f.do("destroy %s", name); err != nil {
		return err
	}
	f.remove(name)
	return nil
}

func (f *fakeNet) SetVLAN(name, parent string, tag int) error {
	return f.change(name, fmt.Sprintf("vlan %s %s %d", name, parent, tag), func(n *nic) {
		n.parent, n.tag, n.mac = parent, tag, f.nic(parent).mac
	})
}

func (f *fakeNet) VLAN(name string) (string, int, error) {
	if err := f.read(); err != nil {
		return "", 0, err
	}
	n, err := f.must(name)
	if err != nil || f.noVLAN != nil {
		return "", 0, errors.Join(err, f.noVLAN)
	}
	if n.parent == "" {
		return "", 0, syscall.EADDRNOTAVAIL
	}
	return n.parent, n.tag, nil
}

func (f *fakeNet) AddAddress(name string, p netip.Prefix) error {
	return f.change(name, fmt.Sprintf("address %s %s", name, p), func(n *nic) {
		if f.deaf > 0 {
			f.deaf--
			f.noVLAN = f.afterDeaf
			return
		}
		if f.attach && p.Addr().Is6() && !f.linkLocal(n.name) {
			withLinkLocals(f, n.name)
		}
		n.addrs = append(n.addrs, p)
	})
}

func (f *fakeNet) DeleteAddress(name string, a netip.Addr) error {
	return f.change(name, fmt.Sprintf("delete %s %s", name, a), func(n *nic) {
		n.addrs = slices.DeleteFunc(n.addrs, func(p netip.Prefix) bool { return p.Addr() == a })
	})
}

func (f *fakeNet) AddRoute(dst netip.Prefix, gw netip.Addr, index int) error {
	if err := f.do("route %s %s", dst, gw); err != nil {
		return err
	}
	f.routes = append(f.routes, ifnet.NewRoute(dst, gw, index, true))
	return nil
}

func (f *fakeNet) DeleteRoute(dst netip.Prefix, gw netip.Addr, index int) error {
	if err := f.do("unroute %s %s", dst, gw); err != nil {
		return err
	}
	f.routes = slices.DeleteFunc(f.routes, func(r ifnet.Route) bool { return r.Dst == dst && r.Gateway == gw })
	return nil
}

func (f *fakeNet) Watch() (platform.Watcher, error) { return fakeWatcher{f}, f.read() }

type fakeWatcher struct{ f *fakeNet }

func (fakeWatcher) Close() error { return nil }

// Next lets dhcpleased withdraw, else waits for the deadline.
func (w fakeWatcher) Next(ctx context.Context) (ifnet.Event, error) {
	if len(w.f.withdraw) == 0 && len(w.f.later) > 0 {
		next := w.f.later[0]
		w.f.later = w.f.later[1:]
		return ifnet.Event{}, next()
	}
	for key := range w.f.withdraw {
		if w.f.stuck {
			break
		}
		delete(w.f.withdraw, key)
		name, family, _ := strings.Cut(key, "/")
		n := w.f.nic(name)
		n.addrs = slices.DeleteFunc(n.addrs, func(p netip.Prefix) bool {
			return family == "4" && p == lease || family == "6" && slices.Contains(w.f.autoAddr, p)
		})
		// The kernel drops the routes through the address with it.
		w.f.routes = slices.DeleteFunc(w.f.routes, func(r ifnet.Route) bool {
			return family == "4" && r.Index == n.index && lease.Masked().Contains(r.Gateway)
		})
		err := w.f.nextErr
		w.f.nextErr = nil
		return ifnet.Event{Kind: ifnet.AddressRemoved, Index: n.index}, err
	}
	<-ctx.Done()
	return ifnet.Event{}, ctx.Err()
}

func (f *fakeNet) ops() *platform.NetworkOps {
	return &platform.NetworkOps{
		Open:      func() (platform.Kernel, error) { return f, nil },
		LeaseWait: 20 * time.Millisecond,
		Settle:    time.Millisecond,
	}
}

func emptyNet(t *testing.T) *fakeNet {
	t.Helper()
	// The code under test runs on OpenBSD, and looks for hostname.<lladdr>:
	// Windows cannot name a file with colons.
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot name /etc/hostname.<lladdr>")
	}
	return &fakeNet{t: t, dir: t.TempDir(), withdraw: map[string]bool{}}
}

// newNet is a stock image: one DHCP interface holding its lease.
func newNet(t *testing.T) *fakeNet {
	f := emptyNet(t)
	n := f.plug("vio0", "fa:16:3e:00:00:01")
	n.up, n.auto4, n.addrs = true, true, []netip.Prefix{lease}
	f.plug("vio1", "fa:16:3e:00:00:02")
	f.plug("vlan9", "fa:16:3e:00:00:01") // shares vio0's MAC
	f.routes = []ifnet.Route{ifnet.NewRoute(netip.MustParsePrefix("0.0.0.0/0"), leased, n.index, true)}
	f.put("etc/hostname.vio0", "inet autoconf\n")
	f.put("var/db/dhcpleased/vio0", "version: 2\nip: 10.0.0.5\nmask: 255.255.255.0\n")
	f.put("etc/resolv.conf", "search example\nnameserver 192.0.2.1\nnameserver 10.0.0.9 # resolvd: vio0\n")
	return f
}

func (f *fakeNet) apply(doc string, live bool) error {
	f.t.Helper()
	c, err := netdata.Parse([]byte(doc))
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := confine.Open(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Close()
	h := platform.Host{Root: faultFiles{r, f}, Live: live, Logf: f.t.Logf}
	return f.ops().Apply(context.Background(), h, c, "/state/i1")
}

// running is the kernel's state, in a form to compare.
func (f *fakeNet) running() string {
	var out []string
	for _, n := range f.nics {
		addrs := make([]string, len(n.addrs))
		for i, a := range n.addrs {
			addrs[i] = a.String()
		}
		slices.Sort(addrs)
		out = append(out, fmt.Sprintf("%s up=%v auto=%v,%v mtu=%d mac=%s vlan=%s/%d %v",
			n.name, n.up, n.auto4, n.auto6, n.mtu, n.mac, n.parent, n.tag, addrs))
	}
	for _, r := range f.routes {
		out = append(out, fmt.Sprintf("%s via %s", r.Dst, r.Gateway))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

const (
	static = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01","mtu":1450}],
	"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0",
	"routes":[{"network":"0.0.0.0","netmask":"0.0.0.0","gateway":"10.0.0.1"},{"network":"172.16.0.0","netmask":"255.255.0.0","gateway":"10.0.0.254"}],
	"services":[{"type":"dns","address":"10.0.0.2"}]},
	{"type":"ipv6","link":"a","ip_address":"2001:db8::5","netmask":"ffff:ffff:ffff:ffff::",
	"routes":[{"network":"::","netmask":"::","gateway":"fe80::1"}]}]}`
	wantStatic  = "mtu 1450\ninet 10.0.0.5 255.255.255.0\ninet6 2001:db8::5 64\n!route -qn add -inet 172.16.0.0/16 10.0.0.254\n"
	wantRunning = `0.0.0.0/0 via 10.0.0.1
172.16.0.0/16 via 10.0.0.254
::/0 via fe80::1
vio0 up=true auto=false,false mtu=1450 mac=fa:16:3e:00:00:01 vlan=/0 [10.0.0.5/24 2001:db8::5/64]
vio1 up=false auto=false,false mtu=1500 mac=fa:16:3e:00:00:02 vlan=/0 []
vlan9 up=false auto=false,false mtu=1500 mac=fa:16:3e:00:00:01 vlan=/0 []`
	vlan = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:02"},
	{"id":"v","type":"vlan","vlan_id":7,"vlan_link":"a","vlan_mac_address":"fa:16:3e:00:00:07"}],
	"networks":[{"type":"ipv4","link":"v","ip_address":"192.0.2.7","netmask":"255.255.255.0"}]}`
)

func TestOpenBSDStatic(t *testing.T) {
	f := newNet(t)
	f.durable = true
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
	// The files netstart reads are the ones that must survive a power cut.
	for _, p := range []string{"/etc/hostname.vio0", "/etc/mygate"} {
		if !slices.ContainsFunc(f.replaced, func(s string) bool { return strings.HasSuffix("/"+s, p) }) {
			t.Errorf("%s was not made durable: %q", p, f.replaced)
		}
	}
	for p, want := range map[string]string{
		"etc/hostname.vio0":                     wantStatic,
		"etc/mygate":                            "10.0.0.1\nfe80::1%vio0\n",
		"etc/resolv.conf":                       "nameserver 10.0.0.2\nsearch example\nnameserver 10.0.0.9 # resolvd: vio0\n",
		"state/i1/network.backup/hostname.vio0": "inet autoconf\n",
		"state/i1/network.journal":              "<none>",
		"etc/hostname.vio1":                     "<none>",
	} {
		if got := f.file(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// The leased address was identical to the static one and survives.
	if got := f.running(); got != wantRunning {
		t.Errorf("running:\n%s", got)
	}
	ran := len(f.ran)
	if err := f.apply(static, true); err != nil || len(f.ran) != ran {
		t.Errorf("second run: %v, ran %q", err, f.ran[ran:])
	}
}

// A backup left by an attempt that was rolled back is not the original any
// more: the administrator may have edited the file since.
func TestOpenBSDRetryKeepsLaterEdit(t *testing.T) {
	f := newNet(t)
	f.stuck = true
	if err := f.apply(static, true); err == nil {
		t.Fatal("first attempt succeeded")
	}
	const edited = "inet autoconf\ndescription fixed-by-admin\n"
	f.put("etc/hostname.vio0", edited)
	if err := f.apply(static, true); err == nil {
		t.Fatal("second attempt succeeded")
	}
	if got := f.file("etc/hostname.vio0"); got != edited {
		t.Errorf("hostname.vio0 = %q, want %q", got, edited)
	}
}

// Neither the write nor the rollback widens the mode of a file that may hold
// a key.
func TestOpenBSDKeepsMode(t *testing.T) {
	for _, stuck := range []bool{true, false} {
		f := newNet(t)
		f.stuck = stuck
		p := filepath.Join(f.dir, "etc/hostname.vio0")
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.apply(static, true); (err != nil) != stuck {
			t.Fatalf("stuck %v: %v", stuck, err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if m := fi.Mode().Perm(); m != 0o600 {
			t.Errorf("stuck %v: mode %o, want 600", stuck, m)
		}
	}
}

// An address that no lease file names was put there by hand: no daemon will
// withdraw it, so nothing waits for that.
func TestOpenBSDManualAddressNotAwaited(t *testing.T) {
	f := newNet(t)
	n := f.nic("vio0")
	n.addrs = append(n.addrs, netip.MustParsePrefix("10.0.0.99/24"))
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
}

func TestOpenBSDStockDHCPUntouched(t *testing.T) {
	f := newNet(t)
	f.put("etc/hostname.vio0", "# installer\ndhcp\ninet6 autoconf\n")
	err := f.apply(`{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],
	"networks":[{"type":"ipv4_dhcp","link":"a"}],"services":[{"type":"dns","address":"10.0.0.2"}]}`, true)
	if err != nil || len(f.ran) != 0 || f.op != 0 {
		t.Errorf("err %v, %d writes and changes: %q", err, f.op, f.ran)
	}
}

func TestOpenBSDVLAN(t *testing.T) {
	f := newNet(t)
	f.remove("vlan9")
	if err := f.apply(vlan, true); err != nil {
		t.Fatal(err)
	}
	if got := f.file("etc/hostname.vio1"); got != "up\n" {
		t.Errorf("parent %q", got)
	}
	want := "vnetid 7 parent vio1\nlladdr fa:16:3e:00:00:07\ninet 192.0.2.7 255.255.255.0\nup\n"
	if got := f.file("etc/hostname.vlan7"); got != want {
		t.Errorf("vlan %q", got)
	}
	v, p := f.nic("vlan7"), f.nic("vio1")
	if v == nil || v.parent != "vio1" || v.tag != 7 || v.mac != "fa:16:3e:00:00:07" || !v.up || !p.up ||
		!slices.Contains(v.addrs, netip.MustParsePrefix("192.0.2.7/24")) {
		t.Errorf("running:\n%s", f.running())
	}
}

// A VLAN already up carries its parent's MAC: the link must still resolve to
// the parent alone, and the VLAN is configured where it is, not made again.
func TestOpenBSDVLANAlreadyUp(t *testing.T) {
	f := newNet(t)
	f.remove("vlan9")
	parent := f.nic("vio1")
	parent.up = true
	v := f.plug("vlan7", parent.mac)
	v.up, v.parent, v.tag = true, "vio1", 7
	if err := f.apply(strings.Replace(vlan, "fa:16:3e:00:00:07", parent.mac, 1), true); err != nil {
		t.Fatal(err, f.ran)
	}
	if got, want := f.file("etc/hostname.vlan7"), "vnetid 7 parent vio1\ninet 192.0.2.7 255.255.255.0\nup\n"; got != want {
		t.Errorf("vlan %q", got)
	}
	want := netip.MustParsePrefix("192.0.2.7/24")
	if !slices.Contains(v.addrs, want) || len(parent.addrs) != 0 || f.nic("vlan7") != v ||
		slices.ContainsFunc(f.ran, func(s string) bool {
			return strings.HasPrefix(s, "create") || strings.HasPrefix(s, "destroy") || strings.HasPrefix(s, "lladdr")
		}) {
		t.Errorf("ran %q, running:\n%s", f.ran, f.running())
	}
}

// A VLAN that cannot be read is not one without a parent: recording it stops
// before any change.
func TestOpenBSDVLANUnreadBeforeChanging(t *testing.T) {
	f := newNet(t)
	f.plug("vlan7", f.nic("vio1").mac)
	f.noVLAN = errInjected
	if err := f.apply(vlan, true); !errors.Is(err, errInjected) || len(f.ran) != 0 {
		t.Errorf("err %v, ran %q", err, f.ran)
	}
}

// The same after a restore: it does not pass for the recorded, parentless one.
func TestOpenBSDVLANUnreadAfterRestore(t *testing.T) {
	f := newNet(t)
	f.plug("vlan7", f.nic("vio1").mac)
	f.deaf, f.afterDeaf = 1, errInjected
	err := f.apply(vlan, true)
	if err == nil || !strings.Contains(err.Error(), "vlan7: reading the VLAN") {
		t.Errorf("err %v, ran %q", err, f.ran)
	}
}

// Open refuses, as on an OpenBSD release the kernel package does not know:
// nothing is written or changed, not even a file.
func TestOpenBSDRefusedKernel(t *testing.T) {
	for _, live := range []bool{false, true} {
		f := newNet(t)
		before := f.running()
		c, err := netdata.Parse([]byte(static))
		if err != nil {
			t.Fatal(err)
		}
		r, err := confine.Open(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		ops := f.ops()
		refused := errors.New(`OpenBSD "8.1" is not supported`)
		ops.Open = func() (platform.Kernel, error) { return nil, refused }
		h := platform.Host{Root: faultFiles{r, f}, Live: live, Logf: t.Logf}
		err = ops.Apply(context.Background(), h, c, "/state/i1")
		if !errors.Is(err, refused) || !strings.Contains(err.Error(), "leaving the network configuration as it is") || f.op != 0 {
			t.Errorf("live=%v: err %v, %d writes and changes", live, err, f.op)
		}
		f.checkOriginal("refused", before)
	}
}

// On a release the kernel package does not know, a document with nothing fixed
// succeeds and one with any fixed part fails. Neither touches anything, and no
// other refusal of Open is taken for that one.
func TestOpenBSDUnknownRelease(t *testing.T) {
	const (
		link = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],`
		dhcp = link + `"networks":[{"type":"ipv4_dhcp","link":"a"},{"type":"ipv6_slaac","link":"a"}]}`
		// DNS is kept for a network that cannot learn it: DHCPv6 here.
		dns6 = link + `"services":[{"type":"dns","address":"2001:db8::53"}],"networks":[{"type":"ipv4_dhcp","link":"a"},{"type":"ipv6_dhcpv6-stateful","link":"a"}]}`

		mtuWarn = `MTU 1450 on interface "fa:16:3e:00:00:01"`
		dnsWarn = `DNS server "2001:db8::53"`
	)
	withMTU := func(doc string) string {
		return strings.Replace(doc, `"type":"phy",`, `"type":"phy","mtu":1450,`, 1)
	}
	static := link + `"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0"}]}`
	release := fmt.Errorf("OpenBSD \"9.9\" is %w", ifnet.ErrRelease)
	// Same text as the release refusal, but not that error.
	other := errors.New(release.Error())
	for _, tc := range []struct {
		name, doc string
		open      error
		want      error    // nil, ErrDeferred or the error of Open
		logs      []string // of the one line logged when Open's error is not returned
	}{
		{"dhcp", dhcp, release, nil, []string{"nothing to do"}},
		{"mtu", withMTU(dhcp), release, platform.ErrDeferred, []string{"warning", mtuWarn}},
		{"dns", dns6, release, platform.ErrDeferred, []string{"warning", dnsWarn}},
		{"mtu and dns", withMTU(dns6), release, platform.ErrDeferred, []string{"warning", mtuWarn + ", " + dnsWarn}},
		{"static address", static, release, release, nil},
		{"mtu and static", withMTU(static), release, release, nil},
		{"route", link + `"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0",
			"routes":[{"network":"172.16.0.0","netmask":"255.255.0.0","gateway":"10.0.0.254"}]}]}`, release, release, nil},
		{"vlan", `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:02"},
			{"id":"v","type":"vlan","vlan_id":7,"vlan_link":"a","vlan_mac_address":"fa:16:3e:00:00:07"}],
			"networks":[{"type":"ipv4_dhcp","link":"v"}]}`, release, release, nil},
		{"other error", dhcp, other, other, nil},
		{"other error with mtu", withMTU(dhcp), other, other, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNet(t)
			before := f.running()
			c, err := netdata.Parse([]byte(tc.doc))
			if err != nil {
				t.Fatal(err)
			}
			r, err := confine.Open(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ops := f.ops()
			ops.Open = func() (platform.Kernel, error) { return nil, tc.open }
			var lines []string
			h := platform.Host{Root: faultFiles{r, f}, Live: true, Logf: func(format string, a ...any) {
				lines = append(lines, fmt.Sprintf(format, a...))
			}}
			err = ops.Apply(context.Background(), h, c, "/state/i1")
			if !errors.Is(err, tc.want) {
				t.Errorf("err %v, want %v", err, tc.want)
			}
			if tc.logs != nil {
				if len(lines) != 1 {
					t.Fatalf("lines %q", lines)
				}
				for _, s := range append(tc.logs, "9.9") {
					if !strings.Contains(lines[0], s) {
						t.Errorf("%q lacks %q", lines[0], s)
					}
				}
			}
			if f.op != 0 {
				t.Errorf("%d writes and changes", f.op)
			}
			f.checkOriginal(tc.name, before)
		})
	}
}

func TestOpenBSDRefusesBeforeWriting(t *testing.T) {
	for name, prepare := range map[string]func(f *fakeNet){
		"unknown MAC": func(f *fakeNet) { f.remove("vio0") },
		"two NICs":    func(f *fakeNet) { f.plug("em0", "fa:16:3e:00:00:01") },
		"lladdr file": func(f *fakeNet) { f.put("etc/hostname.fa:16:3e:00:00:01", "up\n") },
	} {
		f := newNet(t)
		prepare(f)
		if err := f.apply(static, true); err == nil || f.op != 0 {
			t.Errorf("%s: err %v, %d writes and changes", name, err, f.op)
		}
	}
}

func TestOpenBSDDryRun(t *testing.T) {
	f := newNet(t)
	if err := f.apply(static, false); err != nil || len(f.ran) != 0 {
		t.Fatal(err, f.ran)
	}
	if got := f.file("etc/hostname.vio0"); got != wantStatic {
		t.Errorf("%q", got)
	}
}

func (f *fakeNet) checkOriginal(what, running string) {
	f.t.Helper()
	if got := f.file("etc/hostname.vio0"); got != "inet autoconf\n" {
		f.t.Errorf("%s: hostname.vio0 %q", what, got)
	}
	if got := f.file("etc/mygate"); got != "<none>" {
		f.t.Errorf("%s: mygate %q", what, got)
	}
	if got := f.running(); got != running {
		f.t.Errorf("%s: running:\n%s\nwant:\n%s\nran %q", what, got, running, f.ran)
	}
}

func TestOpenBSDRollback(t *testing.T) {
	for name, breakIt := range map[string]func(f *fakeNet){
		"an address does not appear": func(f *fakeNet) { f.deaf = 1 },
		"the lease is not withdrawn": func(f *fakeNet) { f.stuck = true },
	} {
		f := newNet(t)
		before := f.running()
		breakIt(f)
		if err := f.apply(static, true); err == nil {
			t.Fatalf("%s: accepted", name)
		}
		f.checkOriginal(name, before)
	}
}

func TestOpenBSDVLANRollback(t *testing.T) {
	f := newNet(t)
	before := f.running()
	f.deaf = 1
	if err := f.apply(vlan, true); err == nil {
		t.Fatal("accepted")
	}
	if got := f.running(); got != before {
		t.Errorf("running:\n%s\nwant:\n%s\nran %q", got, before, f.ran)
	}
	if got := f.file("etc/hostname.vlan7"); got != "<none>" {
		t.Errorf("%q", got)
	}
}

// Every write and change fails in turn: the network is either restored or
// fully applied, and a next attempt converges.
func TestOpenBSDFaults(t *testing.T) {
	for _, crash := range []bool{false, true} {
		for k := 1; ; k++ {
			f := newNet(t)
			before := f.running()
			f.failAt, f.crash = k, crash
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						err = r.(error)
					}
				}()
				return f.apply(static, true)
			}()
			if f.op < k {
				break
			}
			what := fmt.Sprintf("crash=%v op %d", crash, k)
			if !crash && err != nil && f.file("state/i1/network.journal") == "<none>" &&
				f.file("etc/hostname.vio0") != wantStatic {
				f.checkOriginal(what, before)
			}
			f.failAt = 0
			if err := f.apply(static, true); err != nil {
				t.Errorf("%s: next attempt: %v (ran %q)", what, err, f.ran)
				continue
			}
			if got := f.file("etc/hostname.vio0"); got != wantStatic {
				t.Errorf("%s: %q", what, got)
			}
			if got := f.file("state/i1/network.backup/hostname.vio0"); got != "inet autoconf\n" && got != "<none>" {
				t.Errorf("%s: backup overwritten: %q", what, got)
			}
			if got := f.running(); got != wantRunning {
				t.Errorf("%s: running:\n%s\nran %q", what, got, f.ran)
			}
		}
	}
}

var (
	v4 = `\d{1,3}(\.\d{1,3}){3}`
	v6 = `[0-9a-f:.]+(%vio\d)?`
	ip = `(` + v4 + `|` + v6 + `)`
	// Everything that may ever reach a file netstart evaluates.
	allowed = regexp.MustCompile(`^(up|inet6? autoconf|mtu \d+|vnetid \d+ parent vio\d|lladdr [0-9a-f]{2}(:[0-9a-f]{2}){5}|` +
		`inet (alias )?` + v4 + ` ` + v4 + `|inet6 (alias )?[0-9a-f:.]+ \d+|` +
		`!route -qn add -inet6? ` + ip + `/\d+ ` + ip + `|` + ip + `)$`)
)

func FuzzRender(f *testing.F) {
	f.Add([]byte(static))
	for _, s := range []string{"$(reboot)", "`reboot`", "; reboot", "\n!reboot", "a|b>c&"} {
		b, _ := json.Marshal(s)
		f.Add([]byte(strings.ReplaceAll(static, `"a"`, string(b))))
		f.Add([]byte(strings.ReplaceAll(static, `10.0.0.254`, string(b[1:len(b)-1]))))
		f.Add([]byte(strings.ReplaceAll(static, `"phy"`, string(b))))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := netdata.Parse(b)
		if err != nil || c == nil {
			return
		}
		fake := emptyNet(t)
		for i, l := range c.Links {
			if l.VLANID == 0 {
				fake.plug(fmt.Sprintf("vio%d", i), l.MAC.String())
			}
		}
		r, err := confine.Open(fake.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		h := platform.Host{Root: r, Logf: func(string, ...any) {}}
		if err := fake.ops().Apply(context.Background(), h, c, "/state/i"); err != nil {
			return
		}
		files, err := filepath.Glob(filepath.Join(fake.dir, "etc", "*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range files {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
				if filepath.Base(p) == "resolv.conf" {
					l = strings.TrimPrefix(l, "nameserver ")
				}
				if !allowed.MatchString(l) {
					t.Fatalf("%s: line %q", p, l)
				}
			}
		}
	})
}

// withLinkLocals gives the interfaces the address an earlier IPv6 use of them
// left there.
func withLinkLocals(f *fakeNet, names ...string) {
	for _, name := range names {
		n := f.nic(name)
		n.addrs = append(n.addrs, netip.MustParsePrefix(fmt.Sprintf("fe80::%d/64", n.index)))
	}
}

func (f *fakeNet) linkLocal(name string) bool {
	return slices.ContainsFunc(f.nic(name).addrs, func(p netip.Prefix) bool { return p.Addr().IsLinkLocalUnicast() })
}

const ipv4Only = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],
	"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0"}]}`

// Without IPv6 in the document an interface loses its link-local, as a reboot
// would have it; one the document does not configure keeps it.
func TestOpenBSDNoIPv6NoLinkLocal(t *testing.T) {
	for _, c := range []struct {
		doc  string
		gone []string
		kept []string
	}{
		{ipv4Only, []string{"vio0"}, []string{"vio1", "vlan9"}},
		{vlan, []string{"vio1"}, []string{"vio0", "vlan9"}},
	} {
		f := newNet(t)
		withLinkLocals(f, "vio0", "vio1", "vlan9")
		if err := f.apply(c.doc, true); err != nil {
			t.Fatal(err)
		}
		for _, name := range c.gone {
			if f.linkLocal(name) {
				t.Errorf("%s still has a link-local: %v", name, f.nic(name).addrs)
			}
		}
		for _, name := range c.kept {
			if !f.linkLocal(name) {
				t.Errorf("%s lost its link-local: %v", name, f.nic(name).addrs)
			}
		}
	}
}

func TestOpenBSDIPv6KeepsLinkLocal(t *testing.T) {
	f := newNet(t)
	withLinkLocals(f, "vio0")
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
	if !f.linkLocal("vio0") {
		t.Errorf("vio0 lost its link-local: %v", f.nic("vio0").addrs)
	}
}

func TestOpenBSDRestoresLinkLocal(t *testing.T) {
	f := newNet(t)
	withLinkLocals(f, "vio0")
	before := f.running()
	f.deaf = 1 // the static address does not appear, after the deletion
	if err := f.apply(ipv4Only, true); err == nil {
		t.Fatal("applied")
	}
	if !slices.Contains(f.ran, "delete vio0 fe80::1") {
		t.Fatalf("the link-local was never deleted: %q", f.ran)
	}
	if got := f.running(); got != before {
		t.Errorf("running:\n%s\nwant:\n%s", got, before)
	}
}
