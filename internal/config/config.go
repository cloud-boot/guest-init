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
// reads the environment, the file system or the clock.
//
// The bounded evaluator and the document schema live in
// github.com/cloud-boot/hcl2eval; this package adds the #guest-init header, the
// instance variables and the child-process protocol of guest-init.
//
// Reference: https://github.com/hashicorp/hcl/blob/main/hclsyntax/spec.md
package config

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/hcl2eval/pkg/hcl2eval"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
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
	MaxInput     = schema.MaxInput
	MaxFiles     = schema.MaxFiles
	MaxFileBytes = schema.MaxFileBytes
	MaxCommands  = schema.MaxCommands
	MaxUsers     = schema.MaxUsers
	MaxKeys      = schema.MaxKeys
	MaxArgs      = schema.MaxArgs
)

// The document types are the schema's.
type (
	// Config is a parsed, evaluated and validated document.
	Config = schema.Config
	// User names an existing account and the keys to authorise for it.
	User = schema.User
	// WriteFile is one file to create.
	WriteFile = schema.WriteFile
	// Command is one argv, executed directly (no shell).
	Command = schema.Command
	// Volume is an attached data volume to mount.
	Volume = schema.Volume
)

// ValidHostname, ValidUserName and ValidKey are the schema's validators.
var (
	ValidHostname = schema.ValidHostname
	ValidUserName = schema.ValidUserName
	ValidKey      = schema.ValidKey
)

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
	var doc schema.Document
	err := hcl2eval.Load(b, &doc, hcl2eval.Options{
		Filename:    Filename,
		ErrorPrefix: "config",
		Variables:   variables(d),
	})
	if err != nil {
		return nil, err
	}
	c, err := schema.Build(&doc)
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
		"meta": metaVal,
		"os":   cty.StringVal(runtime.GOOS),
	}
}
