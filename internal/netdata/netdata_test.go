package netdata

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

const (
	link0   = `{"id":"tap0","type":"ovs","ethernet_mac_address":"FA:16:3E:00:00:01","mtu":1450,"vif_id":"x"}`
	link1   = `{"id":"tap1","type":"phy","ethernet_mac_address":"fa-16-3e-00-00-02","mtu":null}`
	vlan0   = `{"id":"v0","type":"vlan","vlan_id":7,"vlan_link":"tap0","vlan_mac_address":"fa:16:3e:00:00:03"}`
	static4 = `{"id":"network0","type":"ipv4","link":"tap0","ip_address":"10.0.0.5","netmask":"255.255.255.0",` +
		`"routes":[{"network":"0.0.0.0","netmask":"0.0.0.0","gateway":"10.0.0.1"},` +
		`{"network":"172.16.5.9","netmask":"255.255.0.0","gateway":"10.0.0.254","services":[{"type":"dns","address":"10.0.0.53"}]}],` +
		`"network_id":"n","services":[{"type":"dns","address":"10.0.0.2"}]}`
	static6 = `{"id":"network1","type":"ipv6","link":"tap0","ip_address":"2001:db8::5","netmask":"ffff:ffff:ffff:ffff::",` +
		`"routes":[{"network":"::","netmask":"::","gateway":"fe80::1"}]}`
	dhcp4 = `{"id":"network2","type":"ipv4_dhcp","link":"tap1","network_id":"n"}`
	dnsG  = `[{"type":"dns","address":"10.0.0.2"},{"type":"dns","address":"10.0.0.3"},{"type":"ntp","address":"x"}]`
)

func doc(links, nets string) []byte {
	return []byte(fmt.Sprintf(`{"links":[%s],"networks":[%s],"services":%s}`, links, nets, dnsG))
}

func TestParseNova(t *testing.T) {
	c, err := Parse(doc(link0+","+link1, static4+","+static6+","+dhcp4))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Links) != 2 || !c.HasStatic() {
		t.Fatalf("%+v", c)
	}
	n := c.Links[0].Networks
	if n[0].Address.String() != "10.0.0.5/24" || n[0].Routes[1].Dst.String() != "172.16.0.0/16" || n[1].Address.String() != "2001:db8::5/64" {
		t.Errorf("%+v", n)
	}
	if got := fmt.Sprint(c.DNS); got != "[10.0.0.53 10.0.0.2 10.0.0.3]" {
		t.Errorf("DNS %s", got)
	}
	if c.Links[0].MTU != 1450 || c.Links[1].MTU != 0 || c.Links[1].Networks[0].Mode != DHCP4 {
		t.Errorf("%+v", c.Links)
	}
}

// A DHCP image must not get resolvers from the global list, which Nova fills
// from DHCP subnets too.
func TestParseDynamicHasNoDNS(t *testing.T) {
	for _, typ := range []string{"ipv4_dhcp", "ipv6_slaac", "ipv6_dhcpv6-stateless"} {
		c, err := Parse(doc(link1, `{"type":"`+typ+`","link":"tap1","ip_address":"junk"}`))
		if err != nil || len(c.DNS) != 0 || c.HasStatic() {
			t.Errorf("%s: %+v %v", typ, c, err)
		}
	}
}

func TestParseVLAN(t *testing.T) {
	c, err := Parse(doc(vlan0+","+link0, strings.Replace(static4, `"link":"tap0"`, `"link":"v0"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Links) != 2 || c.Links[0].ID != "tap0" || len(c.Links[0].Networks) != 0 || c.Links[1].VLANID != 7 || c.Links[1].Parent != 0 {
		t.Fatalf("%+v", c.Links)
	}
}

func TestParseNothing(t *testing.T) {
	for _, s := range []string{`{}`, `null`, `{"links":[],"networks":[]}`, string(doc(link0, ""))} {
		if c, err := Parse([]byte(s)); c != nil || err != nil {
			t.Errorf("%s: %+v %v", s, c, err)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	ok4 := func(old, new string) []byte { return doc(link0, strings.Replace(static4, old, new, 1)) }
	lk := func(old, new string) []byte { return doc(strings.Replace(link0, old, new, 1), static4) }
	cases := map[string][]byte{
		"not JSON":         []byte(`{`),
		"trailing":         []byte(`{} {}`),
		"not object":       []byte(`[]`),
		"deep":             []byte(strings.Repeat("[", 40) + strings.Repeat("]", 40)),
		"too large":        []byte(`{"a":"` + strings.Repeat("a", MaxBody) + `"}`),
		"duplicate key":    []byte(`{"links":[],"links":[]}`),
		"links type":       []byte(`{"links":{}}`),
		"link type":        []byte(`{"links":[1]}`),
		"too many links":   doc(strings.Repeat(link0+",", MaxLinks)+link0, ""),
		"duplicate id":     doc(link0+","+link0, ""),
		"duplicate MAC":    doc(link0+","+strings.Replace(link0, "tap0", "tap9", 1), ""),
		"bond":             lk(`"ovs"`, `"bond"`),
		"no MAC":           lk(`ethernet_mac_address`, `x`),
		"MAC shell":        lk(`FA:16:3E:00:00:01`, `$(reboot)`),
		"MAC multicast":    lk(`FA:16:3E:00:00:01`, `01:00:5e:00:00:01`),
		"MAC zero":         lk(`FA:16:3E:00:00:01`, `00:00:00:00:00:00`),
		"MTU small":        lk(`1450`, `100`),
		"MTU large":        lk(`1450`, `65536`),
		"MTU string":       lk(`1450`, `"1450"`),
		"MTU below IPv6":   doc(strings.Replace(link0, "1450", "1000", 1), static6),
		"vlan id":          doc(link0+","+strings.Replace(vlan0, ":7,", ":4095,", 1), ""),
		"vlan parent":      doc(strings.Replace(vlan0, "tap0", "nope", 1), strings.Replace(static4, `"link":"tap0"`, `"link":"v0"`, 1)),
		"vlan twice":       doc(link0+","+vlan0+","+strings.Replace(vlan0, "v0", "v1", 1), strings.Replace(static4, `"link":"tap0"`, `"link":"v0"`, 1)+","+strings.Replace(static4, `"link":"tap0"`, `"link":"v1"`, 1)),
		"unknown link":     ok4(`"link":"tap0"`, `"link":"tap7"`),
		"unknown type":     ok4(`"ipv4"`, `"ipx"`),
		"family":           ok4(`10.0.0.5`, `2001:db8::1`),
		"address shell":    ok4(`10.0.0.5`, `10.0.0.5; reboot`),
		"address zone":     doc(link0, strings.Replace(static6, "2001:db8::5", "2001:db8::5%vio0", 1)),
		"address mapped":   doc(link0, strings.Replace(static6, "2001:db8::5", "::ffff:10.0.0.5", 1)),
		"link-local":       doc(link0, strings.Replace(static6, "2001:db8::5", "fe80::5", 1)),
		"gateway scoped":   doc(link0, strings.Replace(static6, `"fe80::1"`, `"fe80:1::1"`, 1)),
		"route scoped":     doc(link0, strings.Replace(static6, `"network":"::","netmask":"::"`, `"network":"fe80:1::","netmask":"ffff:ffff::"`, 1)),
		"DNS zoned":        ok4(`10.0.0.2"`, `fe80::53%vio0"`),
		"loopback":         ok4(`10.0.0.5`, `127.0.0.2`),
		"multicast":        ok4(`10.0.0.5`, `224.0.0.2`),
		"unspecified":      ok4(`10.0.0.5`, `0.0.0.0`),
		"broadcast":        ok4(`10.0.0.5`, `255.255.255.255`),
		"mask holes":       ok4(`"255.255.255.0"`, `"255.0.255.0"`),
		"mask zero":        ok4(`"255.255.255.0"`, `"0.0.0.0"`),
		"route mask":       ok4(`"255.255.0.0"`, `"0.255.0.0"`),
		"route zero mask":  ok4(`"255.255.0.0"`, `"0.0.0.0"`),
		"route multicast":  ok4(`172.16.5.9`, `224.0.0.0`),
		"gateway outside":  ok4(`10.0.0.254`, `10.0.1.1`),
		"gateway missing":  ok4(`"gateway":"10.0.0.254",`, ``),
		"DNS shell":        ok4(`10.0.0.2"`, `10.0.0.2 !x"`),
		"DNS unspecified":  ok4(`10.0.0.2"`, `0.0.0.0"`),
		"too many DNS":     ok4(`[{"type":"dns","address":"10.0.0.2"}]`, dnsList(MaxDNS+1)),
		"too many routes":  ok4(`"routes":[`, `"routes":[`+strings.Repeat(`{},`, MaxRoutes)),
		"too many network": doc(link0, strings.Repeat(static4+",", MaxNetworks)+static4),
	}
	top := func(services string) []byte {
		return []byte(`{"links":[` + link0 + `],"networks":[` + static4 + `],"services":` + services + `}`)
	}
	vl := func(old string) []byte { return doc(link0+","+strings.Replace(vlan0, old, "", 1), "") }
	for name, b := range map[string][]byte{
		"empty":            []byte(``),
		"cut object":       []byte(`{"links":[],`),
		"cut list":         []byte(`{"links":[1,`),
		"bad key":          []byte(`{1:2}`),
		"bad value":        []byte(`{"links":!}`),
		"unclosed":         []byte(`{"links":[]`),
		"bad second key":   []byte(`{"":1,!}`),
		"wrong closer":     []byte(`{"links":[}`),
		"no link id":       lk(`"id":"tap0",`, ``),
		"no link type":     lk(`"type":"ovs",`, ``),
		"vlan no id":       vl(`"vlan_id":7,`),
		"vlan no parent":   vl(`"vlan_link":"tap0",`),
		"vlan no MAC":      vl(`,"vlan_mac_address":"fa:16:3e:00:00:03"`),
		"networks type":    []byte(`{"networks":{}}`),
		"no network link":  ok4(`"link":"tap0",`, ``),
		"no network type":  ok4(`"type":"ipv4",`, ``),
		"address missing":  ok4(`"ip_address":"10.0.0.5",`, ``),
		"mask missing":     ok4(`"netmask":"255.255.255.0",`, ``),
		"routes type":      ok4(`"routes":[`, `"routes":{},"x":[`),
		"route no network": ok4(`"network":"172.16.5.9",`, ``),
		"route DNS":        ok4(`10.0.0.53"`, `nope"`),
		"gateway zero":     ok4(`10.0.0.254`, `0.0.0.0`),
		"services type":    top(`{}`),
		"DNS missing":      top(`[{"type":"dns"}]`),
		"top DNS":          top(`[{"type":"dns","address":"nope"}]`),
	} {
		cases[name] = b
	}
	// Each refusal has its own words: a document refused by some later check
	// instead would pass a bare "it was refused".
	want := map[string]string{
		"empty": "network_data.json: EOF", "not JSON": "unexpected end of JSON", "trailing": "data after the document",
		"not object": "not an object", "deep": "nested too deeply", "too large": "larger than",
		"duplicate key": `duplicate key "links"`, "cut object": "unexpected end of JSON", "cut list": "unexpected end of JSON",
		"bad key": "member name must be a string", "bad value": "looking for beginning of value",
		"unclosed": "unexpected end of JSON", "bad second key": "invalid character", "wrong closer": "invalid character",
		"links type": `"links" is not a list`, "link type": `"links" holds something that is not an object`,
		"networks type": `"networks" is not a list`, "services type": `"services" is not a list`,
		"routes type": `"routes" is not a list`, "too many links": "holds 33 entries, more than 32",
		"too many routes": "holds 66 entries, more than 64", "too many network": "holds 65 entries, more than 64",
		"too many DNS": "more than 16 DNS servers", "duplicate id": `link id "tap0" appears twice`,
		"duplicate MAC": "appears on two links", "bond": "bonds are not supported",
		"no link id": `link: "id" is missing`, "no link type": `"type" is missing`,
		"no MAC": `"ethernet_mac_address" is missing`, "MAC shell": "is not a MAC address",
		"MAC multicast": "is not a unicast MAC address", "MAC zero": "is not a unicast MAC address",
		"MTU small": `"mtu" is "100", want an integer`, "MTU large": `"mtu" is "65536", want an integer`,
		"MTU string": `"mtu" is missing or not a number`, "MTU below IPv6": "below the IPv6 minimum",
		"vlan id": `"vlan_id" is "4095", want an integer`, "vlan no id": `"vlan_id" is missing`,
		"vlan parent": "is not a physical link", "vlan no parent": `"vlan_link" is missing`,
		"vlan no MAC": `"vlan_mac_address" is missing`, "vlan twice": "VLAN id 7 appears twice",
		"unknown link": `unknown link "tap7"`, "unknown type": `network type "ipx" is not supported`,
		"no network link": `network: "link" is missing`, "no network type": `network: "type" is missing`,
		"address missing": `"ip_address" is missing`, "mask missing": `"netmask" is missing`,
		"family": "not a plain address", "address shell": "not a plain address", "address zone": "not a plain address",
		"address mapped": "not a plain address", "link-local": "cannot be configured statically",
		"gateway scoped": `"gateway" is a link-local address carrying`, "route scoped": `"network" is a link-local address carrying`,
		"DNS zoned": "is not a usable address", "DNS shell": "is not a usable address",
		"DNS unspecified": "is not a usable address", "DNS missing": `"address" is missing`,
		"top DNS": `network_data.json: DNS server "nope"`, "route DNS": `on link "tap0": DNS server "nope"`,
		"loopback": "address 127.0.0.2/24 refused", "multicast": "address 224.0.0.2/24 refused",
		"unspecified": "address 0.0.0.0/24 refused", "broadcast": "address 255.255.255.255/24 refused",
		"mask zero": "address 10.0.0.5/0 refused", "mask holes": "netmask 255.0.255.0 is not contiguous",
		"route mask": "route: netmask 0.255.0.0 is not contiguous", "route zero mask": "route: destination 172.16.5.9/0 refused",
		"route multicast": "route: destination 224.0.0.0/16 refused", "route no network": `route: "network" is missing`,
		"gateway outside": "is outside 10.0.0.0/24", "gateway missing": `route: "gateway" is missing`,
		"gateway zero": `"gateway" is not a usable unicast address`,
	}
	for name, b := range cases {
		c, err := Parse(b)
		if err == nil {
			t.Errorf("%s: accepted: %+v", name, c)
			continue
		}
		if w, ok := want[name]; !ok || !strings.Contains(err.Error(), w) {
			t.Errorf("%s: refused with %q, want %q", name, err, w)
		}
	}
	if len(want) != len(cases) {
		t.Errorf("%d expectations for %d cases", len(want), len(cases))
	}
}

// macRe lets nothing through that net.ParseMAC refuses today: the refusal behind
// it is reached through the variable.
func TestParseSurfacesMACError(t *testing.T) {
	real := parseMAC
	t.Cleanup(func() { parseMAC = real })
	parseMAC = func(s string) (net.HardwareAddr, error) {
		m, _ := real(s)
		return m, errors.New("odd MAC")
	}
	if c, err := Parse(doc(link0, static4)); err == nil || !strings.Contains(err.Error(), "odd MAC") {
		t.Errorf("%+v %v", c, err)
	}
}

func dnsList(n int) string {
	var s []string
	for i := range n {
		s = append(s, fmt.Sprintf(`{"type":"dns","address":"10.9.0.%d"}`, i+1))
	}
	return "[" + strings.Join(s, ",") + "]"
}

// A link-local IPv6 resolver is dropped, alone: the rest of the document stays.
func TestParseDropsLinkLocalDNS(t *testing.T) {
	services := func(addrs ...string) []byte {
		var s []string
		for _, a := range addrs {
			s = append(s, `{"type":"dns","address":"`+a+`"}`)
		}
		return []byte(`{"links":[` + link0 + `],"networks":[` + static4 + `],"services":[` + strings.Join(s, ",") + `]}`)
	}
	// static4 has resolvers of its own, which come after the global ones.
	c, err := Parse(services("fe80::53", "10.9.0.1", "fe80::53", "2001:db8::53"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(c.DroppedDNS); got != "[fe80::53]" {
		t.Errorf("dropped %s", got)
	}
	for _, d := range c.DNS {
		if d.IsLinkLocalUnicast() {
			t.Errorf("kept %s", d)
		}
	}
	if !c.HasStatic() || len(c.Links[0].Networks[0].Routes) == 0 || len(c.DNS) < 2 {
		t.Errorf("rest of the document: %+v", c)
	}

	only := strings.Replace(static4, `"address":"10.0.0.2"`, `"address":"fe80::53"`, 1)
	only = strings.ReplaceAll(only, "10.0.0.53", "fe80::54")
	c, err = Parse([]byte(`{"links":[` + link0 + `],"networks":[` + only + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.DNS) != 0 || len(c.DroppedDNS) == 0 || !c.HasStatic() {
		t.Errorf("only resolver: DNS %v dropped %v", c.DNS, c.DroppedDNS)
	}

	// Dropped resolvers do not take the place of usable ones, and stay bounded.
	// Going over the cap is reported: those are not in DroppedDNS. static4
	// brings no link-local resolver of its own.
	var many []string
	for i := range MaxDNS + 4 {
		many = append(many, fmt.Sprintf("fe80::%x", i+1))
	}
	for _, n := range []int{MaxDNS, MaxDNS + 1, MaxDNS + 4} {
		c, err = Parse(services(append(many[:n:n], "10.9.0.1")...))
		if err != nil || len(c.DroppedDNS) != MaxDNS || !slices.Contains(c.DNS, netip.MustParseAddr("10.9.0.1")) {
			t.Fatalf("%d: %v %+v", n, err, c)
		}
		if c.MoreDroppedDNS != (n > MaxDNS) {
			t.Errorf("%d: MoreDroppedDNS %v", n, c.MoreDroppedDNS)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add(doc(link0, strings.Replace(static4, `10.0.0.2"`, `fe80::53"`, 1)))
	f.Add(doc(link0+","+link1+","+vlan0, static4+","+static6+","+dhcp4))
	f.Add([]byte(`{}`))
	f.Add(doc(link0, strings.Replace(static6, `"fe80::1"`, `"fe80:1::1"`, 1)))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := Parse(b)
		if err != nil || c == nil {
			return
		}
		if len(c.Links) == 0 || len(c.Links) > MaxLinks || len(c.DNS) > MaxDNS {
			t.Fatalf("out of bounds: %+v", c)
		}
		for _, d := range c.DNS {
			if d.Is6() && d.IsLinkLocalUnicast() {
				t.Fatalf("link-local resolver kept: %v", c.DNS)
			}
		}
		for _, d := range c.DroppedDNS {
			if !d.Is6() || !d.IsLinkLocalUnicast() || d.Zone() != "" || len(c.DroppedDNS) > MaxDNS {
				t.Fatalf("dropped: %v", c.DroppedDNS)
			}
		}
		for i, l := range c.Links {
			if l.VLANID != 0 && (l.Parent >= i || c.Links[l.Parent].VLANID != 0) {
				t.Fatalf("parent: %+v", c.Links)
			}
			for _, n := range l.Networks {
				for _, r := range n.Routes {
					for _, a := range []netip.Addr{r.Gw, r.Dst.Addr()} {
						if b := a.As16(); a.Is6() && a.IsLinkLocalUnicast() && b[2]|b[3] != 0 {
							t.Fatalf("scoped: %+v", r)
						}
					}
				}
				if n.Mode == Static && (!n.Address.IsValid() || n.Address.Addr().Zone() != "") {
					t.Fatalf("address: %+v", n)
				}
			}
		}
	})
}
