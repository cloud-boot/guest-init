package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/netdata"
	"github.com/cloud-boot/guest-init/internal/platform"
	"github.com/go-openbsd/kernel/ifnet"
)

const netDoc = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],
"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0"}]}`

// netKernel has one interface; these runs are not live, so nothing else of
// the kernel is used.
type netKernel struct{ platform.Kernel }

func (netKernel) Interfaces() ([]ifnet.Interface, error) {
	mac := net.HardwareAddr{0xfa, 0x16, 0x3e, 0, 0, 1}
	return []ifnet.Interface{ifnet.NewInterface(1, "vio0", mac, ifnet.FlagUp, 0)}, nil
}

func netSetup(t *testing.T) *env {
	t.Helper()
	// The network step runs on OpenBSD, and looks for hostname.<lladdr>:
	// Windows cannot name a file with colons.
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot name /etc/hostname.<lladdr>")
	}
	e := setup(t)
	e.a.Platform.Network = &platform.NetworkOps{
		Open: func() (platform.Kernel, error) { return netKernel{}, nil },
	}
	return e
}

func netData(id, doc string) *datasource.Data {
	d := data(id, "")
	d.NetworkData = []byte(doc)
	return d
}

func (e *env) hostnameIf() bool {
	_, err := os.Stat(filepath.Join(e.dir, "etc/hostname.vio0"))
	return err == nil
}

func TestNetworkOncePerInstance(t *testing.T) {
	e := netSetup(t)
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil {
		t.Fatal(err)
	}
	if !e.hostnameIf() {
		t.Fatal("not written")
	}
	os.Remove(filepath.Join(e.dir, "etc/hostname.vio0"))
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || e.hostnameIf() {
		t.Errorf("applied twice: %v", err)
	}
	if err := e.a.Apply(context.Background(), netData("id-2", netDoc)); err != nil || !e.hostnameIf() {
		t.Errorf("new instance: %v", err)
	}
}

// A link-local resolver is warned about and left out; the rest is applied.
func TestNetworkLinkLocalDNS(t *testing.T) {
	const doc = `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"fa:16:3e:00:00:01"}],
"networks":[{"type":"ipv4","link":"a","ip_address":"10.0.0.5","netmask":"255.255.255.0"}],
"services":[{"type":"dns","address":"fe80::53"}%s]}`
	for name, c := range map[string]struct {
		more    string
		remains bool
	}{"only one": {"", false}, "with another": {`,{"type":"dns","address":"10.0.0.53"}`, true}} {
		e := netSetup(t)
		if err := e.a.Apply(context.Background(), netData("id-1", fmt.Sprintf(doc, c.more))); err != nil || !e.hostnameIf() {
			t.Fatalf("%s: not applied: %v", name, err)
		}
		out := e.out.String()
		if strings.Count(out, `network: warning: DNS server "fe80::53"`) != 1 || strings.Contains(out, "no DNS server remains") == c.remains {
			t.Errorf("%s: log %q", name, out)
		}
		resolv, err := os.ReadFile(filepath.Join(e.dir, "etc/resolv.conf"))
		if strings.Contains(string(resolv), "fe80") || strings.Contains(string(resolv), "10.0.0.53") != c.remains || (err != nil && c.remains) {
			t.Errorf("%s: resolv.conf %q %v", name, resolv, err)
		}
	}
}

// Link-local resolvers over the parser's cap are not named one by one, but
// they are not left out in silence either.
func TestNetworkTooManyLinkLocalDNS(t *testing.T) {
	for _, n := range []int{netdata.MaxDNS, netdata.MaxDNS + 1} {
		var s []string
		for i := range n {
			s = append(s, fmt.Sprintf(`{"type":"dns","address":"fe80::%x"}`, i+1))
		}
		e := netSetup(t)
		doc := strings.TrimSuffix(netDoc, "}") + `,"services":[` + strings.Join(s, ",") + `]}`
		if err := e.a.Apply(context.Background(), netData("id-1", doc)); err != nil || !e.hostnameIf() {
			t.Fatalf("%d: not applied: %v", n, err)
		}
		want := 0
		if n > netdata.MaxDNS {
			want = 1
		}
		if got := strings.Count(e.out.String(), "network: warning: more than 16 IPv6 link-local DNS servers"); got != want {
			t.Errorf("%d: log %q", n, e.out)
		}
	}
}

// A document with nothing in it is a step done with nothing to do: no kernel is
// asked and no file written.
func TestNetworkNothingToDo(t *testing.T) {
	for _, doc := range []string{`{}`, `null`} {
		e := netSetup(t)
		e.a.Platform.Network = &platform.NetworkOps{
			Open: func() (platform.Kernel, error) {
				t.Errorf("%s: kernel opened", doc)
				return netKernel{}, nil
			},
		}
		err := func() (err error) {
			// Fail here, by name, if the nil configuration is ever used.
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic: %v", r)
				}
			}()
			return e.a.Apply(context.Background(), netData("id-1", doc))
		}()
		if err != nil || e.hostnameIf() || !e.a.done("id-1", "network") {
			t.Errorf("%s: err %v, done %v", doc, err, e.a.done("id-1", "network"))
		}
	}
}

// A server an older guest-init set up is not renumbered by an upgrade.
func TestNetworkUpgradeLeftAlone(t *testing.T) {
	e := netSetup(t)
	ops := e.a.Platform.Network
	e.a.NetworkOff = true
	for range 2 {
		if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || e.hostnameIf() {
			t.Fatal("--network off", err)
		}
	}
	e.a.NetworkOff = false
	e.a.Platform.Network = ops
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || e.hostnameIf() {
		t.Errorf("upgrade renumbered: %v", err)
	}
}

// A failure is reported, retried, and never stops the steps after it.
func TestNetworkFailureDoesNotStopTheRest(t *testing.T) {
	for name, d := range map[string]*datasource.Data{
		"fetch":   {Source: "test", Meta: datasource.Meta{UUID: "id-1", Hostname: "vm1"}, NetworkErr: errors.New("fetch failed")},
		"refused": netData("id-1", `{"links":{}}`),
	} {
		e := netSetup(t)
		if err := e.a.Apply(context.Background(), d); err == nil || !strings.Contains(err.Error(), "network") {
			t.Errorf("%s: %v", name, err)
		}
		if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "vm1\n" {
			t.Errorf("%s: hostname %q", name, got)
		}
		// Hostname is done now; the network step must still be retried, not
		// mistaken for an upgrade.
		if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || !e.hostnameIf() {
			t.Errorf("%s: retry: %v", name, err)
		}
	}
}

// A release the kernel package refuses: the error says so, nothing is written,
// the other steps run, and the network step stays to be done.
func TestNetworkUnsupportedRelease(t *testing.T) {
	e := netSetup(t)
	ops := e.a.Platform.Network
	e.a.Platform.Network = &platform.NetworkOps{
		Open: func() (platform.Kernel, error) { return nil, errors.New(`OpenBSD "8.1" is not supported`) },
	}
	err := e.a.Apply(context.Background(), netData("id-1", netDoc))
	if err == nil || !strings.Contains(err.Error(), `leaving the network configuration as it is: OpenBSD "8.1" is not supported`) || e.hostnameIf() {
		t.Errorf("err %v", err)
	}
	if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "vm1\n" {
		t.Errorf("hostname %q", got)
	}
	e.a.Platform.Network = ops
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || !e.hostnameIf() {
		t.Errorf("retry: %v", err)
	}
}

// An MTU that an unknown release cannot take is no failure: the other steps run
// once, and the network step is applied, once, at the first boot that can.
func TestNetworkDeferredUntilSupported(t *testing.T) {
	const doc = `{"links":[{"id":"a","type":"phy","mtu":1450,"ethernet_mac_address":"fa:16:3e:00:00:01"}],
"networks":[{"type":"ipv4_dhcp","link":"a"}]}`
	e := netSetup(t)
	ops := e.a.Platform.Network
	e.a.Platform.Network = &platform.NetworkOps{
		Open: func() (platform.Kernel, error) { return nil, ifnet.ErrRelease },
	}
	for boot := range 2 {
		e.out.Reset()
		if err := e.a.Apply(context.Background(), netData("id-1", doc)); err != nil || e.hostnameIf() {
			t.Fatalf("boot %d: %v", boot, err)
		}
		if e.a.done("id-1", "network") || !e.a.done("id-1", "hostname") {
			t.Fatalf("boot %d: markers", boot)
		}
		if got := strings.Count(e.out.String(), "network: warning:"); got != 1 {
			t.Errorf("boot %d: %d warnings in %q", boot, got, e.out)
		}
		if done := strings.Contains(e.out.String(), "hostname: already done"); done != (boot == 1) {
			t.Errorf("boot %d: hostname already done: %v", boot, done)
		}
	}
	e.a.Platform.Network = ops
	if err := e.a.Apply(context.Background(), netData("id-1", doc)); err != nil || !e.hostnameIf() || !e.a.done("id-1", "network") {
		t.Fatalf("supported: %v", err)
	}
	os.Remove(filepath.Join(e.dir, "etc/hostname.vio0"))
	if err := e.a.Apply(context.Background(), netData("id-1", doc)); err != nil || e.hostnameIf() {
		t.Errorf("applied twice: %v", err)
	}
}

// A record of the network step that cannot be written at the first boot, while
// the other markers can, does not make the instance look set up by an older
// version: the step is still retried.
func TestNetworkRetriedWhenItsRecordFails(t *testing.T) {
	e := netSetup(t)
	// Where an atomic write of state/id-1/network.started would go.
	block := filepath.Join(e.dir, e.a.state(), "id-1", ".network.started.guest-init.tmp", "x")
	if err := os.MkdirAll(block, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := netData("id-1", `{"links":{}}`)
	if err := e.a.Apply(context.Background(), bad); err == nil {
		t.Fatal("first boot: no error")
	}
	if !e.a.done("id-1", "hostname") {
		t.Fatal("hostname not marked")
	}
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || !e.hostnameIf() {
		t.Errorf("second boot: never applied: %v", err)
	}
}

// A document that cannot be used, refused by the parser or not read at all,
// fails the step only where it would be applied. Nothing here names a file
// Windows cannot, so this runs everywhere.
func TestNetworkUnusableDocumentByPlatform(t *testing.T) {
	const bond = `{"links":[{"id":"bond0","type":"bond","ethernet_mac_address":"fa:16:3e:00:00:01"}],"networks":[]}`
	unread := data("id-1", "")
	unread.NetworkErr = errors.New("fetch failed")
	for name, c := range map[string]struct {
		d    *datasource.Data
		want string
	}{
		"refused": {netData("id-1", bond), "bonds are not supported"},
		"unread":  {unread, "fetch failed"},
	} {
		e := setup(t)
		if err := e.a.Apply(context.Background(), c.d); err != nil || !e.a.done("id-1", "network") {
			t.Errorf("%s, no network support: err %v, done %v", name, err, e.a.done("id-1", "network"))
		}
		if !strings.Contains(e.out.String(), c.want+"; static networking is not supported on test") {
			t.Errorf("%s, no network support: log %q", name, e.out)
		}
		e = setup(t)
		e.a.Platform.Network = &platform.NetworkOps{
			Open: func() (platform.Kernel, error) {
				t.Errorf("%s: kernel opened", name)
				return netKernel{}, nil
			},
		}
		err := e.a.Apply(context.Background(), c.d)
		if err == nil || !strings.Contains(err.Error(), c.want) || e.a.done("id-1", "network") {
			t.Errorf("%s, network support: err %v, done %v", name, err, e.a.done("id-1", "network"))
		}
	}
}

func TestNetworkUnsupportedPlatform(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), netData("id-1", netDoc)); err != nil || e.hostnameIf() {
		t.Error(err)
	}
	if !strings.Contains(e.out.String(), "static networking is not supported on test") {
		t.Errorf("log %q", e.out)
	}
}
