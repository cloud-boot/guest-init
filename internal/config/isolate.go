package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/cloud-boot/guest-init/internal/datasource"
)

// The evaluator runs in a child process. The in-process budget (budget.go)
// bounds what a document may ask for, but a library call that does unbounded
// work BEFORE any result exists (a number with 30 million digits, a pattern
// that takes minutes) cannot be metered from outside it, and a hang or a kill
// of the agent itself never reaches the step that records config.failed: the
// next boot would run into it again, until rc.d's daemon_timeout sends SIGALRM
// and the keys are never installed. The child is the bound that does not depend
// on knowing every such call: CPU time, data size and wall time are limited by
// the kernel, and its death is an ordinary refusal.
const (
	// ChildArg is argv[1] of the evaluator child (a hidden subcommand).
	ChildArg = "config-eval"
	// ChildCPU is the CPU seconds the child may use (RLIMIT_CPU: SIGXCPU, then
	// SIGKILL one second later). A legitimate document takes milliseconds.
	ChildCPU = 5
	// ChildData is RLIMIT_DATA; ChildSoftMemory is the Go runtime's own soft
	// limit, below it, so the collector works before the kernel refuses.
	ChildData       = 512 << 20
	ChildSoftMemory = 256 << 20
	// MaxChildInput and MaxChildOutput cap what the parent sends and reads. The
	// evaluation budget keeps the result under MaxEvalBytes; base64 and JSON
	// quoting add a third.
	MaxChildInput  = 8 << 20
	MaxChildOutput = 48 << 20
	// maxChildNote caps the stderr and the error text kept of a child.
	maxChildNote = 4096
)

// ChildSpec says how ParseIsolated starts the evaluator; a variable so a test
// can point it at a program that hangs, dies or writes garbage.
type ChildSpec struct {
	Exe       string        // "" = os.Executable()
	Args      []string      // nil = {ChildArg}
	Timeout   time.Duration // wall clock, the child is killed (by PID) after it
	MaxOutput int64
}

// Child is the spec ParseIsolated uses.
var Child = ChildSpec{Timeout: 8 * time.Second, MaxOutput: MaxChildOutput}

type envelope struct {
	Doc     []byte
	Source  string
	Version string
	Meta    datasource.Meta
}

type result struct {
	Error  string  `json:",omitempty"`
	Config *Config `json:",omitempty"`
}

// A refusal is the document being refused (by the evaluator or by the checks
// here): the same document is refused again, so it is final. Any other error of
// ParseIsolated (the child could not start, timed out, was killed, wrote
// garbage) may be transient on a loaded machine.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func refuse(err error) error { return &refusal{err} }

// IsRefusal reports whether err is a deterministic refusal of the document.
func IsRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

// ParseIsolated is Parse run in a child process under kernel limits. Whatever
// the child does (crash, hang, be killed, write garbage or too much) comes back
// as an error, and a result is validated again here: the child is not trusted.
func ParseIsolated(b []byte, d *datasource.Data) (*Config, error) {
	if len(b) > MaxInput {
		return nil, refuse(fmt.Errorf("config: %d bytes exceeds the %d cap", len(b), MaxInput))
	}
	env := envelope{Doc: b}
	if d != nil {
		env.Source, env.Version, env.Meta = d.Source, d.Version, d.Meta
	}
	in, _ := json.Marshal(env) // strings, bytes and a string map: cannot fail
	if len(in) > MaxChildInput {
		return nil, refuse(fmt.Errorf("config: instance data is %d bytes, over the %d cap", len(in), MaxChildInput))
	}
	exe := Child.Exe
	if exe == "" {
		exe, _ = os.Executable() // on failure exe is empty and starting it fails below
	}
	args := Child.Args
	if args == nil {
		args = []string{ChildArg}
	}
	ctx, cancel := context.WithTimeout(context.Background(), Child.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = []string{} // nothing of the agent's environment
	cmd.Stdin = bytes.NewReader(in)
	out := &capWriter{max: Child.MaxOutput, cancel: cancel}
	errOut := &capWriter{max: maxChildNote}
	cmd.Stdout, cmd.Stderr = out, errOut
	cmd.WaitDelay = time.Second // the kill is by PID; this closes pipes a grandchild holds
	runErr := cmd.Run()
	switch {
	case out.over:
		return nil, fmt.Errorf("config: evaluator wrote more than %d bytes, killed", Child.MaxOutput)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("config: evaluator did not finish in %v, killed", Child.Timeout)
	case runErr != nil:
		return nil, fmt.Errorf("config: evaluator failed: %v%s", runErr, note(errOut.buf.Bytes()))
	}
	var r result
	if err := json.Unmarshal(out.buf.Bytes(), &r); err != nil {
		return nil, fmt.Errorf("config: evaluator wrote an unreadable result: %v", err)
	}
	if r.Error != "" {
		return nil, refuse(errors.New(clip(r.Error)))
	}
	if r.Config == nil {
		return nil, errors.New("config: evaluator wrote no result")
	}
	return revalidate(r.Config)
}

// revalidate runs the result through the same checks the document went through.
func revalidate(c *Config) (*Config, error) {
	var dc doc
	if c.Hostname != "" {
		dc.Hostname = &c.Hostname
	}
	for _, u := range c.Users {
		dc.Users = append(dc.Users, userBlock{Name: u.Name, Keys: u.SSHAuthorizedKeys})
	}
	for _, f := range c.WriteFiles {
		p := strconv.FormatUint(uint64(f.Perm), 8)
		dc.Files = append(dc.Files, fileBlock{Path: f.Path, Content: string(f.Data), Permissions: &p})
	}
	for _, r := range c.RunCmd {
		dc.Run = append(dc.Run, r.Argv)
	}
	out, err := build(&dc)
	if err != nil {
		return nil, refuse(fmt.Errorf("config: evaluator result: %w", err))
	}
	return out, nil
}

func clip(s string) string {
	if len(s) > maxChildNote {
		return s[:maxChildNote]
	}
	return s
}

func note(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return ": " + string(bytes.TrimSpace(b))
}

// capWriter keeps at most max bytes and fails past them, so the copy stops, and
// calls cancel (which kills the child) when it has one.
type capWriter struct {
	buf    bytes.Buffer
	max    int64
	over   bool
	cancel func()
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - int64(w.buf.Len()); int64(len(p)) > room {
		w.buf.Write(p[:max(room, 0)])
		if w.cancel == nil {
			return len(p), nil // stderr: keep the head, drop the rest
		}
		w.over = true
		w.cancel()
		return 0, errors.New("evaluator output over the cap")
	}
	return w.buf.Write(p)
}

// ChildMain lets a test binary be its own evaluator child: a package whose tests
// reach ParseIsolated calls it first thing in TestMain.
func ChildMain() {
	if len(os.Args) > 1 && os.Args[1] == ChildArg {
		LimitChild()
		if err := RunChild(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	}
}

// LimitChild puts the kernel's limits on THIS process, which must be a child
// that does nothing else: CPU time, data size and the runtime's soft memory
// limit.
func LimitChild() {
	data := uint64(ChildData)
	if raceEnabled {
		data = 0 // no data limit, see race_on.go
	}
	limitSelf(ChildCPU, data)
	debug.SetMemoryLimit(ChildSoftMemory)
}

// RunChild is the evaluator child: it reads the envelope from stdin, evaluates
// and writes the result as JSON. An ordinary refusal of the document is a
// result with exit 0; only a protocol fault is an error. The caller has called
// LimitChild.
func RunChild(stdin io.Reader, stdout io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxChildInput+1))
	if err != nil {
		return err
	}
	if len(raw) > MaxChildInput {
		return errors.New("input over the cap")
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	d := &datasource.Data{Source: env.Source, Version: env.Version, Meta: env.Meta, UserData: env.Doc}
	var r result
	if c, err := Parse(env.Doc, d); err != nil {
		r.Error = err.Error()
	} else {
		r.Config = c
	}
	return json.NewEncoder(stdout).Encode(r)
}
