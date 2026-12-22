package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/hcl2eval/pkg/hcl2eval/isolate"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// The evaluator runs in a child process, under kernel limits (see the isolate
// package of hcl2eval for why): a hang or a kill of the agent itself never
// reaches the step that records config.failed, so the bound must not depend on
// knowing every library call that can run away.
const (
	// ChildArg is argv[1] of the evaluator child (a hidden subcommand).
	ChildArg = "config-eval"
	// MaxChildInput and MaxChildOutput cap what the parent sends and reads.
	MaxChildInput  = isolate.MaxChildInput
	MaxChildOutput = isolate.MaxChildOutput
)

// ChildSpec says how ParseIsolated starts the evaluator; a variable so a test
// can point it at a program that hangs, dies or writes garbage. Args nil means
// {ChildArg}.
type ChildSpec = isolate.Spec

// Child is the spec ParseIsolated uses.
var Child = ChildSpec{Timeout: 8 * time.Second, MaxOutput: MaxChildOutput}

type envelope struct {
	Doc     []byte
	Source  string
	Version string
	Meta    datasource.Meta
}

type result struct {
	Error  string         `json:",omitempty"`
	Config *schema.Config `json:",omitempty"`
}

// IsRefusal reports whether err is a deterministic refusal of the document: the
// same document is refused again, so it is final. Any other error of
// ParseIsolated (the child could not start, timed out, was killed, wrote
// garbage) may be transient on a loaded machine.
func IsRefusal(err error) bool { return isolate.IsRefusal(err) }

// ParseIsolated is Parse run in a child process under kernel limits. Whatever
// the child does (crash, hang, be killed, write garbage or too much) comes back
// as an error, and a result is validated again here: the child is not trusted.
func ParseIsolated(b []byte, d *datasource.Data) (*Config, error) {
	if len(b) > MaxInput {
		return nil, isolate.Refuse(fmt.Errorf("config: %d bytes exceeds the %d cap", len(b), MaxInput))
	}
	env := envelope{Doc: b}
	if d != nil {
		env.Source, env.Version, env.Meta = d.Source, d.Version, d.Meta
	}
	in, _ := json.Marshal(env) // strings, bytes and a string map: cannot fail
	if len(in) > MaxChildInput {
		return nil, isolate.Refuse(fmt.Errorf("config: instance data is %d bytes, over the %d cap", len(in), MaxChildInput))
	}
	spec := Child
	spec.Name = "config"
	if spec.Args == nil {
		spec.Args = []string{ChildArg}
	}
	out, err := isolate.Run(spec, in)
	if err != nil {
		return nil, err
	}
	var r result
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("config: evaluator wrote an unreadable result: %v", err)
	}
	if r.Error != "" {
		return nil, isolate.Refuse(errors.New(isolate.Clip(r.Error)))
	}
	if r.Config == nil {
		return nil, errors.New("config: evaluator wrote no result")
	}
	return revalidate(r.Config)
}

// revalidate runs the result through the same checks the document went through.
func revalidate(c *Config) (*Config, error) {
	out, err := schema.Build(c.Document())
	if err != nil {
		return nil, isolate.Refuse(fmt.Errorf("config: evaluator result: %w", err))
	}
	return out, nil
}

// ChildMain lets a test binary be its own evaluator child: a package whose tests
// reach ParseIsolated calls it first thing in TestMain.
func ChildMain() { isolate.Main(ChildArg, handle) }

// LimitChild puts the kernel's limits on THIS process, which must be a child
// that does nothing else.
func LimitChild() { isolate.Limit() }

// RunChild is the evaluator child: it reads the envelope from stdin, evaluates
// and writes the result as JSON. An ordinary refusal of the document is a
// result with exit 0; only a protocol fault is an error. The caller has called
// LimitChild.
func RunChild(stdin io.Reader, stdout io.Writer) error {
	return isolate.Serve(stdin, stdout, handle)
}

func handle(raw []byte) ([]byte, error) {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	d := &datasource.Data{Source: env.Source, Version: env.Version, Meta: env.Meta, UserData: env.Doc}
	var r result
	if c, err := Parse(env.Doc, d); err != nil {
		r.Error = err.Error()
	} else {
		r.Config = c
	}
	return json.Marshal(r)
}
