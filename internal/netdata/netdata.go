// Package netdata parses OpenStack Nova's network_data.json into typed values.
//
// The document is untrusted and its consumer writes files a shell later
// evaluates, so nothing but typed values (netip, integers, a validated MAC)
// leaves this package for rendering. Link ids are kept for messages only.
package netdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Caps on the document.
const (
	MaxBody     = 256 << 10
	MaxLinks    = 32
	MaxNetworks = 64
	MaxRoutes   = 64
	MaxDNS      = 16
	maxDepth    = 16
)

// Mode says how a network gets its address.
type Mode int

// The modes. DHCPv6 stands for ipv6_dhcp and dhcpv6-stateful, whose address
// only a DHCPv6 client obtains; SLAAC includes dhcpv6-stateless.
const (
	Static Mode = iota
	DHCP4
	SLAAC
	DHCPv6
)

// Route is one route of a static network.
type Route struct {
	Dst netip.Prefix // masked; Bits() == 0 is a default route
	Gw  netip.Addr   // without zone
}

// Network is one L3 configuration of a link.
type Network struct {
	Mode    Mode
	Address netip.Prefix // Static only
	Routes  []Route      // Static only
}

// Link is one interface the document configures, or the parent of a VLAN.
type Link struct {
	ID       string // untrusted: quote it, never write it
	MAC      net.HardwareAddr
	MTU      int // 0: leave as it is
	VLANID   int // 0: a physical interface
	Parent   int // index in Config.Links of the VLAN's parent
	Networks []Network
}

// Config is a validated document. Links holds parents before the VLANs on them.
type Config struct {
	Links []Link
	DNS   []netip.Addr // empty unless a network cannot learn its resolvers
	// DroppedDNS holds the IPv6 link-local resolvers of the document, which
	// need an interface and are not to be configured.
	DroppedDNS []netip.Addr
	// MoreDroppedDNS reports that there were over MaxDNS of those, so that
	// DroppedDNS does not name them all.
	MoreDroppedDNS bool
}

// HasVLAN reports whether some link is a VLAN.
func (c *Config) HasVLAN() bool {
	return slices.ContainsFunc(c.Links, func(l Link) bool { return l.VLANID != 0 })
}

// HasStatic reports whether some network needs a fixed address.
func (c *Config) HasStatic() bool {
	return slices.ContainsFunc(c.Links, func(l Link) bool {
		return slices.ContainsFunc(l.Networks, func(n Network) bool { return n.Mode == Static })
	})
}

type object = map[string]any

// decode reads one JSON value, refusing duplicate keys and trailing data.
func decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := value(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("data after the document")
	}
	return v, nil
}

func value(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	if depth >= maxDepth {
		return nil, errors.New("nested too deeply")
	}
	var obj object
	list := []any{}
	if delim == '{' {
		obj = object{}
	}
	for d.More() {
		var key string
		if obj != nil {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			// The decoder only yields a string here.
			key, _ = k.(string)
			if _, dup := obj[key]; dup {
				return nil, fmt.Errorf("duplicate key %q", key)
			}
		}
		v, err := value(d, depth+1)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			obj[key] = v
		} else {
			list = append(list, v)
		}
	}
	if _, err := d.Token(); err != nil { // the closing delimiter
		return nil, err
	}
	if obj != nil {
		return obj, nil
	}
	return list, nil
}

// objects returns the list of objects under key, at most max of them.
func objects(o object, key string, max int) ([]object, error) {
	v := o[key]
	if v == nil {
		return nil, nil
	}
	l, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%q is not a list", key)
	}
	if len(l) > max {
		return nil, fmt.Errorf("%q holds %d entries, more than %d", key, len(l), max)
	}
	out := make([]object, len(l))
	for i, e := range l {
		if out[i], ok = e.(object); !ok {
			return nil, fmt.Errorf("%q holds something that is not an object", key)
		}
	}
	return out, nil
}

func str(o object, key string) (string, error) {
	s, ok := o[key].(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%q is missing or not a string", key)
	}
	return s, nil
}

func integer(o object, key string, min, max int64) (int, error) {
	n, ok := o[key].(json.Number)
	if !ok {
		return 0, fmt.Errorf("%q is missing or not a number", key)
	}
	i, err := n.Int64()
	if err != nil || i < min || i > max {
		return 0, fmt.Errorf("%q is %q, want an integer in %d..%d", key, n.String(), min, max)
	}
	return int(i), nil
}

var macRe = regexp.MustCompile(`^[0-9A-Fa-f]{2}([:-][0-9A-Fa-f]{2}){5}$`)

// parseMAC is a variable so that a test can reach the refusal behind macRe.
var parseMAC = net.ParseMAC

func mac(o object, key string) (net.HardwareAddr, error) {
	s, err := str(o, key)
	if err != nil {
		return nil, err
	}
	if !macRe.MatchString(s) {
		return nil, fmt.Errorf("%q is not a MAC address: %q", key, s)
	}
	m, err := parseMAC(strings.ReplaceAll(s, "-", ":"))
	if err != nil {
		return nil, fmt.Errorf("%q: %w", key, err)
	}
	if m[0]&1 != 0 || bytes.Equal(m, make([]byte, 6)) {
		return nil, fmt.Errorf("%q is not a unicast MAC address: %q", key, s)
	}
	return m, nil
}

// address parses the unicast address under key, of the given family.
func address(o object, key string, v6 bool) (netip.Addr, error) {
	a, err := rawAddr(o, key, v6)
	if err != nil {
		return a, err
	}
	if !usable(a) {
		return a, fmt.Errorf("%q is not a usable unicast address: %s", key, a)
	}
	return a, nil
}

func usable(a netip.Addr) bool {
	return !a.IsUnspecified() && !a.IsMulticast() && !a.IsLoopback() && a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// rawAddr parses an address of the given family: no zone, no v4-in-v6, and no
// link-local with bytes 2-3 set. The kernel keeps the interface index there, so
// such a gateway or destination would not read back as it was written.
func rawAddr(o object, key string, v6 bool) (netip.Addr, error) {
	s, err := str(o, key)
	if err != nil {
		return netip.Addr{}, err
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" || a.Is4In6() || a.Is6() != v6 {
		return netip.Addr{}, fmt.Errorf("%q is not a plain address of the network's family: %q", key, s)
	}
	if b := a.As16(); v6 && a.IsLinkLocalUnicast() && b[2]|b[3] != 0 {
		return netip.Addr{}, fmt.Errorf("%q is a link-local address carrying an interface index: %q", key, s)
	}
	return a, nil
}

// maskBits is the prefix length of a contiguous netmask.
func maskBits(m netip.Addr) (int, error) {
	ones, bits := net.IPMask(m.AsSlice()).Size()
	if bits == 0 {
		return 0, fmt.Errorf("netmask %s is not contiguous", m)
	}
	return ones, nil
}

func prefixOf(o object, addrKey, maskKey string, v6 bool) (netip.Addr, int, error) {
	a, err := rawAddr(o, addrKey, v6)
	if err != nil {
		return a, 0, err
	}
	m, err := rawAddr(o, maskKey, v6)
	if err != nil {
		return a, 0, err
	}
	n, err := maskBits(m)
	return a, n, err
}

// dnsServices appends the resolvers of o's "services". It sets more when it
// leaves a link-local one out of dns for being over the cap.
func dnsServices(dns []netip.Addr, o object, more *bool) ([]netip.Addr, error) {
	svcs, err := objects(o, "services", MaxNetworks*MaxDNS)
	if err != nil {
		return nil, err
	}
	for _, s := range svcs {
		if s["type"] != "dns" {
			continue
		}
		str, err := str(s, "address")
		if err != nil {
			return nil, err
		}
		a, err := netip.ParseAddr(str)
		// A loopback resolver is legitimate (a local cache).
		if err != nil || a.Zone() != "" || a.Is4In6() || a.IsUnspecified() || a.IsMulticast() {
			return nil, fmt.Errorf("DNS server %q is not a usable address", str)
		}
		if slices.Contains(dns, a) {
			continue
		}
		// Link-local resolvers are dropped by assemble: they are bounded
		// apart, so that they never take the place of a usable one.
		n := 0
		for _, d := range dns {
			if linkLocal6(d) == linkLocal6(a) {
				n++
			}
		}
		*more = *more || n == MaxDNS && linkLocal6(a)
		if n == MaxDNS {
			if linkLocal6(a) {
				continue
			}
			return nil, fmt.Errorf("more than %d DNS servers", MaxDNS)
		}
		dns = append(dns, a)
	}
	return dns, nil
}

func linkLocal6(a netip.Addr) bool { return a.Is6() && a.IsLinkLocalUnicast() }

var modes = map[string]struct {
	v6   bool
	mode Mode
}{
	"ipv4":                  {false, Static},
	"ipv4_dhcp":             {false, DHCP4},
	"ipv6":                  {true, Static},
	"ipv6_slaac":            {true, SLAAC},
	"ipv6_dhcpv6-stateless": {true, SLAAC},
	"ipv6_dhcpv6-stateful":  {true, DHCPv6},
	"ipv6_dhcp":             {true, DHCPv6},
}

func routes(o object, v6 bool, self netip.Prefix, dns []netip.Addr, more *bool) ([]Route, []netip.Addr, error) {
	list, err := objects(o, "routes", MaxRoutes)
	if err != nil {
		return nil, nil, err
	}
	var out []Route
	for _, r := range list {
		dst, bits, err := prefixOf(r, "network", "netmask", v6)
		if err != nil {
			return nil, nil, fmt.Errorf("route: %w", err)
		}
		if dst.IsMulticast() || dst.IsLoopback() || bits == 0 && !dst.IsUnspecified() {
			return nil, nil, fmt.Errorf("route: destination %s/%d refused", dst, bits)
		}
		gw, err := address(r, "gateway", v6)
		if err != nil {
			return nil, nil, fmt.Errorf("route: %w", err)
		}
		if !self.Contains(gw) && !(v6 && gw.IsLinkLocalUnicast()) {
			return nil, nil, fmt.Errorf("route: gateway %s is outside %s", gw, self.Masked())
		}
		if dns, err = dnsServices(dns, r, more); err != nil {
			return nil, nil, err
		}
		rt := Route{Dst: netip.PrefixFrom(dst, bits).Masked(), Gw: gw}
		if !slices.Contains(out, rt) {
			out = append(out, rt)
		}
	}
	return out, dns, nil
}

// Parse validates the whole document. A nil Config with a nil error means there
// is nothing to do ({} or null).
func Parse(b []byte) (*Config, error) {
	c, err := parse(b)
	if err != nil {
		return nil, fmt.Errorf("network_data.json: %w", err)
	}
	return c, nil
}

func parse(b []byte) (*Config, error) {
	if len(b) > MaxBody {
		return nil, fmt.Errorf("larger than %d bytes", MaxBody)
	}
	v, err := decode(b)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	top, ok := v.(object)
	if !ok {
		return nil, errors.New("not an object")
	}
	rawLinks, err := objects(top, "links", MaxLinks)
	if err != nil {
		return nil, err
	}
	nets, err := objects(top, "networks", MaxNetworks)
	if err != nil {
		return nil, err
	}

	links := make([]Link, len(rawLinks))
	parents := make([]string, len(rawLinks))
	byID := map[string]int{}
	seenMAC := map[string]bool{}
	for i, l := range rawLinks {
		k := &links[i]
		if k.ID, err = str(l, "id"); err != nil {
			return nil, fmt.Errorf("link: %w", err)
		}
		if _, dup := byID[k.ID]; dup {
			return nil, fmt.Errorf("link id %q appears twice", k.ID)
		}
		byID[k.ID] = i
		if err := parseLink(k, &parents[i], l); err != nil {
			return nil, fmt.Errorf("link %q: %w", k.ID, err)
		}
		if k.VLANID == 0 {
			if seenMAC[k.MAC.String()] {
				return nil, fmt.Errorf("MAC %s appears on two links", k.MAC)
			}
			seenMAC[k.MAC.String()] = true
		}
	}

	var dns []netip.Addr
	needDNS, moreLinkLocal := false, false
	for _, n := range nets {
		id, err := str(n, "link")
		if err != nil {
			return nil, fmt.Errorf("network: %w", err)
		}
		i, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("network refers to the unknown link %q", id)
		}
		typ, err := str(n, "type")
		if err != nil {
			return nil, fmt.Errorf("network: %w", err)
		}
		m, ok := modes[typ]
		if !ok {
			return nil, fmt.Errorf("network type %q is not supported", typ)
		}
		nw := Network{Mode: m.mode}
		if m.mode == Static {
			a, bits, err := prefixOf(n, "ip_address", "netmask", m.v6)
			if err != nil {
				return nil, fmt.Errorf("network on link %q: %w", id, err)
			}
			// The kernel gives an interface its link-local address itself.
			if m.v6 && a.IsLinkLocalUnicast() {
				return nil, fmt.Errorf("network on link %q: %s is an IPv6 link-local address, which cannot be configured statically", id, a)
			}
			if !usable(a) || bits == 0 {
				return nil, fmt.Errorf("network on link %q: address %s/%d refused", id, a, bits)
			}
			nw.Address = netip.PrefixFrom(a, bits)
			if nw.Routes, dns, err = routes(n, m.v6, nw.Address, dns, &moreLinkLocal); err != nil {
				return nil, fmt.Errorf("network on link %q: %w", id, err)
			}
		}
		// DHCPv4 and SLAAC learn their resolvers; OpenBSD has no DHCPv6 client.
		if m.mode == Static || m.mode == DHCPv6 {
			needDNS = true
			if dns, err = dnsServices(dns, n, &moreLinkLocal); err != nil {
				return nil, err
			}
		}
		if m.v6 && links[i].MTU != 0 && links[i].MTU < 1280 {
			return nil, fmt.Errorf("link %q: MTU %d is below the IPv6 minimum of 1280", id, links[i].MTU)
		}
		links[i].Networks = append(links[i].Networks, nw)
	}
	// Nova's global list repeats every subnet's resolvers, DHCP ones included:
	// it is read only when a network cannot learn them.
	if needDNS {
		if dns, err = dnsServices(dns, top, &moreLinkLocal); err != nil {
			return nil, err
		}
	}
	c, err := assemble(links, parents, byID, dns)
	if c != nil {
		c.MoreDroppedDNS = moreLinkLocal
	}
	return c, err
}

func parseLink(k *Link, parent *string, l object) error {
	typ, err := str(l, "type")
	if err != nil {
		return err
	}
	switch typ {
	case "bond":
		return errors.New("bonds are not supported")
	case "vlan":
		if k.VLANID, err = integer(l, "vlan_id", 1, 4094); err != nil {
			return err
		}
		if *parent, err = str(l, "vlan_link"); err != nil {
			return err
		}
		if k.MAC, err = mac(l, "vlan_mac_address"); err != nil {
			return err
		}
	default:
		// Nova passes legacy vif types (ovs, bridge...) through: all physical.
		if k.MAC, err = mac(l, "ethernet_mac_address"); err != nil {
			return err
		}
	}
	if l["mtu"] != nil {
		if k.MTU, err = integer(l, "mtu", 576, 65535); err != nil {
			return err
		}
	}
	return nil
}

// assemble keeps the links that have a network and the parents of those,
// physical interfaces first.
func assemble(links []Link, parents []string, byID map[string]int, dns []netip.Addr) (*Config, error) {
	used := make([]bool, len(links))
	vlanIDs := map[int]bool{}
	for i, k := range links {
		if len(k.Networks) == 0 {
			continue
		}
		used[i] = true
		if k.VLANID == 0 {
			continue
		}
		p, ok := byID[parents[i]]
		if !ok || links[p].VLANID != 0 {
			return nil, fmt.Errorf("link %q: vlan_link %q is not a physical link", k.ID, parents[i])
		}
		if vlanIDs[k.VLANID] {
			return nil, fmt.Errorf("VLAN id %d appears twice", k.VLANID)
		}
		vlanIDs[k.VLANID] = true
		used[p] = true
	}
	c := &Config{}
	// Without a zone, an IPv6 link-local resolver cannot be reached.
	for _, d := range dns {
		if linkLocal6(d) {
			c.DroppedDNS = append(c.DroppedDNS, d)
		} else {
			c.DNS = append(c.DNS, d)
		}
	}
	at := map[int]int{}
	for i, k := range links {
		if used[i] && k.VLANID == 0 {
			at[i] = len(c.Links)
			c.Links = append(c.Links, k)
		}
	}
	for i, k := range links {
		if used[i] && k.VLANID != 0 {
			k.Parent = at[byID[parents[i]]]
			c.Links = append(c.Links, k)
		}
	}
	if len(c.Links) == 0 {
		return nil, nil
	}
	return c, nil
}
