package platform

// The running system is changed by asking the kernel (package ifnet), so that
// it ends up as netstart(8) will set it from the files at the next boot.
//
// The order matters. dhcpleased(8) and slaacd(8) delete a leased address some
// time after autoconfiguration is turned off, and by address: a static address
// identical to the lease, added too early, would go with it. So the withdrawal
// is awaited on a route(4) socket before anything is added.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-openbsd/kernel/ifnet"
)

const (
	// leaseWait bounds the wait for dhcpleased or slaacd to withdraw.
	leaseWait = 30 * time.Second
	// settle is how long the state is watched before it counts as applied.
	settle = 5 * time.Second
)

// Kernel is what the network step asks of the running system. *ifnet.Conn
// provides all of it but Watch, which returns an interface here.
type Kernel interface {
	Interfaces() ([]ifnet.Interface, error)
	Addresses() ([]ifnet.Address, error)
	AddressFlags6(name string, a netip.Addr) (uint32, error)
	Routes(v6 bool) ([]ifnet.Route, error)
	SetUp(name string, up bool) error
	SetAutoconf4(name string, on bool) error
	SetAutoconf6(name string, on bool) error
	SetMTU(name string, mtu int) error
	SetMAC(name string, mac net.HardwareAddr) error
	Create(name string) error
	Destroy(name string) error
	SetVLAN(name, parent string, tag int) error
	VLAN(name string) (parent string, tag int, err error)
	AddAddress(name string, p netip.Prefix) error
	DeleteAddress(name string, a netip.Addr) error
	AddRoute(dst netip.Prefix, gw netip.Addr, index int) error
	DeleteRoute(dst netip.Prefix, gw netip.Addr, index int) error
	// Watch starts collecting the kernel's events.
	Watch() (Watcher, error)
}

// Watcher delivers events until its context ends.
type Watcher interface {
	Next(ctx context.Context) (ifnet.Event, error)
	Close() error
}

type openbsdKernel struct{ *ifnet.Conn }

// watchConn is (*ifnet.Conn).Watch, which only an OpenBSD kernel can answer.
var watchConn = (*ifnet.Conn).Watch

func (k openbsdKernel) Watch() (Watcher, error) {
	w, err := watchConn(k.Conn)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// liveState is what the running system was before the first change.
type liveState struct {
	Links  []linkState
	Routes []routeState
}

type linkState struct {
	Name          string
	Exists        bool
	Up, Auto4     bool
	Auto6         bool
	MTU           int
	MAC           string
	Parent        string // of a VLAN
	Tag           int
	Addrs         []netip.Prefix // those not leased
	LinkLocals    []netip.Prefix // IPv6 ones, which Addrs leaves out
	VLANInterface bool
}

type routeState struct {
	Dst netip.Prefix
	Gw  netip.Addr
	Dev string
}

func find(k Kernel, name string) (ifnet.Interface, bool, error) {
	ifs, err := k.Interfaces()
	if err != nil {
		return ifnet.Interface{}, false, fmt.Errorf("listing the interfaces: %w", err)
	}
	for _, i := range ifs {
		if i.Name == name {
			return i, true, nil
		}
	}
	return ifnet.Interface{}, false, nil
}

func present(k Kernel, name string) (ifnet.Interface, error) {
	i, ok, err := find(k, name)
	if err == nil && !ok {
		err = fmt.Errorf("no interface %s", name)
	}
	return i, err
}

func addresses(k Kernel, index int, v6 bool) ([]netip.Prefix, error) {
	all, err := k.Addresses()
	if err != nil {
		return nil, fmt.Errorf("listing the addresses: %w", err)
	}
	var out []netip.Prefix
	for _, a := range all {
		// IPv6 link-local addresses are the kernel's, see linkLocals; an IPv4
		// one in 169.254/16 is an address like any other.
		if a.Index == index && a.Prefix.Addr().Is6() == v6 && !(v6 && a.Prefix.Addr().IsLinkLocalUnicast()) {
			out = append(out, a.Prefix)
		}
	}
	return out, nil
}

// linkLocals are the IPv6 link-local addresses of an interface.
func linkLocals(k Kernel, index int) ([]netip.Prefix, error) {
	all, err := k.Addresses()
	if err != nil {
		return nil, fmt.Errorf("listing the addresses: %w", err)
	}
	var out []netip.Prefix
	for _, a := range all {
		if a.Index == index && a.Prefix.Addr().Is6() && a.Prefix.Addr().IsLinkLocalUnicast() {
			out = append(out, a.Prefix)
		}
	}
	return out, nil
}

// leaseDir is where dhcpleased(8) records, per interface, the address it
// configured; it reads it again to know what to delete.
const leaseDir = "/var/db/dhcpleased/"

// leased4 drops from all what dhcpleased did not put on the interface: its
// lease file names the one address it will withdraw. Without a file it never
// configured one. A file that names none tells nothing, and all are kept.
func leased4(h Host, name string, all []netip.Prefix) ([]netip.Prefix, error) {
	b, exists, err := readOptional(h.Root, leaseDir+name)
	if err != nil || !exists {
		return nil, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		v, ok := strings.CutPrefix(l, "ip: ")
		if !ok {
			continue
		}
		a, err := netip.ParseAddr(v)
		if err != nil {
			break
		}
		return slices.DeleteFunc(all, func(p netip.Prefix) bool { return p.Addr() != a }), nil
	}
	return all, nil
}

// autoconfigured are the addresses of one family that dhcpleased or slaacd put
// there. The kernel marks IPv6 ones; for IPv4 dhcpleased's lease file does.
func autoconfigured(h Host, k Kernel, i ifnet.Interface, v6 bool) ([]netip.Prefix, error) {
	all, err := addresses(k, i.Index, v6)
	if err != nil {
		return nil, err
	}
	if !v6 {
		return leased4(h, i.Name, all)
	}
	var out []netip.Prefix
	for _, p := range all {
		flags, err := k.AddressFlags6(i.Name, p.Addr())
		if err != nil {
			// It can vanish between the listing and the question.
			now, lerr := addresses(k, i.Index, true)
			if lerr != nil || slices.Contains(now, p) {
				return nil, errors.Join(err, lerr)
			}
			continue
		}
		if flags&(ifnet.Addr6Autoconf|ifnet.Addr6Temporary) != 0 {
			out = append(out, p)
		}
	}
	return out, nil
}

func autoOn(i ifnet.Interface, v6 bool) bool {
	if v6 {
		return i.Autoconf6()
	}
	return i.Autoconf4()
}

func setAuto(k Kernel, name string, v6, on bool) error {
	if v6 {
		return k.SetAutoconf6(name, on)
	}
	return k.SetAutoconf4(name, on)
}

// declared are the addresses hostname.if(5) gives an interface: unlike the
// kernel, the file tells an IPv4 alias from the lease.
func declared(h Host, name string) ([]netip.Addr, error) {
	b, _, err := readOptional(h.Root, "/etc/hostname."+name)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, l := range effective(b) {
		w := strings.Fields(l)
		if len(w) > 2 && w[1] == "alias" {
			w = slices.Delete(w, 1, 2)
		}
		if len(w) < 2 || w[0] != "inet" && w[0] != "inet6" {
			continue
		}
		if a, err := netip.ParseAddr(w[1]); err == nil {
			out = append(out, a)
		}
	}
	return out, nil
}

// record adds to l the state of the interfaces about to change, and on the
// first call the static routes. What an earlier attempt recorded is the
// original and is kept.
func (l *liveState) record(h Host, k Kernel, links []*iface, first bool) error {
	ifs, err := k.Interfaces()
	if err != nil {
		return fmt.Errorf("listing the interfaces: %w", err)
	}
	byName := map[string]ifnet.Interface{}
	byIndex := map[int]ifnet.Interface{}
	for _, i := range ifs {
		byName[i.Name], byIndex[i.Index] = i, i
	}
	for _, f := range links {
		if slices.ContainsFunc(l.Links, func(s linkState) bool { return s.Name == f.name }) {
			continue
		}
		s := linkState{Name: f.name, VLANInterface: f.vlan}
		if i, ok := byName[f.name]; ok {
			s.Exists, s.Up, s.Auto4, s.Auto6 = true, i.Up(), i.Autoconf4(), i.Autoconf6()
			s.MTU, s.MAC = i.MTU, i.MAC.String()
			if f.vlan {
				// A vlan interface can exist with no parent yet.
				if s.Parent, s.Tag, err = vlanOf(k, f.name); err != nil {
					return err
				}
			}
			fixed, err := declared(h, f.name)
			if err != nil {
				return err
			}
			for _, v6 := range []bool{false, true} {
				have, err := addresses(k, i.Index, v6)
				if err != nil {
					return err
				}
				var leased []netip.Prefix
				if autoOn(i, v6) {
					if leased, err = autoconfigured(h, k, i, v6); err != nil {
						return err
					}
				}
				for _, p := range have {
					if !slices.Contains(leased, p) || slices.Contains(fixed, p.Addr()) {
						s.Addrs = append(s.Addrs, p)
					}
				}
			}
			if s.LinkLocals, err = linkLocals(k, i.Index); err != nil {
				return err
			}
		}
		l.Links = append(l.Links, s)
	}
	if !first {
		return nil
	}
	for _, v6 := range []bool{false, true} {
		routes, err := k.Routes(v6)
		if err != nil {
			return fmt.Errorf("listing the routes: %w", err)
		}
		for _, r := range routes {
			i, ok := byIndex[r.Index]
			// Those of an autoconfigured interface come back with it.
			if ok && r.Static() && r.Gateway.IsValid() && !autoOn(i, v6) {
				l.Routes = append(l.Routes, routeState{r.Dst, r.Gateway, i.Name})
			}
		}
	}
	return nil
}

// hasRoute reports whether dst goes through gw; index tells link-local
// gateways apart.
func hasRoute(k Kernel, dst netip.Prefix, gw netip.Addr, index int) (bool, error) {
	routes, err := k.Routes(dst.Addr().Is6())
	if err != nil {
		return false, fmt.Errorf("listing the routes: %w", err)
	}
	return slices.ContainsFunc(routes, func(r ifnet.Route) bool {
		return r.Dst == dst && r.Gateway == gw && (!gw.IsLinkLocalUnicast() || r.Index == index)
	}), nil
}

func addRoute(k Kernel, dst netip.Prefix, gw netip.Addr, dev string) error {
	i, err := present(k, dev)
	if err != nil {
		return err
	}
	if ok, err := hasRoute(k, dst, gw, i.Index); err != nil || ok {
		return err
	}
	return k.AddRoute(dst, gw, i.Index)
}

func defaultDst(a int) netip.Prefix {
	if a == 1 {
		return netip.PrefixFrom(netip.IPv6Unspecified(), 0)
	}
	return netip.PrefixFrom(netip.IPv4Unspecified(), 0)
}

// await returns when done does, looking again after each event.
func await(ctx context.Context, w Watcher, wait time.Duration, done func() (bool, error)) error {
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		if ok, err := done(); err != nil || ok {
			return err
		}
		if _, err := w.Next(wctx); err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("still there after %s", wait)
			}
			return err
		}
	}
}

// release turns off autoconfiguration where the new state has none, and waits
// for the leased addresses to go.
func (o *NetworkOps) release(ctx context.Context, h Host, k Kernel, w Watcher, f *iface, kept []netip.Prefix) error {
	for _, v6 := range []bool{false, true} {
		wanted := f.auto4
		if v6 {
			wanted = f.auto6
		}
		i, err := present(k, f.name)
		if err != nil {
			return err
		}
		if wanted || !autoOn(i, v6) {
			continue
		}
		leased, err := autoconfigured(h, k, i, v6)
		if err != nil {
			return err
		}
		leased = slices.DeleteFunc(leased, func(p netip.Prefix) bool { return slices.Contains(kept, p) })
		if err := setAuto(k, f.name, v6, false); err != nil {
			return err
		}
		err = await(ctx, w, o.LeaseWait, func() (bool, error) {
			now, err := addresses(k, i.Index, v6)
			return !slices.ContainsFunc(now, func(p netip.Prefix) bool { return slices.Contains(leased, p) }), err
		})
		if err != nil {
			return fmt.Errorf("%s: waiting for %v to be withdrawn: %w", f.name, leased, err)
		}
	}
	return nil
}

func createVLAN(k Kernel, name, parent string, tag int) error {
	_, ok, err := find(k, name)
	if err != nil {
		return err
	}
	if ok {
		p, t, err := k.VLAN(name)
		// EADDRNOTAVAIL is the kernel's answer for a vlan with no parent.
		if err != nil && !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return fmt.Errorf("%s: reading the VLAN: %w", name, err)
		}
		if err == nil && p == parent && t == tag {
			return nil
		} else if err == nil && p != "" {
			if err := k.Destroy(name); err != nil {
				return err
			}
			ok = false
		}
	}
	if !ok {
		if err := k.Create(name); err != nil {
			return err
		}
	}
	return k.SetVLAN(name, parent, tag)
}

// configure gives one interface its new state, default routes aside.
func (o *NetworkOps) configure(ctx context.Context, h Host, k Kernel, w Watcher, f *iface, kept []netip.Prefix) error {
	if f.vlan {
		if err := createVLAN(k, f.name, f.parent, f.vlanID); err != nil {
			return err
		}
	}
	i, err := present(k, f.name)
	if err != nil {
		return err
	}
	if f.vlan && i.MAC.String() != f.mac.String() {
		if err := k.SetMAC(f.name, f.mac); err != nil {
			return err
		}
	}
	if f.mtu != 0 && i.MTU != f.mtu {
		if err := k.SetMTU(f.name, f.mtu); err != nil {
			return err
		}
	}
	if err := o.release(ctx, h, k, w, f, kept); err != nil {
		return err
	}
	if err := k.SetUp(f.name, true); err != nil {
		return err
	}
	for _, v6 := range []bool{false, true} {
		wanted := f.auto4
		if v6 {
			wanted = f.auto6
		}
		if wanted && !autoOn(i, v6) {
			if err := setAuto(k, f.name, v6, true); err != nil {
				return err
			}
		}
	}
	for _, p := range f.static {
		have, err := addresses(k, i.Index, p.Addr().Is6())
		if err != nil {
			return err
		}
		if slices.Contains(have, p) {
			continue
		}
		// The same address with another mask is replaced.
		if slices.ContainsFunc(have, func(q netip.Prefix) bool { return q.Addr() == p.Addr() }) {
			if err := k.DeleteAddress(f.name, p.Addr()); err != nil {
				return err
			}
		}
		if err := k.AddAddress(f.name, p); err != nil {
			return err
		}
	}
	for _, r := range f.routes {
		if err := addRoute(k, r.dst, r.gw, f.name); err != nil {
			return err
		}
	}
	// netstart attaches no IPv6 to an interface whose file asks for none, so
	// after a reboot it has no link-local address either. The kernel keeps one
	// from before until it is deleted. It stays under any other IPv6 address,
	// which needs it.
	if f.auto6 {
		return nil
	}
	if global, err := addresses(k, i.Index, true); err != nil || len(global) > 0 {
		return err
	}
	ll, err := linkLocals(k, i.Index)
	if err != nil {
		return err
	}
	for _, p := range ll {
		if err := k.DeleteAddress(f.name, p.Addr()); err != nil {
			return err
		}
	}
	return nil
}

// autoconf reports whether some hostname.if file uses autoconfiguration of the
// family, in which case netstart ignores mygate for it.
func autoconf(k Kernel, h Host, p *netPlan, a int) (bool, error) {
	if slices.ContainsFunc(p.ifaces, func(f *iface) bool { return a == 0 && f.auto4 || a == 1 && f.auto6 }) {
		return true, nil
	}
	ifs, err := k.Interfaces()
	if err != nil {
		return false, fmt.Errorf("listing the interfaces: %w", err)
	}
	line := [2]string{"inet autoconf", "inet6 autoconf"}[a]
	for _, i := range ifs {
		if !ifName.MatchString(i.Name) {
			continue
		}
		b, _, err := readOptional(h.Root, "/etc/hostname."+i.Name)
		if err != nil {
			return false, err
		}
		if slices.Contains(effective(b), line) {
			return true, nil
		}
	}
	return false, nil
}

// defaults makes the default routes those of mygate, and returns those it
// answers for.
func defaults(k Kernel, h Host, p *netPlan) ([]*gateway, error) {
	var set []*gateway
	for a, g := range p.gw {
		if g == nil {
			continue
		}
		auto, err := autoconf(k, h, p, a)
		if err != nil {
			return nil, err
		}
		if auto {
			h.Logf("network: autoconfiguration is in use, so OpenBSD ignores the %s default route in %s",
				[2]string{"inet", "inet6"}[a], mygateFile)
			continue
		}
		dev, err := present(k, g.dev)
		if err != nil {
			return nil, err
		}
		routes, err := k.Routes(a == 1)
		if err != nil {
			return nil, fmt.Errorf("listing the routes: %w", err)
		}
		ifs, err := k.Interfaces()
		if err != nil {
			return nil, fmt.Errorf("listing the interfaces: %w", err)
		}
		for _, r := range routes {
			same := r.Gateway == g.addr && (!g.addr.IsLinkLocalUnicast() || r.Index == dev.Index)
			if r.Dst != defaultDst(a) || !r.Static() || !r.Gateway.IsValid() || same ||
				slices.ContainsFunc(ifs, func(i ifnet.Interface) bool { return i.Index == r.Index && autoOn(i, a == 1) }) {
				continue
			}
			if err := k.DeleteRoute(r.Dst, r.Gateway, r.Index); err != nil {
				return nil, err
			}
		}
		if err := addRoute(k, defaultDst(a), g.addr, g.dev); err != nil {
			return nil, err
		}
		set = append(set, g)
	}
	return set, nil
}

// verify checks that the interfaces and routes are as described.
func verify(k Kernel, start []*iface, gws []*gateway) error {
	route := func(dst netip.Prefix, gw netip.Addr, dev string) error {
		i, err := present(k, dev)
		if err != nil {
			return err
		}
		ok, err := hasRoute(k, dst, gw, i.Index)
		if err == nil && !ok {
			err = fmt.Errorf("there is no route to %s via %s", dst, gw)
		}
		return err
	}
	for _, f := range start {
		i, err := present(k, f.name)
		if err != nil {
			return err
		}
		if !i.Up() {
			return fmt.Errorf("%s is not up", f.name)
		}
		if i.Autoconf4() != f.auto4 || i.Autoconf6() != f.auto6 {
			return fmt.Errorf("%s: autoconfiguration is not as described", f.name)
		}
		for _, p := range f.static {
			have, err := addresses(k, i.Index, p.Addr().Is6())
			if err != nil {
				return err
			}
			if !slices.Contains(have, p) {
				return fmt.Errorf("%s does not hold %s", f.name, p)
			}
			if p.Addr().Is6() {
				flags, err := k.AddressFlags6(f.name, p.Addr())
				if err != nil {
					return err
				}
				if flags&ifnet.Addr6Duplicated != 0 {
					return fmt.Errorf("%s: %s is in use by another host", f.name, p.Addr())
				}
			}
		}
		for _, r := range f.routes {
			if err := route(r.dst, r.gw, f.name); err != nil {
				return err
			}
		}
	}
	for _, g := range gws {
		a := family(g.addr)
		if err := route(defaultDst(a), g.addr, g.dev); err != nil {
			return err
		}
	}
	return nil
}

// apply changes the running system.
func (o *NetworkOps) apply(ctx context.Context, h Host, k Kernel, p *netPlan, start []*iface, before *liveState) error {
	w, err := k.Watch()
	if err != nil {
		return fmt.Errorf("opening the route socket: %w", err)
	}
	defer w.Close()
	for _, f := range p.ifaces {
		switch {
		case slices.Contains(start, f):
			var kept []netip.Prefix
			if at := slices.IndexFunc(before.Links, func(s linkState) bool { return s.Name == f.name }); at >= 0 {
				kept = before.Links[at].Addrs
			}
			if err := o.configure(ctx, h, k, w, f, kept); err != nil {
				return err
			}
		case f.bare:
			// Parents configured by their own file still have to be up.
			if err := k.SetUp(f.name, true); err != nil {
				return err
			}
		}
	}
	gws, err := defaults(k, h, p)
	if err != nil {
		return err
	}
	if err := verify(k, start, gws); err != nil {
		return err
	}
	// Watch for something undoing it.
	wctx, cancel := context.WithTimeout(ctx, o.Settle)
	defer cancel()
	for {
		if _, err := w.Next(wctx); err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return verify(k, start, gws)
			}
			return err
		}
		if err := verify(k, start, gws); err != nil {
			return err
		}
	}
}

// revert takes the running system back to what was recorded. It does what it
// can and reports the rest.
func revert(h Host, k Kernel, p *netPlan, l *liveState) error {
	var errs []error
	fail := func(err error) {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	recorded := func(dst netip.Prefix, gw netip.Addr) bool {
		return slices.ContainsFunc(l.Routes, func(r routeState) bool { return r.Dst == dst && r.Gw == gw })
	}
	dropRoute := func(dst netip.Prefix, gw netip.Addr, dev string) {
		i, ok, err := find(k, dev)
		fail(err)
		if !ok || recorded(dst, gw) {
			return
		}
		there, err := hasRoute(k, dst, gw, i.Index)
		fail(err)
		if there && !autoOn(i, dst.Addr().Is6()) {
			fail(k.DeleteRoute(dst, gw, i.Index))
		}
	}
	for a, g := range p.gw {
		if g != nil {
			dropRoute(defaultDst(a), g.addr, g.dev)
		}
	}
	// VLANs come after their parents, so go backwards.
	for n := len(p.ifaces) - 1; n >= 0; n-- {
		f := p.ifaces[n]
		at := slices.IndexFunc(l.Links, func(s linkState) bool { return s.Name == f.name })
		if at < 0 {
			continue
		}
		s := l.Links[at]
		i, ok, err := find(k, f.name)
		fail(err)
		if !s.Exists {
			if ok && s.VLANInterface {
				fail(k.Destroy(f.name))
			}
			continue
		}
		for _, r := range f.routes {
			dropRoute(r.dst, r.gw, f.name)
		}
		if ok {
			for _, q := range f.static {
				v6 := q.Addr().Is6()
				// An interface still autoconfigured was not touched: that
				// address may be its lease.
				was := s.Auto4
				if v6 {
					was = s.Auto6
				}
				if slices.Contains(s.Addrs, q) || was && autoOn(i, v6) {
					continue
				}
				have, err := addresses(k, i.Index, v6)
				fail(err)
				if slices.Contains(have, q) {
					fail(k.DeleteAddress(f.name, q.Addr()))
				}
			}
		}
		if s.VLANInterface && s.Parent != "" {
			fail(createVLAN(k, f.name, s.Parent, s.Tag))
		}
		i, ok, err = find(k, f.name)
		fail(err)
		if !ok {
			fail(fmt.Errorf("%s is gone", f.name))
			continue
		}
		if s.MAC != "" && i.MAC.String() != s.MAC {
			mac, err := net.ParseMAC(s.MAC)
			if err == nil {
				err = k.SetMAC(f.name, mac)
			}
			fail(err)
		}
		if i.MTU != s.MTU {
			fail(k.SetMTU(f.name, s.MTU))
		}
		for _, v6 := range []bool{false, true} {
			was := s.Auto4
			if v6 {
				was = s.Auto6
			}
			if was != autoOn(i, v6) {
				fail(setAuto(k, f.name, v6, was))
			}
		}
		for _, q := range s.Addrs {
			have, err := addresses(k, i.Index, q.Addr().Is6())
			fail(err)
			if !slices.Contains(have, q) {
				fail(k.AddAddress(f.name, q))
			}
		}
		for _, q := range s.LinkLocals {
			have, err := linkLocals(k, i.Index)
			fail(err)
			if !slices.Contains(have, q) {
				fail(k.AddAddress(f.name, q))
			}
		}
		if i.Up() != s.Up {
			fail(k.SetUp(f.name, s.Up))
		}
		// Adding an IPv6 address makes the kernel attach the link-local it
		// derives from the hardware address, which may not be the one there was.
		// Every link-local that was not recorded is deleted, including one added
		// by hand between the record and this rollback: the kernel does not say
		// which of the two added it.
		have, err := linkLocals(k, i.Index)
		fail(err)
		for _, q := range have {
			if !slices.Contains(s.LinkLocals, q) {
				fail(k.DeleteAddress(f.name, q.Addr()))
			}
		}
	}
	for _, r := range l.Routes {
		if err := addRoute(k, r.Dst, r.Gw, r.Dev); err != nil {
			h.Logf("network: the route to %s via %s was not restored", r.Dst, r.Gw)
			fail(err)
		}
	}
	return errors.Join(errs...)
}
