package agent

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/netdata"
	"github.com/cloud-boot/guest-init/internal/platform"
)

// networkAware tags the markers written while the network step existed.
const networkAware = "network-aware"

// setUpWithoutNetwork reports that a marker of the instance was written by a
// guest-init without the network step, or with it off: an upgrade must not
// renumber a running server. The tag is in the marker itself, so no separate
// write can fail and make an earlier failure of the step look like that.
func (a *Agent) setUpWithoutNetwork(id string) bool {
	for _, action := range []string{"hostname", "hostkeys", "authkeys"} {
		b, err := a.Root.ReadFile(path.Join(a.state(), id, action), 256)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !strings.Contains(string(b), networkAware) {
			return true
		}
	}
	return false
}

// networkStep applies network_data.json once per instance. Its failure does not
// stop the steps after it.
func (a *Agent) networkStep(ctx context.Context, d *datasource.Data, step func(string, bool, func() error) bool) {
	if a.NetworkOff {
		return
	}
	step("network", false, func() error { return a.network(ctx, d) })
}

func (a *Agent) network(ctx context.Context, d *datasource.Data) error {
	id := d.InstanceID()
	if a.setUpWithoutNetwork(id) {
		a.logf("network: instance %s was set up before this version, leaving its network alone", id)
		return nil
	}
	// Nor must one that could not be read.
	if d.NetworkErr != nil && a.Platform.Network == nil {
		a.logf("network: %v; static networking is not supported on %s", d.NetworkErr, a.Platform.Name)
		return nil
	}
	if d.NetworkErr != nil {
		return d.NetworkErr
	}
	if d.NetworkData == nil {
		return nil
	}
	c, err := netdata.Parse(d.NetworkData)
	// A document that could never be applied here must not fail every boot.
	if err != nil && a.Platform.Network == nil {
		a.logf("network: %v; static networking is not supported on %s", err, a.Platform.Name)
		return nil
	}
	if err != nil || c == nil {
		return err
	}
	rest := ""
	if len(c.DNS) == 0 {
		rest = "; no DNS server remains"
	}
	for _, s := range c.DroppedDNS {
		a.logf("network: warning: DNS server %q is an IPv6 link-local address, which needs an interface: not used%s", s, rest)
	}
	if c.MoreDroppedDNS {
		a.logf("network: warning: more than %d IPv6 link-local DNS servers: the others are not used either", netdata.MaxDNS)
	}
	ops := a.Platform.Network
	if ops == nil {
		if c.HasStatic() {
			a.logf("network: static networking is not supported on %s", a.Platform.Name)
		}
		return nil
	}
	h := platform.Host{Root: a.Root, Run: a.run, Live: a.Live, Logf: a.logf}
	return ops.Apply(ctx, h, c, a.state()+"/"+id)
}
