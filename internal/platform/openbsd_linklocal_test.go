package platform_test

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestOpenBSDStaticIPv4LinkLocal(t *testing.T) {
	f := newNet(t)
	doc := strings.Replace(ipv4Only, "10.0.0.5", "169.254.7.5", 1)
	if err := f.apply(doc, true); err != nil {
		t.Fatalf("%v (ran %q)", err, f.ran)
	}
	if !slices.Contains(f.nic("vio0").addrs, netip.MustParsePrefix("169.254.7.5/24")) {
		t.Errorf("addresses: %v", f.nic("vio0").addrs)
	}
}

func TestOpenBSDGlobalKeepsLinkLocal(t *testing.T) {
	f := newNet(t)
	withLinkLocals(f, "vio0")
	f.put("etc/hostname.vio0", "inet autoconf\ninet6 2001:db8::9 64\n")
	n := f.nic("vio0")
	n.addrs = append(n.addrs, netip.MustParsePrefix("2001:db8::9/64"))
	if err := f.apply(ipv4Only, true); err != nil {
		t.Fatal(err)
	}
	if !f.linkLocal("vio0") {
		t.Errorf("a global address left without link-local: %v", n.addrs)
	}
}

// A link-local set by hand comes back alone, though adding it makes the kernel
// attach the derived one first.
func TestOpenBSDRestoresOnlyTheRecordedLinkLocal(t *testing.T) {
	f := newNet(t)
	f.attach = true
	n := f.nic("vio0")
	n.addrs = append(n.addrs, netip.MustParsePrefix("fe80::abcd/64"))
	before := f.running()
	f.deaf = 1
	err := f.apply(ipv4Only, true)
	if err == nil || !strings.Contains(err.Error(), "previous configuration restored") {
		t.Fatalf("error: %v (ran %q)", err, f.ran)
	}
	if got := f.running(); got != before {
		t.Errorf("running:\n%s\nwant:\n%s\nran %q", got, before, f.ran)
	}
}

// What a rollback could not put back is named, and nothing claims it is.
func TestOpenBSDIncompleteRestoreSaysSo(t *testing.T) {
	f := newNet(t)
	withLinkLocals(f, "vio0")
	f.deaf = 2 // the static address, then the link-local on the way back
	err := f.apply(ipv4Only, true)
	if err == nil {
		t.Fatal("applied")
	}
	if s := err.Error(); strings.Contains(s, "restored") || !strings.Contains(s, "vio0: address fe80::1/64 missing") {
		t.Errorf("error: %v (ran %q)", err, f.ran)
	}
}
