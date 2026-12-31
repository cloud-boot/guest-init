package platform

// Static networking on OpenBSD.
//
// netstart(8) passes every line of hostname.if(5) through eval, so nothing is
// written that was not re-printed from a typed value: netip addresses, ints, a
// parsed MAC and a kernel interface name matching ifName.
//
// No build constraint, so the tests run everywhere.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cloud-boot/guest-init/internal/netdata"
	"github.com/go-openbsd/kernel/ifnet"
)

const (
	mygateFile    = "/etc/mygate"
	resolvFile    = "/etc/resolv.conf"
	resolvdMarker = "# resolvd: "
)

var ifName = regexp.MustCompile(`^[a-z]+[0-9]+$`)

// ErrDeferred is returned by Apply when the machine has its addresses but part
// of the document could not be applied: the step did not fail and is not done.
var ErrDeferred = errors.New("network: applied at a later boot")

// NetworkOps is how a system's network is configured.
type NetworkOps struct {
	// Open reaches the running system's kernel.
	Open func() (Kernel, error)
	// LeaseWait bounds the wait for a lease to be withdrawn; Settle is how
	// long the result is watched.
	LeaseWait, Settle time.Duration
}

// OpenBSDNetwork configures an OpenBSD system through hostname.if(5),
// mygate(5) and resolv.conf(5), and the running kernel to match.
func OpenBSDNetwork() *NetworkOps {
	return &NetworkOps{
		Open: func() (Kernel, error) {
			c, err := ifnet.Open()
			if err != nil {
				return nil, err
			}
			return openbsdKernel{c}, nil
		},
		LeaseWait: leaseWait,
		Settle:    settle,
	}
}

// iface is the desired state of one interface.
type iface struct {
	name   string
	lines  []string // hostname.if
	static []netip.Prefix
	routes []route // default routes aside
	auto4  bool
	auto6  bool
	mtu    int // 0: leave as it is
	// For a VLAN only.
	vlan   bool
	vlanID int
	parent string
	mac    net.HardwareAddr
	// bare is a VLAN parent with no network of its own.
	bare bool
}

type route struct {
	dst netip.Prefix
	gw  netip.Addr
}

type gateway struct {
	addr netip.Addr
	dev  string
}

func (g gateway) String() string {
	if g.addr.Is6() && g.addr.IsLinkLocalUnicast() {
		return g.addr.String() + "%" + g.dev
	}
	return g.addr.String()
}

type netPlan struct {
	ifaces []*iface // parents before VLANs
	gw     [2]*gateway
	dns    []netip.Addr
}

func family(a netip.Addr) int {
	if a.Is6() {
		return 1
	}
	return 0
}

func dotted(bits int) string {
	return net.IP(net.CIDRMask(bits, 32)).String()
}

// render turns the validated document into files' content. names holds the
// kernel name of each link of c.
func render(c *netdata.Config, names []string, logf func(string, ...any)) *netPlan {
	p := &netPlan{dns: c.DNS}
	for i, l := range c.Links {
		f := &iface{name: names[i], mtu: l.MTU, vlan: l.VLANID != 0, bare: len(l.Networks) == 0}
		p.ifaces = append(p.ifaces, f)
		add := func(format string, args ...any) { f.lines = append(f.lines, fmt.Sprintf(format, args...)) }
		if f.vlan {
			f.vlanID, f.parent, f.mac = l.VLANID, names[l.Parent], l.MAC
			add("vnetid %d parent %s", l.VLANID, names[l.Parent])
			if parent := c.Links[l.Parent].MAC; parent.String() != l.MAC.String() {
				add("lladdr %s", l.MAC)
			}
		}
		if l.MTU != 0 {
			add("mtu %d", l.MTU)
		}
		var static [2][]netip.Prefix
		var routes []string
		for _, n := range l.Networks {
			switch n.Mode {
			case netdata.DHCP4:
				f.auto4 = true
			case netdata.DHCPv6:
				logf("network: %s: OpenBSD has no DHCPv6 client, the DHCPv6 address is not obtained; using SLAAC", f.name)
				f.auto6 = true
			case netdata.SLAAC:
				f.auto6 = true
			case netdata.Static:
				a := family(n.Address.Addr())
				static[a] = append(static[a], n.Address)
				for _, r := range n.Routes {
					g := gateway{r.Gw, f.name}
					if r.Dst.Bits() == 0 {
						switch {
						case p.gw[a] == nil:
							p.gw[a] = &g
						case *p.gw[a] != g:
							logf("network: %s: further default route via %s ignored, mygate takes one per family", f.name, g)
						}
						continue
					}
					line := fmt.Sprintf("!route -qn add -%s %s %s", [2]string{"inet", "inet6"}[a], r.Dst, g)
					if !slices.Contains(routes, line) {
						routes = append(routes, line)
						f.routes = append(f.routes, route{r.Dst, r.Gw})
					}
				}
			}
		}
		if f.auto4 {
			add("inet autoconf")
		}
		alias := ""
		for _, a := range static[0] {
			add("inet %s%s %s", alias, a.Addr(), dotted(a.Bits()))
			alias = "alias "
		}
		if f.auto6 {
			add("inet6 autoconf")
		}
		alias = ""
		for _, a := range static[1] {
			add("inet6 %s%s %d", alias, a.Addr(), a.Bits())
			alias = "alias "
		}
		f.static = append(static[0], static[1]...)
		f.lines = append(f.lines, routes...)
		// An interface with no address line is not brought up by anything.
		if !f.auto4 && !f.auto6 && len(f.static) == 0 || f.vlan {
			add("up")
		}
	}
	return p
}

// effective are the lines of a hostname.if file that do something.
func effective(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.Join(strings.Fields(l), " ")
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
			continue
		case l == "dhcp":
			l = "inet autoconf"
		}
		out = append(out, l)
	}
	return out
}

// satisfied reports whether the current file already gives the desired state.
// An interface wanting nothing fixed keeps further autoconf lines, so that a
// stock DHCP image is not disturbed.
func satisfied(current []byte, f *iface) bool {
	have := effective(current)
	if slices.Equal(have, f.lines) {
		return true
	}
	if len(f.static) > 0 || f.vlan {
		return false
	}
	for _, l := range f.lines {
		if !slices.Contains(have, l) {
			return false
		}
	}
	for _, l := range have {
		if !slices.Contains(f.lines, l) && l != "inet autoconf" && l != "inet6 autoconf" && l != "up" {
			return false
		}
	}
	return true
}

type change struct {
	Path string
	data []byte
	perm fs.FileMode
}

// journal records, before the first change, what is being replaced.
type journal struct {
	Files  []journalFile
	Ifaces []string
	Live   *liveState `json:",omitempty"`
}

// marshalJournal is a variable so that a test can reach the refusal to go on
// without a journal: a journal's own types always encode.
var marshalJournal = json.Marshal

type journalFile struct {
	Path    string
	Existed bool
	// The file's before the first change, for the rollback.
	Mode     fs.FileMode
	UID, GID int
}

func readOptional(f Files, p string) ([]byte, bool, error) {
	b, err := f.ReadFile(p, maxEtc)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

// durable replaces p so that a crash leaves the old or the new content. The
// sibling's name is hidden from netstart's hostname.* glob.
func durable(f Files, p string, data []byte, perm fs.FileMode) error {
	return durableOwned(f, p, data, perm, -1, -1)
}

// durableOwned is durable for a file of uid and gid, -1 keeping ours.
func durableOwned(f Files, p string, data []byte, perm fs.FileMode, uid, gid int) error {
	tmp := path.Join(path.Dir(p), ".guest-init."+path.Base(p))
	if err := f.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if uid >= 0 || gid >= 0 {
		if err := f.Chown(tmp, uid, gid); err != nil {
			return errors.Join(err, f.Remove(tmp))
		}
	}
	return f.Replace(tmp, p)
}

// narrowed is perm without what the file at p does not already grant: a write
// never opens a file to more readers.
func narrowed(f Files, p string, perm fs.FileMode) (fs.FileMode, error) {
	fi, err := f.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return perm, nil
	}
	if err != nil {
		return 0, err
	}
	return perm & fi.Mode().Perm(), nil
}

// names maps each link of c to exactly one kernel interface.
func names(k Kernel, c *netdata.Config) ([]string, error) {
	ifs, err := k.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("listing the interfaces: %w", err)
	}
	out := make([]string, len(c.Links))
	for i, l := range c.Links {
		if l.VLANID != 0 {
			out[i] = fmt.Sprintf("vlan%d", l.VLANID)
			continue
		}
		var found []string
		for _, n := range ifs {
			// Software interfaces often carry the MAC of the hardware.
			if ifName.MatchString(n.Name) && !n.Pseudo() && n.MAC.String() == l.MAC.String() {
				found = append(found, n.Name)
			}
		}
		if len(found) != 1 {
			return nil, fmt.Errorf("link %q: MAC %s matches %d physical interfaces %q, want one", l.ID, l.MAC, len(found), found)
		}
		out[i] = found[0]
	}
	return out, nil
}

// mygate replaces the lines of the families the plan has a gateway for.
func mygate(current []byte, gw [2]*gateway) ([]byte, bool) {
	var keep, had []string
	same := true
	for _, l := range strings.Split(strings.TrimRight(string(current), "\n"), "\n") {
		if l == "" {
			continue
		}
		t := strings.TrimSpace(l)
		if a, err := netip.ParseAddr(t); err == nil && gw[family(a)] != nil {
			had = append(had, t)
			continue
		}
		keep = append(keep, l)
	}
	var lines, want []string
	for _, g := range gw {
		if g != nil {
			lines = append(lines, g.String())
			want = append(want, g.String())
		}
	}
	same = slices.Equal(had, want)
	lines = append(lines, keep...)
	return []byte(strings.Join(lines, "\n") + "\n"), !same
}

// resolvConf replaces the administrator's nameserver lines, keeping everything
// else, resolvd's own lines included.
func resolvConf(current []byte, dns []netip.Addr) ([]byte, bool) {
	var lines, had, want, keep []string
	for _, a := range dns {
		want = append(want, a.String())
		lines = append(lines, "nameserver "+a.String())
	}
	for _, l := range strings.Split(strings.TrimRight(string(current), "\n"), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "nameserver" && !strings.Contains(l, resolvdMarker) {
			had = append(had, f[1])
			continue
		}
		if l != "" {
			keep = append(keep, l)
		}
	}
	lines = append(lines, keep...)
	return []byte(strings.Join(lines, "\n") + "\n"), !slices.Equal(had, want)
}

// changes lists the files that must be written, and the interfaces to start.
func changes(h Host, p *netPlan) ([]change, []*iface, error) {
	var files []change
	var start []*iface
	for _, f := range p.ifaces {
		file := "/etc/hostname." + f.name
		current, exists, err := readOptional(h.Root, file)
		if err != nil {
			return nil, nil, err
		}
		// A VLAN's parent that is already configured is left as it is.
		if f.bare && exists || exists && satisfied(current, f) {
			continue
		}
		files = append(files, change{file, []byte(strings.Join(f.lines, "\n") + "\n"), 0o640})
		start = append(start, f)
	}
	if p.gw[0] != nil || p.gw[1] != nil {
		current, _, err := readOptional(h.Root, mygateFile)
		if err != nil {
			return nil, nil, err
		}
		if data, changed := mygate(current, p.gw); changed {
			files = append(files, change{mygateFile, data, 0o644})
		}
	}
	if len(p.dns) > 0 {
		current, _, err := readOptional(h.Root, resolvFile)
		if err != nil {
			return nil, nil, err
		}
		if data, changed := resolvConf(current, p.dns); changed {
			files = append(files, change{resolvFile, data, 0o644})
		}
	}
	return files, start, nil
}

// deferred logs what of a DHCP and SLAAC document is left unapplied for why.
// Only typed values are printed, and the parser bounds their number.
func deferred(h Host, c *netdata.Config, why error) error {
	var left []string
	for _, l := range c.Links {
		if l.MTU != 0 {
			left = append(left, fmt.Sprintf("MTU %d on interface %q", l.MTU, l.MAC.String()))
		}
	}
	for _, a := range c.DNS {
		left = append(left, fmt.Sprintf("DNS server %q", a.String()))
	}
	if len(left) == 0 {
		h.Logf("network: DHCP and SLAAC only, nothing to do; %v", why)
		return nil
	}
	h.Logf("network: warning: not applied, tried again at the next boot: %s; %v", strings.Join(left, ", "), why)
	return ErrDeferred
}

// Apply brings the system to the document c. Nothing is written unless the
// whole document resolves. state is the instance's directory, which gets the
// backups and the journal. Without h.Live only the files are written.
func (o *NetworkOps) Apply(ctx context.Context, h Host, c *netdata.Config, state string) error {
	// Open refuses a system it does not know, such as an OpenBSD release whose
	// kernel structures were never checked. Nothing has been touched yet.
	k, err := o.Open()
	// Without static addresses or VLANs the machine is reachable by DHCP and
	// SLAAC alone: an unknown release is then no failure.
	if errors.Is(err, ifnet.ErrRelease) && !c.HasStatic() && !c.HasVLAN() {
		return deferred(h, c, err)
	}
	if err != nil {
		return fmt.Errorf("leaving the network configuration as it is: %w", err)
	}
	linkNames, err := names(k, c)
	if err != nil {
		return err
	}
	for i, l := range c.Links {
		if len(l.Networks) == 0 {
			continue
		}
		file := "/etc/hostname." + l.MAC.String()
		if _, err := h.Root.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%s exists and overrides hostname.%s: not touching it", file, linkNames[i])
		}
	}
	p := render(c, linkNames, h.Logf)
	files, start, err := changes(h, p)
	if err != nil {
		return err
	}

	journalPath := path.Join(state, "network.journal")
	var j journal
	raw, pending, err := readOptional(h.Root, journalPath)
	if err != nil {
		return err
	}
	if pending {
		if err := json.Unmarshal(raw, &j); err != nil {
			return fmt.Errorf("%s: %w", journalPath, err)
		}
		h.Logf("network: an earlier attempt did not finish, applying again")
		for _, f := range p.ifaces {
			if slices.Contains(j.Ifaces, f.name) && !slices.Contains(start, f) {
				start = append(start, f)
			}
		}
		// Keep parents before VLANs.
		slices.SortStableFunc(start, func(a, b *iface) int { return slices.Index(p.ifaces, a) - slices.Index(p.ifaces, b) })
	}
	if len(files) == 0 && !pending {
		h.Logf("network: already configured as described")
		return nil
	}

	for _, ch := range files {
		if slices.ContainsFunc(j.Files, func(f journalFile) bool { return f.Path == ch.Path }) {
			continue
		}
		old, exists, err := readOptional(h.Root, ch.Path)
		if err != nil {
			return err
		}
		// Not in the journal, so not replaced yet: what is there is the
		// original. A backup left by an attempt that rolled back is stale.
		entry := journalFile{Path: ch.Path, Existed: exists}
		if exists {
			fi, err := h.Root.Lstat(ch.Path)
			if err != nil {
				return err
			}
			entry.Mode = fi.Mode().Perm()
			entry.UID, entry.GID = fileIDs(fi)
			if err := durable(h.Root, backupPath(state, ch.Path), old, 0o600); err != nil {
				return err
			}
		}
		j.Files = append(j.Files, entry)
	}
	for _, f := range start {
		if !slices.Contains(j.Ifaces, f.name) {
			j.Ifaces = append(j.Ifaces, f.name)
		}
	}
	// The kernel is touched for interfaces and default routes, not for DNS.
	live := h.Live && (len(start) > 0 || slices.ContainsFunc(j.Files, func(f journalFile) bool { return f.Path == mygateFile }))
	if live {
		var touched []*iface
		for _, f := range p.ifaces {
			if f.bare || slices.Contains(start, f) {
				touched = append(touched, f)
			}
		}
		first := j.Live == nil
		if first {
			j.Live = &liveState{}
		}
		if err := j.Live.record(h, k, touched, first); err != nil {
			return fmt.Errorf("recording the running configuration: %w", err)
		}
	}
	raw, err = marshalJournal(j)
	if err != nil {
		return err
	}
	if err := durable(h.Root, journalPath, raw, 0o600); err != nil {
		return err
	}

	err = func() error {
		for _, ch := range files {
			perm, err := narrowed(h.Root, ch.Path, ch.perm)
			if err != nil {
				return err
			}
			if err := durable(h.Root, ch.Path, ch.data, perm); err != nil {
				return err
			}
			h.Logf("network: wrote %s", ch.Path)
		}
		if !live {
			return nil
		}
		return o.apply(ctx, h, k, p, start, j.Live)
	}()
	if err != nil {
		rerr := restoreFiles(h, state, j)
		if live {
			rerr = errors.Join(rerr, revert(h, k, p, j.Live))
			left, lerr := remaining(h, k, p, j.Live)
			if len(left) > 0 {
				lerr = errors.Join(lerr, fmt.Errorf("the running system still differs: %s", strings.Join(left, "; ")))
			}
			rerr = errors.Join(rerr, lerr)
		}
		if rerr != nil {
			return errors.Join(err, fmt.Errorf("restoring the previous network: %w", rerr))
		}
		if rerr := h.Root.Remove(journalPath); rerr != nil {
			return errors.Join(err, rerr)
		}
		if live {
			return fmt.Errorf("%w (previous configuration restored; leases and IPv6 duplicate detection not awaited)", err)
		}
		return fmt.Errorf("%w (previous configuration restored)", err)
	}
	return h.Root.Remove(journalPath)
}

func backupPath(state, file string) string {
	return path.Join(state, "network.backup", path.Base(file))
}

// restoreFiles puts the replaced files back.
func restoreFiles(h Host, state string, j journal) error {
	var errs []error
	for _, f := range j.Files {
		if !f.Existed {
			if err := h.Root.Remove(f.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		old, err := h.Root.ReadFile(backupPath(state, f.Path), maxEtc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, durableOwned(h.Root, f.Path, old, f.Mode, f.UID, f.GID))
	}
	return errors.Join(errs...)
}
