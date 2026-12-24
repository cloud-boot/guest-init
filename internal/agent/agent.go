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
	"syscall"
	"time"

	"github.com/cloud-boot/guest-init/internal/config"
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

// ExecRunner runs real programs, sending their output to Out. Every line a
// child prints is prefixed with "guest-init: [<program>] ", so that no child
// can print a line that begins with the host key block markers on a console
// shared with the agent (a script could otherwise forge the block).
//
// The child gets a file, not a pipe, for stdout and stderr: no pipe and no copy
// goroutine exist, so Run returns as soon as the program itself exits, and a
// background process it started (`rcctl start x`, `nohup d &`) keeps a valid
// descriptor: it is never given a SIGPIPE, and what it writes later goes on
// landing in the log file. After the program exits, the bytes it wrote during
// the run are read back from the file and printed on Out.
type ExecRunner struct {
	Out io.Writer
	// LogDir holds one append-only <program>.log (mode 0600) per program. It
	// is required: when it is empty Run returns an error and runs nothing.
	LogDir string
}

// maxEcho caps what is read back from the log after a run.
const maxEcho = 1 << 20

// logFile opens the file the child writes to.
func (r ExecRunner) logFile(name string) (*os.File, error) {
	if r.LogDir == "" {
		return nil, errors.New("no log directory set")
	}
	// Returned here because the open below would only say "no such file", which
	// hides the cause (a read-only or full file system, a permission).
	if err := os.MkdirAll(r.LogDir, 0o700); err != nil {
		return nil, err
	}
	// A directory this call just made is 0700 and ours; an existing one is judged.
	if err := vetLogDir(r.LogDir); err != nil {
		return nil, err
	}
	return openLog(path.Join(r.LogDir, path.Base(name)+".log"))
}

// maxLogSize is the size above which a program's log is rotated: the file is
// renamed to <program>.log.0, replacing the previous one, before the next run
// opens a fresh file. So a program's logs take at most about twice this, plus
// what a single run writes.
const maxLogSize = 4 << 20

// openLog opens p for append, creating it with mode 0600. It refuses a symbolic
// link and anything that is not a regular file, and forces the mode of a file
// that already existed (which may be looser, or owned by a previous setup).
func openLog(p string) (*os.File, error) {
	// A first look, for a clear error and for the rotation. On unix the refusal
	// does not rest on it: the open below does not follow a link and the
	// descriptor is judged after the open, so a swap in between cannot help. On
	// Windows it does: there is no O_NOFOLLOW, a link swapped in between this
	// look and the open is followed, and the handle then describes its target.
	if fi, err := os.Lstat(p); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file (%s): refused", p, fi.Mode().Type())
		}
		if fi.Size() > maxLogSize {
			if err := os.Rename(p, p+".0"); err != nil {
				return nil, fmt.Errorf("rotate %s: %w", p, err)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_APPEND|os.O_CREATE|noFollow, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s (a symbolic link is refused): %w", p, err)
	}
	if err := vetFile(f, p); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// vetFile is vetLog; a variable so a test can make the check fail after an
// open that succeeded, which a real file system only does in a race.
var vetFile = vetLog

// vetLog judges the open descriptor f, which was opened as p: a regular file,
// and mode 0600. By descriptor, never by name: a name can be swapped for a link
// meanwhile.
func vetLog(f *os.File, p string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (%s): refused", p, fi.Mode().Type())
	}
	if err := vetPlatform(f, fi, p); err != nil {
		return err
	}
	return f.Chmod(0o600)
}

// vetLogDir refuses a log directory that is a link or not a directory, and on
// unix one that is not owned by the effective user or is writable by others. It
// does not repair someone else's directory.
func vetLogDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("log directory %s is not a directory (%s): refused", dir, fi.Mode().Type())
	}
	return vetDirOwner(fi, dir)
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	return r.capture(name, func(f *os.File) error {
		c := exec.CommandContext(ctx, name, args...)
		c.Stdout, c.Stderr = f, f
		return c.Run()
	})
}

// Capture runs fn with the log of name as its output and echoes on Out what fn
// wrote, as Run does for a program.
func (r ExecRunner) Capture(name string, fn func(io.Writer) error) error {
	return r.capture(name, func(f *os.File) error { return fn(f) })
}

func (r ExecRunner) capture(name string, fn func(*os.File) error) error {
	f, err := r.logFile(name)
	if err != nil {
		return fmt.Errorf("log file: %w", err)
	}
	defer f.Close()
	// Where this run starts in the file. If the position cannot be read the
	// whole file is echoed, which is noisy and nothing worse.
	start, _ := f.Seek(0, io.SeekEnd)
	runErr := fn(f)
	pw := NewPrefixWriter(r.Out, "guest-init: ["+path.Base(name)+"] ")
	_, _ = io.Copy(pw, io.NewSectionReader(f, start, maxEcho))
	pw.Flush()
	return runErr
}

// PrefixWriter writes every line it receives behind a fixed prefix. A bare
// carriage return also ends a line: a terminal would otherwise let text after
// it overwrite or follow the prefix. It is not safe for concurrent use; the
// os/exec package serialises writes when stdout and stderr are the same value.
type PrefixWriter struct {
	w       io.Writer
	prefix  []byte
	midLine bool
	prevCR  bool
}

// NewPrefixWriter returns a PrefixWriter over w.
func NewPrefixWriter(w io.Writer, prefix string) *PrefixWriter {
	return &PrefixWriter{w: w, prefix: []byte(prefix)}
}

// Write implements io.Writer. It reports len(p) unless w fails.
func (p *PrefixWriter) Write(b []byte) (int, error) {
	var out []byte
	for _, c := range b {
		if c == '\n' && p.prevCR {
			p.prevCR = false
			continue
		}
		p.prevCR = c == '\r'
		if c == '\n' || c == '\r' {
			if !p.midLine {
				out = append(out, p.prefix...)
			}
			out = append(out, '\n')
			p.midLine = false
			continue
		}
		if !p.midLine {
			out = append(out, p.prefix...)
			p.midLine = true
		}
		out = append(out, c)
	}
	if len(out) > 0 {
		if _, err := p.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// Flush ends an unterminated last line.
func (p *PrefixWriter) Flush() {
	if p.midLine {
		p.w.Write([]byte{'\n'})
		p.midLine = false
	}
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
	Apps     AppRunner // runs the app blocks; nil: they are not executed

	// betweenChecks is a test seam, called in installKeys after the directories
	// are created and before the second symlink check: the window a racing
	// process of the user would use.
	betweenChecks func()
	// afterChecks is a test seam, called once the last check has passed: what a
	// process of the user does here must not reach outside the home.
	afterChecks func()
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

// parseConfig evaluates a document, in a child process under kernel limits (a
// hang or a kill of this process would never reach the step that records the
// failure); a variable so a test can count the calls or evaluate in-process.
var parseConfig = config.ParseIsolated

func (a *Agent) logf(f string, v ...any) { fmt.Fprintf(a.Out, "guest-init: "+f+"\n", v...) }

func (a *Agent) done(id, action string) bool {
	_, err := a.Root.Lstat(path.Join(a.state(), id, action))
	return err == nil
}

func (a *Agent) mark(id, action string) error {
	return a.Root.WriteFile(path.Join(a.state(), id, action), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// failedNote caps what is kept of an error in a failure record.
const failedNote = 4096

func (a *Agent) failedPath(id, action string) string {
	return path.Join(a.state(), id, action+".failed")
}

// evalFailedPath records that the evaluation of the document failed, which no
// later boot repeats.
func (a *Agent) evalFailedPath(id string) string {
	return path.Join(a.state(), id, "config.evalfailed")
}

func (a *Agent) runningPath(id, action string) string {
	return path.Join(a.state(), id, action+".running")
}

// Apply runs every action not yet done for this instance; the errors of the
// actions that failed are joined and none stops the others. Two kinds of action
// exist:
//
//   - idempotent ones (hostname, host keys, authorized_keys): marked done after
//     they succeed, retried at the next boot when they fail;
//   - user code (a #! script, the file blocks and run commands of a #guest-init document):
//     marked BEFORE it runs, as cloud-init does (FileSemaphores._acquire writes
//     the marker, then runs the step). It is never replayed: a script that
//     reboots the machine, or a run command that fails after an earlier one created a
//     user, must not run again. A failure is recorded in <action>.failed next to
//     the marker and reported at this boot only.
func (a *Agent) Apply(ctx context.Context, d *datasource.Data) error {
	id := d.InstanceID()
	if !datasource.ValidInstanceID(id) {
		return fmt.Errorf("instance id %q is not safe", id)
	}
	var cc *config.Config
	var script []byte
	var ccErr error
	unsupported, isDoc := false, false
	switch ud := d.UserData; {
	case len(strings.TrimSpace(string(ud))) == 0:
	case strings.HasPrefix(string(ud), "#!"):
		script = ud
	case config.HasHeader(ud), config.IsLegacy(ud):
		isDoc = true
		// A document is evaluated only while a step still needs it: once the
		// hostname, the keys and the config step are all done, a later boot
		// does not evaluate it again. A document that fails to evaluate costs
		// the config step alone: the metadata-driven steps below still run.
		// A document whose EVALUATION failed (config.evalfailed; a run command
		// failing leaves the document evaluable) is not evaluated again: a
		// document that hangs or kills its evaluator costs one boot, not every
		// boot. A refusal is final at once; any other failure of the evaluator
		// (spawn, timeout, kill) is tried once more in this boot first, as it
		// may be a loaded machine. Worst case: two evaluations of Child.Timeout
		// plus the pipe grace each.
		_, evalErr := a.Root.Lstat(a.evalFailedPath(id))
		if evalErr != nil && !(a.done(id, "config") && a.done(id, "hostname") && a.done(id, "authkeys")) {
			var err error
			if cc, err = parseConfig(ud, d); err != nil && !config.IsRefusal(err) {
				a.logf("config: the evaluator failed (%v), trying once more", err)
				cc, err = parseConfig(ud, d)
			}
			if err != nil {
				cc, ccErr = nil, err
			}
		}
	default:
		unsupported = true
	}

	var errs []error
	// step runs fn unless its marker exists and reports whether the action is
	// done (now or earlier).
	step := func(name string, once bool, fn func() error) bool {
		if a.done(id, name) {
			a.logf("%s: already done for instance %s", name, id)
			// A <name>.running record left behind means the machine stopped
			// while the step ran: say so once, as a failure record.
			if _, err := a.Root.Lstat(a.runningPath(id, name)); err == nil {
				if _, ferr := a.Root.Lstat(a.failedPath(id, name)); ferr != nil {
					msg := "interrupted: the machine stopped while the step was running"
					if werr := a.Root.WriteFile(a.failedPath(id, name), []byte(msg+"\n"), 0o600); werr != nil {
						errs = append(errs, fmt.Errorf("%s: failure record: %w", name, werr))
					}
				}
				if rerr := a.Root.Remove(a.runningPath(id, name)); rerr != nil {
					errs = append(errs, fmt.Errorf("%s: running record: %w", name, rerr))
				}
			}
			if note, err := a.Root.ReadFile(a.failedPath(id, name), failedNote); err == nil {
				a.logf("%s: it failed at the first boot and is not replayed: %s", name, strings.TrimSpace(string(note)))
			}
			return true
		}
		if once {
			if err := a.mark(id, name); err != nil {
				errs = append(errs, fmt.Errorf("%s: marker: %w", name, err))
				return false // not marked: not run
			}
			a.logf("%s: running (marked first, never replayed)", name)
			if err := a.Root.WriteFile(a.runningPath(id, name), []byte("running\n"), 0o600); err != nil {
				// Marked but not run: say so in a failure record, so the step is
				// not lost without a trace.
				errs = append(errs, fmt.Errorf("%s: running record: %w", name, err))
				msg := "not run: the in-progress record could not be written: " + err.Error()
				if werr := a.Root.WriteFile(a.failedPath(id, name), []byte(msg+"\n"), 0o600); werr != nil {
					errs = append(errs, fmt.Errorf("%s: failure record: %w", name, werr))
				}
				return false
			}
		}
		err := fn()
		if once {
			// The step returned: whatever happened is recorded below.
			if rerr := a.Root.Remove(a.runningPath(id, name)); rerr != nil {
				errs = append(errs, fmt.Errorf("%s: running record: %w", name, rerr))
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			if once {
				note := err.Error()
				if len(note) > failedNote {
					note = note[:failedNote]
				}
				if werr := a.Root.WriteFile(a.failedPath(id, name), []byte(note+"\n"), 0o600); werr != nil {
					errs = append(errs, fmt.Errorf("%s: failure record: %w", name, werr))
				}
			}
			return false
		}
		if !once {
			if err := a.mark(id, name); err != nil {
				errs = append(errs, fmt.Errorf("%s: marker: %w", name, err))
				return false
			}
		}
		a.logf("%s: done", name)
		return true
	}

	// A document that failed to evaluate is recorded FIRST: whatever happens to
	// the steps below (a kill, rc.d's daemon_timeout), the next boot finds the
	// failure and does not evaluate the document again.
	if ccErr != nil {
		if werr := a.Root.WriteFile(a.evalFailedPath(id), []byte("evaluation failed; see config.failed\n"), 0o600); werr != nil {
			errs = append(errs, fmt.Errorf("config: evaluation record: %w", werr))
		}
		step("config", true, func() error { return ccErr })
	}
	step("hostname", false, func() error { return a.hostname(d, cc) })
	// Keys are generated once; announcing them and restarting sshd is a separate
	// action, retried alone, so a failed restart never regenerates the keys.
	if step("hostkeys", false, func() error { return a.hostKeys(ctx) }) {
		step("hostkeys-announce", false, func() error { return a.publishHostKeys(ctx) })
	}
	step("authkeys", false, func() error { return a.authKeys(d, cc) })
	if unsupported {
		step("user-data-unsupported", true, func() error {
			a.logf("user-data: unsupported format (want a #! script or a #guest-init document), ignored")
			return nil
		})
	}
	if ccErr == nil && isDoc {
		// Not parsed at a later boot: the step is then done and does not run.
		step("config", true, func() error { return a.applyConfig(ctx, cc) })
	}
	if script != nil {
		step("user-data-script", true, func() error { return a.runScript(ctx, id, script) })
	}
	return errors.Join(errs...)
}

func (a *Agent) hostname(d *datasource.Data, cc *config.Config) error {
	name := d.Meta.Hostname
	if cc != nil && cc.Hostname != "" {
		name = cc.Hostname
	}
	if name == "" {
		return nil
	}
	if err := config.ValidHostname(name); err != nil {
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

// hostKeys deletes the host keys baked into the image and generates new ones
// with ssh-keygen -A. It is marked done as soon as this succeeds: announcing
// and restarting sshd is publishHostKeys, a separate action.
func (a *Agent) hostKeys(ctx context.Context) error {
	es, err := a.Root.ReadDir("/etc/ssh")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// The old keys are moved aside, not deleted: if ssh-keygen fails they are
	// put back, so a failed run never leaves the host without keys.
	const suffix = ".guest-init.old"
	// A crash in an earlier run can leave files moved aside: put one back when
	// its key is missing, drop it when a key exists, then look at the directory
	// again.
	var names, aside []string
	for _, e := range es {
		n := e.Name()
		if !strings.HasPrefix(n, ".ssh_host_") || !strings.HasSuffix(n, suffix) {
			names = append(names, n)
			continue
		}
		orig := strings.TrimSuffix(strings.TrimPrefix(n, "."), suffix)
		// Its key present: nothing to do, moving that key aside below replaces
		// the leftover. Its key missing: the leftover is already aside, so it is
		// handled like a key moved aside by this run (put back on failure,
		// dropped on success).
		if _, err := a.Root.Lstat("/etc/ssh/" + orig); err != nil {
			aside = append(aside, orig)
		}
	}
	restore := func() {
		for _, n := range aside {
			_ = a.Root.Rename("/etc/ssh/."+n+suffix, "/etc/ssh/"+n)
		}
	}
	for _, n := range names {
		if strings.HasPrefix(n, "ssh_host_") && (strings.HasSuffix(n, "_key") || strings.HasSuffix(n, "_key.pub")) {
			if err := a.Root.Rename("/etc/ssh/"+n, "/etc/ssh/."+n+suffix); err != nil {
				restore()
				return err
			}
			aside = append(aside, n)
		}
	}
	args := []string{"-A"}
	if !a.Live {
		args = append(args, "-f", a.Root.Dir())
	}
	if err := a.Runner.Run(ctx, "ssh-keygen", args...); err != nil {
		restore()
		return fmt.Errorf("ssh-keygen: %w", err)
	}
	for _, n := range aside {
		_ = a.Root.Remove("/etc/ssh/." + n + suffix)
	}
	return nil
}

// publishHostKeys announces the current host keys on the console and restarts
// sshd so that it serves them. It never touches the keys.
func (a *Agent) publishHostKeys(ctx context.Context) error {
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

func (a *Agent) authKeys(d *datasource.Data, cc *config.Config) error {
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
	// One invalid key is skipped and reported; it must not keep the others out.
	var errs []error
	for _, k := range meta {
		k = strings.TrimSpace(k)
		if err := config.ValidKey(k); err != nil {
			errs = append(errs, fmt.Errorf("metadata key skipped: %w", err))
			continue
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
			errs = append(errs, fmt.Errorf("user %s: %w", u, err))
		}
	}
	return errors.Join(errs...)
}

// noSymlinks refuses p, or any component of it from `from` down, being a
// symlink. os.Root only stops a link that leaves the root; with --root / the
// root is the whole system, so a home/u/.ssh -> /root/.ssh link would stay
// "inside" it and let a user-owned directory redirect a root-owned write. A
// component that does not exist yet is fine, and so is everything below it.
func (a *Agent) noSymlinks(from, p string) error {
	return noSymlinksIn(a.Root, from, p)
}

// noSymlinksIn is noSymlinks against an explicit root.
func noSymlinksIn(r *confine.Root, from, p string) error {
	cur := from
	rel := strings.TrimPrefix(p, from)
	names := strings.Split(strings.Trim(rel, "/"), "/")
	if rel == "" {
		names = nil
	}
	// from itself, then each component below it: a bounded walk.
	for i := 0; i <= len(names); i++ {
		if i > 0 {
			cur = path.Join(cur, names[i-1])
		}
		fi, err := r.Lstat(cur)
		// Absent, or below something that is not a directory: nothing to follow
		// (the caller's own create or open reports the real problem).
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		if err != nil {
			return err
		}
		if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", confine.ErrSymlink, cur)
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
	// No symlink from the home directory down (see noSymlinks).
	if err := a.noSymlinks(acc.home, file); err != nil {
		return err
	}
	// A missing home directory is created as the user's own, 0755, not as a
	// 0700 directory of root that the user could not enter.
	if _, err := a.Root.Lstat(acc.home); errors.Is(err, fs.ErrNotExist) {
		if err := a.Root.MkdirAll(acc.home, 0o755); err != nil {
			return fmt.Errorf("create home %s: %w", acc.home, err)
		}
		if geteuid() == 0 {
			if err := a.Root.Chown(acc.home, acc.uid, acc.gid); err != nil {
				return err
			}
		}
	}
	// From here on the home directory is its own confinement root: every
	// operation below is relative to a descriptor held on it, so a user process
	// that swaps ~/.ssh for a link to /root/.ssh cannot redirect a root-owned
	// read, write or chown; the kernel refuses the escape (os.Root). The checks
	// stay as a clearer refusal of links that remain inside the home.
	hr, err := a.Root.Sub(acc.home)
	if err != nil {
		return err
	}
	defer hr.Close()
	const hdir, hfile = "/.ssh", "/.ssh/authorized_keys"
	if err := hr.MkdirAll(hdir, 0o700); err != nil {
		return err
	}
	if a.betweenChecks != nil {
		a.betweenChecks()
	}
	// Checked again: the directories exist now, and none may be a link.
	if err := noSymlinksIn(hr, "/", hfile); err != nil {
		return err
	}
	if a.afterChecks != nil {
		a.afterChecks()
	}
	var have []byte
	if b, err := hr.ReadFile(hfile, 1<<20); err == nil {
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
	if err := hr.WriteFile(hfile, []byte(out), 0o600); err != nil {
		return err
	}
	if geteuid() == 0 {
		for _, p := range []string{hdir, hfile} {
			if err := hr.Chown(p, acc.uid, acc.gid); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Agent) applyConfig(ctx context.Context, cc *config.Config) error {
	for _, w := range cc.WriteFiles {
		if err := a.Root.WriteFile(w.Path, w.Data, fs.FileMode(w.Perm)); err != nil {
			return fmt.Errorf("file %s: %w", w.Path, err)
		}
	}
	for i, c := range cc.RunCmd {
		if err := a.run(ctx, c.Argv[0], c.Argv[1:]...); err != nil {
			return fmt.Errorf("run[%d]: %w", i, err)
		}
	}
	// Apps come last: files and commands may prepare what they need (the
	// credentials file, the network).
	if len(cc.Apps) == 0 {
		return nil
	}
	if a.Apps == nil {
		for _, ap := range cc.Apps {
			a.logf("app %s: (not executed, --root is not /) %s", ap.Name, ap.Image)
		}
		return nil
	}
	return a.Apps.RunApps(ctx, cc)
}

// AppRunner pulls and runs the app blocks of a document.
type AppRunner interface {
	RunApps(ctx context.Context, c *config.Config) error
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
