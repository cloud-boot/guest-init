package volume

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Exec runs one of the base system tools: an absolute path and an argument
// list, never a shell. It returns what the program printed on stdout.
type Exec interface {
	Run(ctx context.Context, stdin, path string, args ...string) (string, error)
}

// CommandError is a tool that failed, with the end of what it printed.
type CommandError struct {
	Cmd    string
	Err    error
	Output string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s: %v: %s", e.Cmd, e.Err, e.Output)
}

func (e *CommandError) Unwrap() error { return e.Err }

const (
	// maxOutput bounds what is kept of a tool's output.
	maxOutput = 1 << 20
	// maxReport bounds what of it goes into an error.
	maxReport = 400
)

// capped keeps the first maxOutput bytes and remembers that there were more.
type capped struct {
	b    bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxOutput - c.b.Len(); len(p) > room {
		p, c.over = p[:room], true
	}
	c.b.Write(p)
	return n, nil
}

// SystemExec runs real programs.
type SystemExec struct{}

// Run implements Exec.
func (SystemExec) Run(ctx context.Context, stdin, path string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut capped
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Env = []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin", "LC_ALL=C"}
	cmd.WaitDelay = 10 * time.Second
	detach(cmd)
	err := cmd.Run()
	if err == nil && out.over {
		err = errors.New("output too long")
	}
	if err != nil {
		msg := strings.TrimSpace(errOut.b.String())
		if msg == "" {
			msg = strings.TrimSpace(out.b.String())
		}
		if len(msg) > maxReport {
			msg = msg[len(msg)-maxReport:]
		}
		return out.b.String(), &CommandError{Cmd: path + " " + strings.Join(args, " "), Err: err, Output: msg}
	}
	return out.b.String(), nil
}
