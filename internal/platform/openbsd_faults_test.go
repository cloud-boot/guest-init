package platform_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/go-openbsd/kernel/ifnet"
)

var errRead = errors.New("injected read")

// read counts what the step only asks; the failRead-th fails.
func (f *fakeNet) read() error {
	f.reads++
	if f.reads == f.failRead {
		return errRead
	}
	return nil
}

func (r faultFiles) ReadFile(p string, max int64) ([]byte, error) {
	if err := r.f.read(); err != nil {
		return nil, err
	}
	return r.Root.ReadFile(p, max)
}

func (r faultFiles) Lstat(p string) (fs.FileInfo, error) {
	if err := r.f.read(); err != nil {
		return nil, err
	}
	return r.Root.Lstat(p)
}

func (r faultFiles) Chown(p string, uid, gid int) error {
	if err := r.f.read(); err != nil {
		return err
	}
	r.f.chowned = append(r.f.chowned, [2]int{uid, gid})
	return r.Root.Chown(p, uid, gid)
}

func (r faultFiles) Remove(p string) error {
	if err := r.f.read(); err != nil {
		return err
	}
	return r.Root.Remove(p)
}

var (
	slaacAddr  = netip.MustParsePrefix("2001:db8:1::a/64")
	manualAddr = netip.MustParsePrefix("2001:db8:2::9/64")
)

// slaacNet is newNet with vio0 also holding a SLAAC address and a manual one.
func slaacNet(t *testing.T) *fakeNet {
	f := newNet(t)
	n := f.nic("vio0")
	n.auto6 = true
	n.addrs = append(n.addrs, slaacAddr, manualAddr)
	f.autoAddr = []netip.Prefix{slaacAddr}
	f.put("etc/hostname.vio0", "inet autoconf\ninet6 autoconf\n")
	return f
}

// vlanNet is newNet holding a vlan7 that is not the described one.
func vlanNet(t *testing.T, parent string, tag int) *fakeNet {
	f := newNet(t)
	f.remove("vlan9")
	v := f.plug("vlan7", f.nic("vio1").mac)
	v.parent, v.tag = parent, tag
	return f
}

const slaac = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01","mtu":1450}],
"networks":[{"type":"ipv4_dhcp","link":"a"},{"type":"ipv6_slaac","link":"a"}]}`

// While the new state settles, a watch that breaks and a state that is undone
// both fail the step, at once: what a later event shows does not forgive it.
// It stands before every test whose step succeeds, which would never return if
// the deadline stopped ending the watch.
func TestOpenBSDSettle(t *testing.T) {
	f := newNet(t)
	var held []netip.Prefix
	take := func() error {
		n := f.nic("vio0")
		held, n.addrs = n.addrs, nil
		return nil
	}
	f.later = []func() error{func() error { return errInjected }, take}
	if err := f.apply(static, true); !errors.Is(err, errInjected) {
		t.Fatalf("broken watch: %v (ran %q)", err, f.ran)
	}
	f = newNet(t)
	f.later = []func() error{take, func() error { f.nic("vio0").addrs = held; return nil }}
	if err := f.apply(static, true); err == nil || !strings.Contains(err.Error(), "does not hold") {
		t.Fatalf("undone and redone: %v (ran %q)", err, f.ran)
	}
	for want, undo := range map[string]func(*nic){
		"is not up":                             func(n *nic) { n.up = false },
		"autoconfiguration is not as described": func(n *nic) { n.auto4 = true },
	} {
		f = newNet(t)
		f.later = []func() error{func() error { undo(f.nic("vio0")); return nil }}
		if err := f.apply(static, true); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v (ran %q)", want, err, f.ran)
		}
	}
}

// A default route that cannot be taken out is not quietly left beside the new
// one.
func TestOpenBSDOtherDefaultStays(t *testing.T) {
	f := newNet(t)
	n := f.nic("vio0")
	n.auto4, n.addrs = false, nil
	f.routes = []ifnet.Route{ifnet.NewRoute(netip.MustParsePrefix("0.0.0.0/0"), netip.MustParseAddr("10.0.0.99"), n.index, true)}
	f.failOn = "unroute 0.0.0.0/0 10.0.0.99"
	if err := f.apply(static, true); !errors.Is(err, errInjected) {
		t.Errorf("%v (ran %q)", err, f.ran)
	}
}

// These stand before every test that leaves a lease in place: a wait that no
// longer ends on an error would hang there instead of failing here.
func TestOpenBSDWaitErrors(t *testing.T) {
	f := newNet(t)
	f.nextErr = errInjected
	if err := f.apply(static, true); !errors.Is(err, errInjected) {
		t.Fatalf("a failed event: %v (ran %q)", err, f.ran)
	}
	f = newNet(t)
	f.stuck = true
	if err := f.apply(static, true); err == nil || !strings.Contains(err.Error(), "still there after 20ms") {
		t.Errorf("a lease that stays: %v", err)
	}
}

// A change the kernel refuses is reported, even where nothing later would show
// it: no lease to wait for, or a vlan that could be created over.
func TestOpenBSDRefusedChange(t *testing.T) {
	f := newNet(t)
	f.nic("vio0").addrs = nil
	f.failOn = "autoconf4 vio0 false"
	if err := f.apply(static, true); !errors.Is(err, errInjected) {
		t.Errorf("autoconf: %v (ran %q)", err, f.ran)
	}
	f = vlanNet(t, "vio0", 8)
	f.failOn = "destroy"
	if err := f.apply(vlan, true); !errors.Is(err, errInjected) {
		t.Errorf("destroy: %v (ran %q)", err, f.ran)
	}
	// A parent its own file configures is only brought up.
	f = newNet(t)
	f.put("etc/hostname.vio1", "up\n")
	f.failOn = "up vio1"
	if err := f.apply(vlan, true); !errors.Is(err, errInjected) {
		t.Errorf("parent: %v (ran %q)", err, f.ran)
	}
}

const v4only = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],
"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0"}]}`

// Whichever write or change fails on the way forward, that failure is the one
// reported: a later check noticing something else would hide what happened.
func TestOpenBSDEveryFailureReported(t *testing.T) {
	for name, s := range map[string]struct {
		net func() *fakeNet
		doc string
	}{
		"static":     {func() *fakeNet { return newNet(t) }, static},
		"to slaac":   {func() *fakeNet { return newNet(t) }, slaac},
		"new vlan":   {func() *fakeNet { f := newNet(t); f.remove("vlan9"); return f }, vlan},
		"other vlan": {func() *fakeNet { return vlanNet(t, "vio0", 8) }, vlan},
		"other mask": {func() *fakeNet {
			f := newNet(t)
			n := f.nic("vio0")
			n.auto4, n.addrs = false, []netip.Prefix{netip.MustParsePrefix("10.0.0.5/16")}
			f.put("etc/hostname.vio0", "inet 10.0.0.5 255.255.0.0\n")
			return f
		}, v4only},
		"other default route": {func() *fakeNet {
			f := newNet(t)
			n := f.nic("vio0")
			n.auto4, n.addrs = false, nil
			f.routes = []ifnet.Route{ifnet.NewRoute(netip.MustParsePrefix("0.0.0.0/0"), netip.MustParseAddr("10.0.0.99"), n.index, true)}
			return f
		}, static},
		"link-local to drop": {func() *fakeNet { f := newNet(t); withLinkLocals(f, "vio0"); return f }, v4only},
	} {
		whole := s.net()
		if err := whole.apply(s.doc, true); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k := 1; k <= whole.op; k++ {
			f := s.net()
			f.failAt = k
			if err := f.apply(s.doc, true); !errors.Is(err, errInjected) {
				t.Errorf("%s: op %d of %d: %v (ran %q)", name, k, whole.op, err, f.ran)
			}
		}
	}
}

// A change the kernel accepts and does not make is noticed by looking again.
func TestOpenBSDIgnoredChange(t *testing.T) {
	for deaf, c := range map[string]struct {
		doc, want string
	}{
		"up vio0":              {static, "is not up"},
		"autoconf4 vio0 false": {static, "autoconfiguration is not as described"},
		"autoconf6 vio0 true":  {slaac, "autoconfiguration is not as described"},
	} {
		f := newNet(t)
		n := f.nic("vio0")
		n.up, n.addrs = false, nil
		f.deafOn = deaf
		if err := f.apply(c.doc, true); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (ran %q)", deaf, err, f.ran)
		}
	}
}

// A route that was there before the step is not taken out on the way back.
func TestOpenBSDKeepsEarlierRoute(t *testing.T) {
	f := earlierRoute(t)
	err := f.apply(static, true)
	if !errors.Is(err, errInjected) {
		t.Fatalf("%v (ran %q)", err, f.ran)
	}
	if slices.Contains(f.ran, "unroute 172.16.0.0/16 10.0.0.254") {
		t.Errorf("took out an earlier route: %q", f.ran)
	}
	// The earlier route is also a planned one: still there is not "added".
	if got := err.Error(); strings.Contains(got, "still differs") || !strings.Contains(got, "leases and IPv6 duplicate detection not awaited") {
		t.Errorf("rolled back: %v", err)
	}
}

// A state that cannot be read back is reported, wherever the reading stops.
func TestOpenBSDUnreadRollback(t *testing.T) {
	for k := 1; ; k++ {
		f := earlierRoute(t)
		f.failRead = k
		err := f.apply(static, true)
		if f.reads < k {
			return
		}
		if !errors.Is(err, errRead) {
			t.Errorf("read %d: %v (ran %q)", k, err, f.ran)
		}
	}
}

// earlierRoute has one of the planned routes already, and a later one fails.
func earlierRoute(t *testing.T) *fakeNet {
	f := newNet(t)
	n := f.nic("vio0")
	n.auto4, n.addrs = false, []netip.Prefix{netip.MustParsePrefix("10.0.0.5/24")}
	f.routes = []ifnet.Route{ifnet.NewRoute(netip.MustParsePrefix("172.16.0.0/16"), netip.MustParseAddr("10.0.0.254"), n.index, true)}
	f.failOn = "route ::/0"
	return f
}

// Without a journal that says what is being replaced, nothing is replaced: not
// when the one left behind cannot be read, nor when a new one cannot be made.
func TestOpenBSDNoJournalNoChange(t *testing.T) {
	f := newNet(t)
	f.put("state/i1/network.journal", "{")
	if err := f.apply(static, true); err == nil || !strings.Contains(err.Error(), "network.journal") {
		t.Errorf("unreadable: %v", err)
	}
	if len(f.ran) != 0 {
		t.Errorf("unreadable: ran %q", f.ran)
	}
	f = newNet(t)
	defer platform.FailMarshalJournal(errInjected)()
	if err := f.apply(static, true); !errors.Is(err, errInjected) {
		t.Errorf("not encoded: %v", err)
	}
	if got := f.file("etc/hostname.vio0"); len(f.ran) != 0 || got != "inet autoconf\n" {
		t.Errorf("not encoded: ran %q, file %q", f.ran, got)
	}
}

// The kernel accepts an address another host holds and only flags it, so the
// flag is what fails the step.
func TestOpenBSDDuplicatedAddress(t *testing.T) {
	f := newNet(t)
	f.duplicated = netip.MustParseAddr("2001:db8::5")
	if err := f.apply(static, true); err == nil || !strings.Contains(err.Error(), "in use by another host") {
		t.Errorf("%v (ran %q)", err, f.ran)
	}
}

// An interface that autoconfigures IPv6 keeps its link-local address, and a
// family some other hostname.if autoconfigures gets no route from mygate.
func TestOpenBSDLeftToAutoconf(t *testing.T) {
	f := newNet(t)
	withLinkLocals(f, "vio0")
	if err := f.apply(slaac, true); err != nil {
		t.Fatal(err)
	}
	if !f.linkLocal("vio0") {
		t.Errorf("link-local gone: %q", f.ran)
	}
	f = newNet(t)
	f.put("etc/hostname.vio1", "inet6 autoconf\n")
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.ran, func(s string) bool { return strings.HasPrefix(s, "route ::/0") }) {
		t.Errorf("an inet6 default route despite autoconf: %q", f.ran)
	}
}

// An attempt that stops half way is followed by one that fails: what is put
// back is the original, not what the first attempt left.
func TestOpenBSDCrashThenFailure(t *testing.T) {
	for k := 1; ; k++ {
		crashed := false
		for k2 := 1; ; k2++ {
			f := newNet(t)
			before := f.running()
			f.failAt, f.crash = k, true
			func() {
				defer func() { crashed = recover() != nil }()
				_ = f.apply(static, true)
			}()
			if !crashed {
				break
			}
			f.failAt, f.crash = f.op+k2, false
			err := f.apply(static, true)
			if f.op < f.failAt {
				break
			}
			if err != nil && f.file("state/i1/network.journal") == "<none>" &&
				f.file("etc/hostname.vio0") != wantStatic {
				f.checkOriginal(fmt.Sprintf("crash at %d, then failure at %d", k, k2), before)
			}
		}
		if !crashed {
			break
		}
	}
}

// Every question to the kernel and every file access fails in turn, on the way
// forward and on the way back: the failure is never taken for an answer.
func TestOpenBSDReadFaults(t *testing.T) {
	scenarios := map[string]struct {
		net func(t *testing.T) *fakeNet
		doc string
	}{
		"static":          {newNet, static},
		"from slaac":      {slaacNet, static},
		"to slaac":        {newNet, slaac},
		"new vlan":        {func(t *testing.T) *fakeNet { f := newNet(t); f.remove("vlan9"); return f }, vlan},
		"other vlan":      {func(t *testing.T) *fakeNet { return vlanNet(t, "vio0", 8) }, vlan},
		"parentless vlan": {func(t *testing.T) *fakeNet { return vlanNet(t, "", 0) }, vlan},
	}
	triggers := map[string]func(f *fakeNet){
		"none":  func(*fakeNet) {},
		"deaf":  func(f *fakeNet) { f.deaf = 1 },
		"stuck": func(f *fakeNet) { f.stuck = true },
	}
	for name, s := range scenarios {
		for trigger, arm := range triggers {
			for k := 1; ; k++ {
				f := s.net(t)
				arm(f)
				f.failRead = k
				err := f.apply(s.doc, true)
				if f.reads < k {
					break
				}
				if !errors.Is(err, errRead) {
					t.Errorf("%s, %s, read %d: err %v (ran %q)", name, trigger, k, err, f.ran)
				}
			}
		}
	}
}

func TestOpenBSDFromSLAAC(t *testing.T) {
	f := slaacNet(t)
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
	n := f.nic("vio0")
	if n.auto6 || slices.Contains(n.addrs, slaacAddr) || !slices.Contains(n.addrs, manualAddr) {
		t.Errorf("running:\n%s\nran %q", f.running(), f.ran)
	}
}

// A failure after SLAAC was turned off turns it on again and keeps what was
// put there by hand.
func TestOpenBSDFromSLAACRollback(t *testing.T) {
	f := slaacNet(t)
	f.deaf = 1
	if err := f.apply(static, true); err == nil {
		t.Fatal("applied")
	}
	n := f.nic("vio0")
	if !n.auto4 || !n.auto6 || !slices.Contains(n.addrs, manualAddr) {
		t.Errorf("running:\n%s\nran %q", f.running(), f.ran)
	}
}

// slaacd can remove an address between the listing and the question about it.
func TestOpenBSDVanishingAddress(t *testing.T) {
	f := slaacNet(t)
	f.vanish = slaacAddr.Addr()
	if err := f.apply(static, true); err != nil {
		t.Fatal(err)
	}
}

func TestOpenBSDToSLAAC(t *testing.T) {
	f := newNet(t)
	if err := f.apply(slaac, true); err != nil {
		t.Fatal(err)
	}
	if n := f.nic("vio0"); !n.auto4 || !n.auto6 || n.mtu != 1450 {
		t.Errorf("running:\n%s\nran %q", f.running(), f.ran)
	}
}

// The restored file keeps its owner.
func TestOpenBSDRestoresOwner(t *testing.T) {
	f := newNet(t)
	f.deaf = 1
	if err := f.apply(static, true); err == nil {
		t.Fatal("applied")
	}
	if len(f.chowned) == 0 || slices.ContainsFunc(f.chowned, func(c [2]int) bool { return c[0] < 0 || c[1] < 0 }) {
		t.Errorf("chown %v", f.chowned)
	}
}

func TestOpenBSDOtherVLAN(t *testing.T) {
	for name, f := range map[string]*fakeNet{"other": vlanNet(t, "vio0", 8), "parentless": vlanNet(t, "", 0)} {
		if err := f.apply(vlan, true); err != nil {
			t.Fatal(name, err)
		}
		if v := f.nic("vlan7"); v.parent != "vio1" || v.tag != 7 {
			t.Errorf("%s: %q", name, f.ran)
		}
		destroyed := slices.ContainsFunc(f.ran, func(s string) bool { return strings.HasPrefix(s, "destroy") })
		if destroyed != (name == "other") {
			t.Errorf("%s: ran %q", name, f.ran)
		}
	}
}
