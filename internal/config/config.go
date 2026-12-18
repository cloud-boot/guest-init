// Package config parses the guest-init user-data format: a STRICT HCL2
// document whose first line is the comment "#guest-init".
//
//	hostname = "web-${instance.name}"
//
//	locals {
//	  motd = "zone ${instance.availability_zone}"
//	}
//
//	user "openbsd" {
//	  ssh_authorized_keys = ["ssh-ed25519 AAAA... me@host"]
//	}
//
//	file "/etc/motd" {
//	  content     = local.motd
//	  permissions = "0644"
//	}
//
//	run = [["syspatch"], ["reboot"]]
//
// Unknown blocks and attributes are errors: a typo such as
// "ssh_authorised_keys" must fail loudly on first boot, not silently leave the
// machine unreachable. Evaluation is static and deterministic: no function
// reads the environment, the file system or the clock (see Functions).
//
// Reference: https://github.com/hashicorp/hcl/blob/main/hclsyntax/spec.md
package config

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/cloud-boot/guest-init/internal/datasource"
)

// Header is the mandatory first line. It is an HCL comment, so the document
// stays valid HCL.
const Header = "#guest-init"

// LegacyHeader marks the YAML format this agent never read; it is refused.
const LegacyHeader = "#cloud-config"

// Filename names the document in diagnostics (file:line:col).
const Filename = "user-data"

// ErrLegacy is the refusal of a #cloud-config document.
var ErrLegacy = errors.New("#cloud-config (YAML) is not supported: write the user-data in the HCL format whose first line is " +
	Header + " (hostname, user, file, run, locals; see the README)")

// Caps bound what a document may ask for.
const (
	MaxInput     = 65535
	MaxFiles     = 64
	MaxFileBytes = 1 << 20
	MaxCommands  = 256
	MaxUsers     = 32
	MaxKeys      = 64
	MaxArgs      = 1024
)

// Config is a parsed, evaluated and validated document.
type Config struct {
	Hostname   string
	Users      []User
	WriteFiles []WriteFile
	RunCmd     []Command
}

// User names an existing account and the keys to authorise for it.
type User struct {
	Name              string
	SSHAuthorizedKeys []string
}

// WriteFile is one file to create.
type WriteFile struct {
	Path string
	Data []byte
	Perm uint32
}

// Command is one argv, executed directly (no shell).
type Command struct {
	Argv []string
}

type userBlock struct {
	Name string   `hcl:"name,label"`
	Keys []string `hcl:"ssh_authorized_keys,optional"`
}

type fileBlock struct {
	Path        string  `hcl:"path,label"`
	Content     string  `hcl:"content"`
	Permissions *string `hcl:"permissions,optional"`
}

type localsBlock struct {
	Attrs hcl.Body `hcl:",remain"`
}

// rootDoc peels the locals blocks off; they are evaluated first, in
// dependency order, and the rest is decoded with the context they extend.
type rootDoc struct {
	Locals []localsBlock `hcl:"locals,block"`
	Rest   hcl.Body      `hcl:",remain"`
}

type doc struct {
	Hostname *string     `hcl:"hostname,optional"`
	Users    []userBlock `hcl:"user,block"`
	Files    []fileBlock `hcl:"file,block"`
	Run      [][]string  `hcl:"run,optional"`
}

// HasHeader reports whether b starts with the #guest-init line.
func HasHeader(b []byte) bool { return firstLine(b) == Header }

// IsLegacy reports whether b starts with the #cloud-config line.
func IsLegacy(b []byte) bool { return firstLine(b) == LegacyHeader }

func firstLine(b []byte) string {
	line, _, _ := bytes.Cut(b, []byte("\n"))
	return strings.TrimRight(string(line), " \t\r")
}

// Parse validates, evaluates and decodes a #guest-init document. d supplies the
// variables (instance, meta); nil means an instance with no data.
func Parse(b []byte, d *datasource.Data) (*Config, error) {
	if len(b) > MaxInput {
		return nil, fmt.Errorf("config: %d bytes exceeds the %d cap", len(b), MaxInput)
	}
	if IsLegacy(b) {
		return nil, ErrLegacy
	}
	if !HasHeader(b) {
		return nil, errors.New("config: first line must be " + Header)
	}
	f, diags := hclsyntax.ParseConfig(b, Filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diagError(diags)
	}
	// Evaluation is bounded, not only its result (see budget.go).
	m := &meter{}
	meterAST(f.Body.(*hclsyntax.Body), m)
	ctx := &hcl.EvalContext{Variables: variables(d), Functions: guarded(m)}

	var root rootDoc
	if diags := gohcl.DecodeBody(f.Body, nil, &root); diags.HasErrors() {
		return nil, diagError(diags)
	}
	if err := evalLocals(root.Locals, ctx); err != nil {
		return nil, err
	}
	var dc doc
	if diags := gohcl.DecodeBody(root.Rest, ctx, &dc); diags.HasErrors() {
		return nil, diagError(diags)
	}
	c, err := build(&dc)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return c, nil
}

func variables(d *datasource.Data) map[string]cty.Value {
	var m datasource.Meta
	if d != nil {
		m = d.Meta
	}
	meta := map[string]cty.Value{}
	for k, v := range m.UserMetadata {
		meta[k] = cty.StringVal(v)
	}
	metaVal := cty.MapValEmpty(cty.String)
	if len(meta) > 0 {
		metaVal = cty.MapVal(meta)
	}
	return map[string]cty.Value{
		"instance": cty.ObjectVal(map[string]cty.Value{
			"id":                cty.StringVal(m.UUID),
			"name":              cty.StringVal(m.Name),
			"hostname":          cty.StringVal(m.Hostname),
			"availability_zone": cty.StringVal(m.AvailZone),
			"project_id":        cty.StringVal(m.ProjectID),
		}),
		"meta":  metaVal,
		"os":    cty.StringVal(runtime.GOOS),
		"local": cty.EmptyObjectVal,
	}
}

// diagError renders every error diagnostic as file:line:col: summary: detail.
func diagError(diags hcl.Diagnostics) error {
	var lines []string
	for _, d := range diags {
		if d.Severity != hcl.DiagError {
			continue
		}
		msg := d.Summary
		if d.Detail != "" {
			msg += ": " + d.Detail
		}
		if d.Subject != nil {
			msg = fmt.Sprintf("%s:%d:%d: %s", d.Subject.Filename, d.Subject.Start.Line, d.Subject.Start.Column, msg)
		}
		lines = append(lines, msg)
	}
	return errors.New("config: " + strings.Join(lines, "\n"))
}

// evalLocals evaluates the locals blocks in dependency order, extending
// ctx.Variables["local"], and refuses duplicates, unknown references and cycles.
func evalLocals(blocks []localsBlock, ctx *hcl.EvalContext) error {
	attrs := map[string]*hcl.Attribute{}
	for _, lb := range blocks {
		as, diags := lb.Attrs.JustAttributes()
		if diags.HasErrors() {
			return diagError(diags)
		}
		for name, a := range as {
			if prev, dup := attrs[name]; dup {
				return diagError(hcl.Diagnostics{{
					Severity: hcl.DiagError, Summary: "Duplicate local",
					Detail:  fmt.Sprintf("local.%s is already defined at line %d", name, prev.NameRange.Start.Line),
					Subject: &a.NameRange,
				}})
			}
			attrs[name] = a
		}
	}
	names := make([]string, 0, len(attrs))
	for n := range attrs {
		names = append(names, n)
	}
	sort.Strings(names)

	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	values := map[string]cty.Value{}
	var path []string
	var visit func(string) error
	visit = func(name string) error {
		switch color[name] {
		case black:
			return nil
		case grey:
			i := 0
			for path[i] != name {
				i++
			}
			cycle := append(append([]string{}, path[i:]...), name)
			return diagError(hcl.Diagnostics{{
				Severity: hcl.DiagError, Summary: "Cycle in locals",
				Detail:  strings.Join(cycle, " -> "),
				Subject: &attrs[name].NameRange,
			}})
		}
		color[name] = grey
		path = append(path, name)
		a := attrs[name]
		for _, tr := range a.Expr.Variables() {
			if tr.RootName() != "local" {
				continue
			}
			dep, rng, err := localName(tr)
			if err != nil {
				return diagError(hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Bad local reference", Detail: err.Error(), Subject: &rng}})
			}
			if _, ok := attrs[dep]; !ok {
				return diagError(hcl.Diagnostics{{
					Severity: hcl.DiagError, Summary: "Unknown local",
					Detail: fmt.Sprintf("local.%s is not defined", dep), Subject: &rng,
				}})
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		local := make(map[string]cty.Value, len(values))
		for k, v := range values {
			local[k] = v
		}
		ctx.Variables["local"] = cty.ObjectVal(local)
		v, diags := a.Expr.Value(ctx)
		if diags.HasErrors() {
			return diagError(diags)
		}
		values[name] = v
		path = path[:len(path)-1]
		color[name] = black
		return nil
	}
	for _, n := range names {
		if err := visit(n); err != nil {
			return err
		}
	}
	ctx.Variables["local"] = cty.ObjectVal(values)
	if len(values) == 0 {
		ctx.Variables["local"] = cty.EmptyObjectVal
	}
	return nil
}

// localName extracts X from local.X or local["X"].
func localName(tr hcl.Traversal) (string, hcl.Range, error) {
	rng := tr.SourceRange()
	if len(tr) < 2 {
		return "", rng, errors.New("write local.NAME")
	}
	switch s := tr[1].(type) {
	case hcl.TraverseAttr:
		return s.Name, rng, nil
	case hcl.TraverseIndex:
		if s.Key.Type() == cty.String && s.Key.IsKnown() && !s.Key.IsNull() {
			return s.Key.AsString(), rng, nil
		}
	}
	return "", rng, errors.New("write local.NAME")
}

func build(d *doc) (*Config, error) {
	var c Config
	if d.Hostname != nil {
		c.Hostname = *d.Hostname
		if err := ValidHostname(c.Hostname); err != nil {
			return nil, fmt.Errorf("hostname: %w", err)
		}
	}
	if len(d.Users) > MaxUsers {
		return nil, fmt.Errorf("user: more than %d", MaxUsers)
	}
	seen := map[string]bool{}
	for _, u := range d.Users {
		if !ValidUserName(u.Name) {
			return nil, fmt.Errorf("user %q: bad name", u.Name)
		}
		if seen[u.Name] {
			return nil, fmt.Errorf("user %q: defined twice", u.Name)
		}
		seen[u.Name] = true
		if len(u.Keys) > MaxKeys {
			return nil, fmt.Errorf("user %q: more than %d keys", u.Name, MaxKeys)
		}
		for j, k := range u.Keys {
			if err := ValidKey(k); err != nil {
				return nil, fmt.Errorf("user %q: ssh_authorized_keys[%d]: %w", u.Name, j, err)
			}
		}
		c.Users = append(c.Users, User{Name: u.Name, SSHAuthorizedKeys: u.Keys})
	}
	if len(d.Files) > MaxFiles {
		return nil, fmt.Errorf("file: more than %d", MaxFiles)
	}
	seen = map[string]bool{}
	for _, f := range d.Files {
		if seen[f.Path] {
			return nil, fmt.Errorf("file %q: defined twice", f.Path)
		}
		seen[f.Path] = true
		w, err := newWriteFile(f)
		if err != nil {
			return nil, fmt.Errorf("file %q: %w", f.Path, err)
		}
		c.WriteFiles = append(c.WriteFiles, w)
	}
	if len(d.Run) > MaxCommands {
		return nil, fmt.Errorf("run: more than %d commands", MaxCommands)
	}
	for i, argv := range d.Run {
		if len(argv) == 0 || len(argv) > MaxArgs {
			return nil, fmt.Errorf("run[%d]: want 1..%d arguments, got %d", i, MaxArgs, len(argv))
		}
		if argv[0] == "" {
			return nil, fmt.Errorf("run[%d]: empty program name", i)
		}
		c.RunCmd = append(c.RunCmd, Command{Argv: argv})
	}
	return &c, nil
}

func newWriteFile(f fileBlock) (WriteFile, error) {
	w := WriteFile{Path: f.Path, Data: []byte(f.Content), Perm: 0o644}
	if f.Path == "" || f.Path[0] != '/' {
		return w, errors.New("path must be absolute")
	}
	if strings.ContainsRune(f.Path, 0) {
		return w, errors.New("path contains a NUL byte")
	}
	for _, e := range strings.Split(f.Path, "/") {
		if e == ".." {
			return w, errors.New("path contains ..")
		}
	}
	if len(w.Data) > MaxFileBytes {
		return w, fmt.Errorf("content exceeds the %d byte cap", MaxFileBytes)
	}
	if f.Permissions != nil {
		p, err := strconv.ParseUint(*f.Permissions, 8, 32)
		if err != nil || p > 0o777 {
			return w, fmt.Errorf("permissions %q: want octal 0000-0777", *f.Permissions)
		}
		w.Perm = uint32(p)
	}
	return w, nil
}
