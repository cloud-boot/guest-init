package platform

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"syscall"
)

// vlanOf reads a vlan interface's parent and tag. One with no parent answers
// EADDRNOTAVAIL; any other failure says nothing about it.
func vlanOf(k Kernel, name string) (string, int, error) {
	parent, tag, err := k.VLAN(name)
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("%s: reading the VLAN: %w", name, err)
	}
	return parent, tag, nil
}

// remaining reads the running system back and names what differs from the
// recorded state. Leases are dhcpleased's and slaacd's to obtain again, and
// IPv6 duplicate address detection is not awaited: neither is checked.
func remaining(h Host, k Kernel, p *netPlan, l *liveState) ([]string, error) {
	var left []string
	add := func(format string, args ...any) { left = append(left, fmt.Sprintf(format, args...)) }
	for _, s := range l.Links {
		i, ok, err := find(k, s.Name)
		if err != nil {
			return nil, err
		}
		if ok != s.Exists {
			if ok {
				add("%s still exists", s.Name)
			} else {
				add("%s is gone", s.Name)
			}
		}
		if !ok || !s.Exists {
			continue
		}
		if i.Up() != s.Up || i.Autoconf4() != s.Auto4 || i.Autoconf6() != s.Auto6 {
			add("%s: up or autoconfiguration flags", s.Name)
		}
		if i.MTU != s.MTU {
			add("%s: MTU %d", s.Name, i.MTU)
		}
		if s.MAC != "" && i.MAC.String() != s.MAC {
			add("%s: hardware address %s", s.Name, i.MAC)
		}
		if s.VLANInterface {
			parent, tag, err := vlanOf(k, s.Name)
			if err != nil {
				return nil, err
			}
			if parent != s.Parent || tag != s.Tag {
				add("%s: VLAN %d on %q", s.Name, tag, parent)
			}
		}
		for _, v6 := range []bool{false, true} {
			have, err := addresses(k, i.Index, v6)
			if err != nil {
				return nil, err
			}
			var leased []netip.Prefix
			if autoOn(i, v6) {
				if leased, err = autoconfigured(h, k, i, v6); err != nil {
					return nil, err
				}
			}
			for _, q := range have {
				if !slices.Contains(s.Addrs, q) && !slices.Contains(leased, q) {
					add("%s: address %s added", s.Name, q)
				}
			}
			for _, q := range s.Addrs {
				if q.Addr().Is6() == v6 && !slices.Contains(have, q) {
					add("%s: address %s missing", s.Name, q)
				}
			}
		}
		ll, err := linkLocals(k, i.Index)
		if err != nil {
			return nil, err
		}
		for _, q := range ll {
			if !slices.Contains(s.LinkLocals, q) {
				add("%s: address %s added", s.Name, q)
			}
		}
		for _, q := range s.LinkLocals {
			if !slices.Contains(ll, q) {
				add("%s: address %s missing", s.Name, q)
			}
		}
	}
	route := func(dst netip.Prefix, gw netip.Addr, dev string, want bool) error {
		i, ok, err := find(k, dev)
		if err != nil {
			return err
		}
		have := false
		if ok {
			if have, err = hasRoute(k, dst, gw, i.Index); err != nil {
				return err
			}
		}
		switch {
		case want && !have:
			add("route to %s via %s missing", dst, gw)
		case !want && have && !autoOn(i, dst.Addr().Is6()):
			add("route to %s via %s added", dst, gw)
		}
		return nil
	}
	added := func(dst netip.Prefix, gw netip.Addr, dev string) error {
		if slices.ContainsFunc(l.Routes, func(r routeState) bool { return r.Dst == dst && r.Gw == gw }) {
			return nil
		}
		return route(dst, gw, dev, false)
	}
	for _, r := range l.Routes {
		if err := route(r.Dst, r.Gw, r.Dev, true); err != nil {
			return nil, err
		}
	}
	for a, g := range p.gw {
		if g != nil {
			if err := added(defaultDst(a), g.addr, g.dev); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range p.ifaces {
		for _, r := range f.routes {
			if err := added(r.dst, r.gw, f.name); err != nil {
				return nil, err
			}
		}
	}
	return left, nil
}
