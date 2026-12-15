// Package agent applies fetched instance data to the guest, once per instance.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloud-boot/guest-init/internal/cloudconfig"
	"github.com/cloud-boot/guest-init/internal/confine"
	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/guest-init/internal/platform"
)

// Markers for the host key block, as printed by cloud-init and parsed by
// `osvm hostkeys` (go-fleettools/fleettools cmd/osvm/hostkeys.go): between
// them only "<type> <base64> [comment]" lines of ssh-ed25519, ssh-rsa or
// ecdsa-sha2-nistp{256,384,521} are accepted, so fingerprints go OUTSIDE.
const (
	HostKeysBegin = "-----BEGIN SSH HOST KEY KEYS-----"
	HostKeysEnd   = "-----END SSH HOST KEY KEYS-----"
)

// Runner executes a program. Arguments are passed as an argv: nothing is ever
// interpolated into a shell command line by this agent.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// ExecRunner runs real programs, sending their output to Out.
type ExecRunner struct{ Out io.Writer }

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = r.Out, r.Out
	return c.Run()
}

// Agent applies instance data under Root.
type Agent struct {
	Root     *confine.Root
	Platform platform.Platform
	StateDir string // inside Root, default /var/lib/guest-init
	User     string // receives metadata public keys
	Runner   Runner
	Out      io.Writer // progress log
	Console  io.Writer // fingerprints and the host key block
	Live     bool      // Root is the running system: set hostname, restart sshd
	Timeout  time.Duration
}

func (a *Agent) state() string {
	if a.StateDir == "" {
		return "/var/lib/guest-init"
	}
	return a.StateDir
}

// geteuid is a seam: the ownership step only runs as root, and a test must be
// able to reach it (and its failure) without being root.
var geteuid = os.Geteuid

// rootAbs is a seam: Abs cannot fail on a path WriteFile just accepted, so the
// guard after it can only be exercised by injecting the failure.
var rootAbs = (*confine.Root).Abs

func (a *Agent) logf(f string, v ...any) { fmt.Fprintf(a.Out, "guest-init: "+f+"\n", v...) }

func (a *Agent) done(id, action string) bool {
	_, err := a.Root.Lstat(path.Join(a.state(), id, action))
	return err == nil
}

func (a *Agent) mark(id, action string) error {
	return a.Root.WriteFile(path.Join(a.state(), id, action), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Apply runs every action not yet done for this instance. A failing action
// does not stop the others and is not marked done, so it is retried on the
// next boot; the errors are joined.
func (a *Agent) Apply(ctx context.Context, d *datasource.Data) error {
	id := d.InstanceID()
	if !datasource.ValidInstanceID(id) {
		return fmt.Errorf("instance id %q is not safe", id)
	}
	var cc *cloudconfig.Config
	var script []byte
	var errs []error
	switch ud := d.UserData; {
	case len(strings.TrimSpace(string(ud))) == 0:
	case strings.HasPrefix(string(ud), "#!"):
		script = ud
	case cloudconfig.HasHeader(ud):
		var err error
		if cc, err = cloudconfig.Parse(ud); err != nil {
			errs = append(errs, err)
		}
	default:
		errs = append(errs, errors.New("user-data: unsupported format (want #! script or #cloud-config)"))
	}

	step := func(name string, fn func() error) {
		if a.done(id, name) {
			a.logf("%s: already done for instance %s", name, id)
			return
		}
		if err := fn(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			return
		}
		if err := a.mark(id, name); err != nil {
			errs = append(errs, fmt.Errorf("%s: marker: %w", name, err))
			return
		}
		a.logf("%s: done", name)
	}

	step("hostname", func() error { return a.hostname(d, cc) })
	step("hostkeys", func() error { return a.hostKeys(ctx) })
	step("authkeys", func() error { return a.authKeys(d, cc) })
	if cc != nil {
		step("cloud-config", func() error { return a.cloudConfig(ctx, cc) })
	}
	if script != nil {
		step("user-data-script", func() error { return a.runScript(ctx, id, script) })
	}
	return errors.Join(errs...)
}

func (a *Agent) hostname(d *datasource.Data, cc *cloudconfig.Config) error {
	name := d.Meta.Hostname
	if cc != nil && cc.Hostname != "" {
		name = cc.Hostname
	}
	if name == "" {
		return nil
	}
	if err := cloudconfig.ValidHostname(name); err != nil {
		return err
	}
	if err := a.Root.WriteFile(a.Platform.HostnameFile, []byte(name+"\n"), 0o644); err != nil {
		return err
	}
	if a.Live {
		return a.Platform.SetHostname(name)
	}
	return nil
}

// hostKeys deletes the host keys baked into the image, generates new ones with
// ssh-keygen -A, announces them on the console and restarts sshd.
func (a *Agent) hostKeys(ctx context.Context) error {
	es, err := a.Root.ReadDir("/etc/ssh")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range es {
		n := e.Name()
		if strings.HasPrefix(n, "ssh_host_") && (strings.HasSuffix(n, "_key") || strings.HasSuffix(n, "_key.pub")) {
			if err := a.Root.Remove("/etc/ssh/" + n); err != nil {
				return err
			}
		}
	}
	args := []string{"-A"}
	if !a.Live {
		args = append(args, "-f", a.Root.Dir())
	}
	if err := a.Runner.Run(ctx, "ssh-keygen", args...); err != nil {
		return fmt.Errorf("ssh-keygen: %w", err)
	}
	if err := a.announceHostKeys(); err != nil {
		return err
	}
	if a.Live {
		if err := a.Platform.RestartSSHD(ctx, a.Runner.Run); err != nil {
			return fmt.Errorf("restarting sshd: %w", err)
		}
	}
	return nil
}

var announceTypes = map[string]bool{
	"ssh-ed25519": true, "ssh-rsa": true,
	"ecdsa-sha2-nistp256": true, "ecdsa-sha2-nistp384": true, "ecdsa-sha2-nistp521": true,
}

func (a *Agent) announceHostKeys() error {
	es, err := a.Root.ReadDir("/etc/ssh")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range es {
		if n := e.Name(); strings.HasPrefix(n, "ssh_host_") && strings.HasSuffix(n, "_key.pub") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var lines, fps []string
	for _, n := range names {
		b, err := a.Root.ReadFile("/etc/ssh/"+n, 16384)
		if err != nil {
			return err
		}
		f := strings.Fields(strings.SplitN(string(b), "\n", 2)[0])
		if len(f) < 2 || !announceTypes[f[0]] {
			continue
		}
		blob, err := base64.StdEncoding.DecodeString(f[1])
		if err != nil {
			continue
		}
		sum := sha256.Sum256(blob)
		fps = append(fps, fmt.Sprintf("%s SHA256:%s", f[0], base64.RawStdEncoding.EncodeToString(sum[:])))
		lines = append(lines, strings.Join(f, " "))
	}
	if len(lines) == 0 {
		return errors.New("no host key public files after ssh-keygen -A")
	}
	w := a.Console
	if w == nil {
		w = io.Discard
	}
	fmt.Fprintln(w, "guest-init: SSH host key fingerprints:")
	for _, f := range fps {
		fmt.Fprintln(w, "guest-init:  "+f)
	}
	fmt.Fprintln(w, HostKeysBegin)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	fmt.Fprintln(w, HostKeysEnd)
	return nil
}

type account struct {
	name     string
	uid, gid int
	home     string
}

func (a *Agent) lookup(name string) (*account, error) {
	b, err := a.Root.ReadFile("/etc/passwd", 1<<20)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(l, ":")
		if len(f) < 7 || f[0] != name {
			continue
		}
		uid, e1 := strconv.Atoi(f[2])
		gid, e2 := strconv.Atoi(f[3])
		if e1 != nil || e2 != nil {
			return nil, fmt.Errorf("passwd entry of %q is malformed", name)
		}
		h, err := confine.Clean(f[5])
		if err != nil || h == "/" {
			return nil, fmt.Errorf("home directory %q of %q is not usable", f[5], name)
		}
		return &account{name, uid, gid, h}, nil
	}
	return nil, fmt.Errorf("user %q does not exist (guest-init does not create users)", name)
}

func (a *Agent) authKeys(d *datasource.Data, cc *cloudconfig.Config) error {
	want := map[string][]string{}
	var meta []string
	names := make([]string, 0, len(d.Meta.PublicKeys))
	for n := range d.Meta.PublicKeys {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		meta = append(meta, d.Meta.PublicKeys[n])
	}
	for _, k := range d.Meta.Keys {
		meta = append(meta, k.Data)
	}
	for _, k := range meta {
		k = strings.TrimSpace(k)
		if err := cloudconfig.ValidKey(k); err != nil {
			return fmt.Errorf("metadata key: %w", err)
		}
		want[a.User] = append(want[a.User], k)
	}
	if cc != nil {
		for _, u := range cc.Users {
			for _, k := range u.SSHAuthorizedKeys {
				want[u.Name] = append(want[u.Name], strings.TrimSpace(k))
			}
		}
	}
	users := make([]string, 0, len(want))
	for u := range want {
		users = append(users, u)
	}
	sort.Strings(users)
	for _, u := range users {
		if err := a.installKeys(u, want[u]); err != nil {
			return fmt.Errorf("user %s: %w", u, err)
		}
	}
	return nil
}

func (a *Agent) installKeys(user string, keys []string) error {
	acc, err := a.lookup(user)
	if err != nil {
		return err
	}
	dir := path.Join(acc.home, ".ssh")
	file := path.Join(dir, "authorized_keys")
	if err := a.Root.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var have []byte
	if b, err := a.Root.ReadFile(file, 1<<20); err == nil {
		have = b
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	seen := map[string]bool{}
	for _, l := range strings.Split(string(have), "\n") {
		seen[strings.TrimSpace(l)] = true
	}
	out := string(have)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	for _, k := range keys {
		if !seen[k] {
			out += k + "\n"
			seen[k] = true
		}
	}
	if err := a.Root.WriteFile(file, []byte(out), 0o600); err != nil {
		return err
	}
	if geteuid() == 0 {
		for _, p := range []string{dir, file} {
			if err := a.Root.Chown(p, acc.uid, acc.gid); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Agent) cloudConfig(ctx context.Context, cc *cloudconfig.Config) error {
	for _, w := range cc.WriteFiles {
		if err := a.Root.WriteFile(w.Path, w.Data, fs.FileMode(w.Perm)); err != nil {
			return fmt.Errorf("write_files %s: %w", w.Path, err)
		}
	}
	for i, c := range cc.RunCmd {
		var err error
		if c.Shell != "" {
			err = a.run(ctx, "/bin/sh", "-c", c.Shell)
		} else {
			err = a.run(ctx, c.Argv[0], c.Argv[1:]...)
		}
		if err != nil {
			return fmt.Errorf("runcmd[%d]: %w", i, err)
		}
	}
	return nil
}

func (a *Agent) runScript(ctx context.Context, id string, script []byte) error {
	p := path.Join(a.state(), id, "user-data.sh")
	if err := a.Root.WriteFile(p, script, 0o700); err != nil {
		return err
	}
	abs, err := rootAbs(a.Root, p)
	if err != nil {
		return err
	}
	return a.run(ctx, abs)
}

func (a *Agent) run(ctx context.Context, name string, args ...string) error {
	if a.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.Timeout)
		defer cancel()
	}
	return a.Runner.Run(ctx, name, args...)
}
