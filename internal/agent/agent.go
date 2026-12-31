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
	"path/filepath"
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
	root, err := openLogDir(r.LogDir)
	if err != nil {
		return nil, err
	}
	// The file stays open without the Root.
	defer root.Close()
	return openLog(root, filepath.Base(name)+".log")
}

// maxLogSize is the size above which a program's log is rotated: the file is
// renamed to <program>.log.0, replacing the previous one, before the next run
// opens a fresh file. So a program's logs take at most about twice this, plus
// what a single run writes.
const maxLogSize = 4 << 20

// openLogFile is root.OpenFile; a variable so a test can change the file system
// just before the open, which otherwise only a race does.
var openLogFile = func(root *os.Root, name string) (*os.File, error) {
	const flags = os.O_RDWR | os.O_APPEND | openExtra
	// Creation is exclusive, which never follows a link; an existing name is
	// then opened without O_CREATE, so nothing is made through a link.
	f, err := root.OpenFile(name, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		f, err = root.OpenFile(name, flags, 0)
	}
	return f, err
}

// openLog opens name in root for append, creating it with mode 0600, after
// rotating it if it is over maxLogSize. It refuses a symbolic link and anything
// that is not a regular file, and forces the mode of a file that already existed
// (which may be looser, or owned by a previous setup).
func openLog(root *os.Root, name string) (*os.File, error) {
	p := path.Join(root.Name(), name)
	// A first look, for a clear error and for the rotation. The refusal of a
	// link does not rest on it: see vetName.
	if fi, err := root.Lstat(name); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file (%s): refused", p, fi.Mode().Type())
		}
		if fi.Size() > maxLogSize {
			if err := root.Rename(name, name+".0"); err != nil {
				return nil, fmt.Errorf("rotate %s: %w", p, err)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := openLogFile(root, name)
	if err != nil {
		return nil, fmt.Errorf("open %s (a symbolic link is refused): %w", p, err)
	}
	// vetName comes first: vetFile changes the owner and the mode.
	err = vetName(root, f, name, p)
	if err == nil {
		err = vetFile(f, p)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// vetName requires name in root to be the very file f. A Root follows a link
// that stays inside it, even with O_NOFOLLOW, so a link swapped in before the
// open is caught here: the link itself is not the file that was opened. The
// link count is judged on the entry as seen here, and again on f by vetLog.
func vetName(root *os.Root, f *os.File, name, p string) error {
	named, err := root.Lstat(name)
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(named, opened) {
		return fmt.Errorf("%s is a symbolic link, or was replaced while being opened: refused", p)
	}
	if err := checkLinks(named, p); err != nil {
		return err
	}
	return nil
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

// openDirRoot holds the directory dir open. The trailing "." makes anything that
// is not a directory fail at once: a FIFO under that name would otherwise be
// waited on. A variable so a test can change the file system between this open
// and the checks, which otherwise only a race does.
var openDirRoot = func(dir string) (*os.Root, error) {
	return os.OpenRoot(dir + string(os.PathSeparator) + ".")
}

// openLogDir opens the log directory and judges the directory it holds: it
// refuses a link or anything that is not a directory, and on unix one that is
// not owned by the effective user or is writable by others. It does not repair
// someone else's directory. Every later access goes through the returned Root,
// so replacing the name afterwards (by someone who can write in the parent
// directory) redirects nothing.
func openLogDir(dir string) (*os.Root, error) {
	root, err := openDirRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open log directory %s: %w", dir, err)
	}
	if err := vetLogDir(root, dir); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

// vetLogDir judges root, which was opened as dir.
func vetLogDir(root *os.Root, dir string) error {
	held, err := root.Stat(".")
	if err != nil {
		return err
	}
	// The open follows a link: the name must be the directory itself.
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("log directory %s is not a directory (%s): refused", dir, fi.Mode().Type())
	}
	if err := vetSameDir(fi, held, dir); err != nil {
		return err
	}
	return vetDirOwner(held, dir)
}

// vetSameDir refuses when the directory named dir is not the one held open.
func vetSameDir(fi, held os.FileInfo, dir string) error {
	if !os.SameFile(fi, held) {
		return fmt.Errorf("log directory %s was replaced while being opened: refused", dir)
	}
	return nil
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	f, err := r.logFile(name)
	if err != nil {
		return fmt.Errorf("log file: %w", err)
	}
	defer f.Close()
	// Where this run starts in the file. If the position cannot be read the
	// whole file is echoed, which is noisy and nothing worse.
	start, _ := f.Seek(0, io.SeekEnd)
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = f, f
	runErr := c.Run()
	pw := NewPrefixWriter(r.Out, "guest-init: ["+filepath.Base(name)+"] ")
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
	// NetworkOff leaves network_data.json unapplied (--network off).
	NetworkOff bool

	// betweenChecks is a test seam, called in installKeys after the directories
	// are created and before the second symlink check: the window a racing
	// process of the user would use.
	betweenChecks func()
	// afterChecks is a test seam, called once the last check has passed: what a
	// process of the user does here must not reach outside the home.
	afterChecks func()
	// afterWrite is a test seam, called once authorized_keys is in place.
	afterWrite func()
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
	note := time.Now().UTC().Format(time.RFC3339)
	if !a.NetworkOff {
		note += " " + networkAware
	}
	return a.Root.WriteFile(path.Join(a.state(), id, action), []byte(note+"\n"), 0o600)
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
		if evalErr != nil && !(a.done(id, "config") && a.done(id, "hostname") && a.done(id, "users") && a.done(id, "authkeys")) {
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
		if !once && errors.Is(err, platform.ErrDeferred) {
			return false // not an error and not marked: the next boot runs it
		}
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
	a.networkStep(ctx, d, step)
	step("hostname", false, func() error { return a.hostname(d, cc) })
	// Keys are generated once; announcing them and restarting sshd is a separate
	// action, retried alone, so a failed restart never regenerates the keys.
	if step("hostkeys", false, func() error { return a.hostKeys(ctx) }) {
		step("hostkeys-announce", false, func() error { return a.publishHostKeys(ctx) })
	}
	// Accounts come before their keys and before anything the document runs.
	if cc != nil {
		step("users", false, func() error { return a.users(ctx, cc) })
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
	return nil, fmt.Errorf("user %q %w", name, errNoUser)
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
		err := a.installKeys(u, want[u])
		if !a.Live && errors.Is(err, errNoUser) && toBeCreated(cc, u) {
			a.logf("user %s: not created in a dry run, its keys are not installed", u)
			continue
		}
		if err != nil {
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
	// Owner and group to give what is created; -1 leaves them alone.
	root := geteuid() == 0
	uid, gid := -1, -1
	if root {
		uid, gid = acc.uid, acc.gid
	}
	if _, err := a.Root.Lstat(acc.home); errors.Is(err, fs.ErrNotExist) {
		if err := a.createHome(acc.home, uid, gid); err != nil {
			return fmt.Errorf("create home %s: %w", acc.home, err)
		}
	}
	// From here on the home directory is its own confinement root: every
	// operation below is relative to a descriptor held on it, so a user process
	// that swaps ~/.ssh for a link to /root/.ssh cannot redirect a root-owned
	// read or write; the kernel refuses the escape (os.Root). The checks stay as
	// a clearer refusal of links that remain inside the home.
	//
	// Nothing below is chown-ed, chmod-ed or copied by name: a user process can
	// rename or link another file there meanwhile.
	hr, err := a.Root.Sub(acc.home)
	if err != nil {
		return err
	}
	defer hr.Close()
	// passwd names a home; only the directory itself says whose it is (daemon
	// has /root on OpenBSD).
	if root {
		if err := ownedBy(hr, "home "+acc.home, acc.uid); err != nil {
			return err
		}
	}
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
	sr, err := hr.Sub(hdir)
	if err != nil {
		return err
	}
	defer sr.Close()
	if root {
		if err := adoptSSHDir(sr, dir, uid, gid); err != nil {
			return err
		}
	}
	// What is read here is copied into a file of the user: it must be theirs
	// already, not a hard link to (or a rename of) a file only root may read.
	const name = "/authorized_keys"
	var have []byte
	if b, err := sr.ReadVetted(name, 1<<20, openExtra, func(fi fs.FileInfo) error {
		if err := checkLinks(fi, file); err != nil {
			return err
		}
		if root {
			return checkOwner(fi, file, acc.uid)
		}
		return nil
	}); err == nil {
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
	if err := sr.WriteFileOwned(name, []byte(out), 0o600, uid, gid); err != nil {
		return err
	}
	if a.afterWrite != nil {
		a.afterWrite()
	}
	return nil
}

// createHome creates a missing home directory as the account's own, 0755, not
// as a 0700 directory of root that the user could not enter. As root (uid >= 0)
// every directory above it must be one only root can change: elsewhere a link
// planted on the way would have the directory made, and given away, anywhere.
func (a *Agent) createHome(home string, uid, gid int) error {
	if uid < 0 {
		return a.Root.MkdirAll(home, 0o755)
	}
	pr, err := a.openDir(path.Dir(home), true)
	if err != nil {
		return err
	}
	defer pr.Close()
	base := "/" + path.Base(home)
	if err := pr.MkdirAll(base, 0o755); err != nil {
		return err
	}
	hr, err := pr.Sub(base)
	if err != nil {
		return err
	}
	defer hr.Close()
	return hr.ChownSelf(uid, gid)
}

// writeFile writes one write_files entry. As root, a symlink on the way that
// stands in a directory another than root can change is refused: whoever can
// change it would choose where root writes.
func (a *Agent) writeFile(p string, data []byte, perm fs.FileMode) error {
	c, err := confine.Clean(p)
	if err != nil || c == "/" || geteuid() != 0 {
		// WriteFile refuses the first two itself.
		return a.Root.WriteFile(p, data, perm)
	}
	d, err := a.openDir(path.Dir(c), false)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteFile("/"+path.Base(c), data, perm)
}

// maxLinks bounds the symlinks openDir expands on one path, loops included.
const maxLinks = 32

// openDir opens the clean path dir, creating what is missing (0755). Each step
// is taken from the directory already open, and the one looked at is the one
// opened. A symlink is followed only while every directory passed so far is one
// only root can change: openDir expands it itself, so that what it leads through
// is judged too. From the first directory someone else can change (refused
// outright when strict), a symlink is refused. So is a target outside the root
// (--root), absolute or climbing above it.
func (a *Agent) openDir(dir string, strict bool) (*confine.Root, error) {
	top, err := a.Root.Sub("/")
	if err != nil {
		return nil, err
	}
	// The directories from the root down to where the walk is, for "..".
	open := []*confine.Root{top}
	defer func() {
		for _, r := range open {
			r.Close()
		}
	}()
	todo := strings.Split(dir, "/")
	walked, trusted, links := "/", true, 0
	for {
		cur := open[len(open)-1]
		if trusted {
			err := onlyRootWrites(cur, walked)
			if err != nil && strict {
				return nil, err
			}
			trusted = err == nil
		}
		if len(todo) == 0 {
			open = open[:len(open)-1]
			return cur, nil
		}
		el := todo[0]
		todo = todo[1:]
		switch el {
		case "", ".":
			continue
		case "..":
			if len(open) == 1 {
				return nil, fmt.Errorf("%w: a link on %s leads outside the root", confine.ErrSymlink, dir)
			}
			cur.Close()
			open = open[:len(open)-1]
			walked = path.Dir(walked)
			continue
		}
		p := path.Join(walked, el)
		next, err := subDir(cur, "/"+el, p)
		if err == nil {
			open = append(open, next)
			walked = p
			continue
		}
		if !trusted || !errors.Is(err, confine.ErrSymlink) {
			return nil, err
		}
		if links++; links > maxLinks {
			return nil, fmt.Errorf("%w: more than %d links on %s", confine.ErrSymlink, maxLinks, dir)
		}
		target, err := readLink(cur, "/"+el)
		if err != nil {
			return nil, err
		}
		if path.IsAbs(target) {
			// A path of the system: followed only if it lies in the root. Not
			// cleaned: a ".." after a link is not the link's neighbour.
			rest, in := strings.CutPrefix(target+"/", strings.TrimRight(a.Root.Dir(), "/")+"/")
			if !in {
				return nil, fmt.Errorf("%w: a link on %s leads outside the root", confine.ErrSymlink, dir)
			}
			target = rest
			for _, r := range open[1:] {
				r.Close()
			}
			open, walked = open[:1], "/"
		}
		todo = append(strings.Split(target, "/"), todo...)
	}
}

// beforeOpen is a test seam, called between the look at a directory and its
// opening, with the path of the directory.
var beforeOpen func(p string)

// readLink is a test seam over (*confine.Root).Readlink.
var readLink = (*confine.Root).Readlink

// subDir opens the directory name of r (p in messages), creating it if absent,
// and refuses a symlink, including one put there while it is being opened.
func subDir(r *confine.Root, name, p string) (*confine.Root, error) {
	// Looked at first: MkdirAll follows a link and says something else.
	li, err := r.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if err = r.MkdirAll(name, 0o755); err == nil {
			li, err = r.Lstat(name)
		}
	}
	if err != nil {
		return nil, err
	}
	if li.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", confine.ErrSymlink, p)
	}
	if beforeOpen != nil {
		beforeOpen(p)
	}
	sub, err := r.Sub(name)
	if err != nil {
		return nil, err
	}
	si, err := sub.Stat()
	if err == nil && !os.SameFile(li, si) {
		err = fmt.Errorf("%s changed while it was opened: refused", p)
	}
	if err != nil {
		sub.Close()
		return nil, err
	}
	return sub, nil
}

// onlyRootWrites refuses a directory, open as r, that someone but root can
// change.
func onlyRootWrites(r *confine.Root, p string) error {
	fi, err := r.Stat()
	if err != nil {
		return err
	}
	if err := checkOwner(fi, p, 0); err != nil {
		return err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or others (%v): refused", p, fi.Mode().Perm())
	}
	return nil
}

// ownedBy refuses a directory, open as r, that uid does not own.
func ownedBy(r *confine.Root, p string, uid int) error {
	fi, err := r.Stat()
	if err != nil {
		return err
	}
	return checkOwner(fi, p, uid)
}

// checkOwner refuses fi unless uid owns it.
func checkOwner(fi fs.FileInfo, p string, uid int) error {
	got, ok := fileOwner(fi)
	if !ok {
		return fmt.Errorf("%s: cannot read its owner: refused", p)
	}
	if got != uid {
		return fmt.Errorf("%s is owned by uid %d, not %d: refused", p, got, uid)
	}
	return nil
}

// adoptSSHDir accepts a .ssh directory, open as r, that is the account's, or an
// empty one of root (such as the one just created), which it gives to the
// account.
func adoptSSHDir(r *confine.Root, p string, uid, gid int) error {
	err := ownedBy(r, p, uid)
	if err == nil {
		return nil
	}
	if ownedBy(r, p, 0) != nil {
		return err
	}
	es, rerr := r.ReadDir("/")
	if rerr != nil {
		return rerr
	}
	if len(es) != 0 {
		return err
	}
	return r.ChownSelf(uid, gid)
}

func (a *Agent) applyConfig(ctx context.Context, cc *config.Config) error {
	for _, w := range cc.WriteFiles {
		if err := a.writeFile(w.Path, w.Data, fs.FileMode(w.Perm)); err != nil {
			return fmt.Errorf("file %s: %w", w.Path, err)
		}
	}
	for i, c := range cc.RunCmd {
		if err := a.run(ctx, c.Argv[0], c.Argv[1:]...); err != nil {
			return fmt.Errorf("run[%d]: %w", i, err)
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
