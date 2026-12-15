// Package cloudconfig parses a STRICT subset of #cloud-config.
//
// Supported keys: hostname, users (name, ssh_authorized_keys), write_files
// (path, content, permissions, encoding) and runcmd. Anything else -- an
// unknown key at any level, a second YAML document, a string where a list is
// expected -- is an error: a typo such as "ssh_authorised_keys" must fail
// loudly on first boot, not silently leave the machine unreachable.
package cloudconfig

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Header is the mandatory first line.
const Header = "#cloud-config"

// Caps bound what a document may ask for.
const (
	MaxInput     = 65535
	MaxFiles     = 64
	MaxFileBytes = 1 << 20
	MaxCommands  = 256
	MaxUsers     = 32
	MaxKeys      = 64
)

// Config is a parsed document.
type Config struct {
	Hostname   string      `yaml:"hostname"`
	Users      []User      `yaml:"users"`
	WriteFiles []WriteFile `yaml:"write_files"`
	RunCmd     []Command   `yaml:"runcmd"`
}

// User names an existing account and the keys to authorise for it.
type User struct {
	Name              string   `yaml:"name"`
	SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys"`
}

// WriteFile is one file to create. Content is already decoded.
type WriteFile struct {
	Path        string `yaml:"path"`
	Content     string `yaml:"content"`
	Permissions string `yaml:"permissions"`
	Encoding    string `yaml:"encoding"`

	Data []byte `yaml:"-"`
	Perm uint32 `yaml:"-"`
}

// Command is a runcmd entry: a shell string (run by /bin/sh -c, as
// cloud-init does) or an argv list (executed directly, no shell).
type Command struct {
	Shell string
	Argv  []string
}

// UnmarshalYAML accepts a scalar or a sequence of scalars.
func (c *Command) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag != "!!str" {
			return fmt.Errorf("line %d: runcmd entry must be a string, got %s", n.Line, n.Tag)
		}
		c.Shell = n.Value
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if e.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: runcmd argv entries must be scalars", e.Line)
			}
			c.Argv = append(c.Argv, e.Value)
		}
		if len(c.Argv) == 0 {
			return fmt.Errorf("line %d: empty runcmd argv", n.Line)
		}
	default:
		return fmt.Errorf("line %d: runcmd entry must be a string or a list", n.Line)
	}
	return nil
}

// Parse validates and decodes a #cloud-config document.
func Parse(b []byte) (*Config, error) {
	if len(b) > MaxInput {
		return nil, fmt.Errorf("cloud-config: %d bytes exceeds the %d cap", len(b), MaxInput)
	}
	if !HasHeader(b) {
		return nil, errors.New("cloud-config: first line must be #cloud-config")
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return &c, nil // header only
		}
		return nil, fmt.Errorf("cloud-config: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("cloud-config: more than one YAML document")
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("cloud-config: %w", err)
	}
	return &c, nil
}

// HasHeader reports whether b starts with the #cloud-config line.
func HasHeader(b []byte) bool {
	line, _, _ := bytes.Cut(b, []byte("\n"))
	return strings.TrimRight(string(line), " \t\r") == Header
}

func (c *Config) validate() error {
	if c.Hostname != "" {
		if err := ValidHostname(c.Hostname); err != nil {
			return fmt.Errorf("hostname: %w", err)
		}
	}
	if len(c.Users) > MaxUsers {
		return fmt.Errorf("users: more than %d", MaxUsers)
	}
	for i, u := range c.Users {
		if !ValidUserName(u.Name) {
			return fmt.Errorf("users[%d]: bad name %q", i, u.Name)
		}
		if len(u.SSHAuthorizedKeys) > MaxKeys {
			return fmt.Errorf("users[%d]: more than %d keys", i, MaxKeys)
		}
		for j, k := range u.SSHAuthorizedKeys {
			if err := ValidKey(k); err != nil {
				return fmt.Errorf("users[%d].ssh_authorized_keys[%d]: %w", i, j, err)
			}
		}
	}
	if len(c.WriteFiles) > MaxFiles {
		return fmt.Errorf("write_files: more than %d", MaxFiles)
	}
	for i := range c.WriteFiles {
		if err := c.WriteFiles[i].decode(); err != nil {
			return fmt.Errorf("write_files[%d]: %w", i, err)
		}
	}
	if len(c.RunCmd) > MaxCommands {
		return fmt.Errorf("runcmd: more than %d", MaxCommands)
	}
	return nil
}

func (w *WriteFile) decode() error {
	if w.Path == "" || w.Path[0] != '/' {
		return fmt.Errorf("path %q must be absolute", w.Path)
	}
	if strings.ContainsRune(w.Path, 0) {
		return errors.New("path contains a NUL byte")
	}
	for _, e := range strings.Split(w.Path, "/") {
		if e == ".." {
			return fmt.Errorf("path %q contains ..", w.Path)
		}
	}
	switch w.Encoding {
	case "", "text/plain", "text":
		w.Data = []byte(w.Content)
	case "b64", "base64":
		if len(w.Content) > MaxFileBytes*4/3+8 {
			return fmt.Errorf("content exceeds the %d byte cap", MaxFileBytes)
		}
		d, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(w.Content), ""))
		if err != nil {
			return fmt.Errorf("content: %w", err)
		}
		w.Data = d
	default:
		return fmt.Errorf("unsupported encoding %q", w.Encoding)
	}
	if len(w.Data) > MaxFileBytes {
		return fmt.Errorf("content exceeds the %d byte cap", MaxFileBytes)
	}
	w.Perm = 0o644
	if w.Permissions != "" {
		p, err := strconv.ParseUint(w.Permissions, 8, 32)
		if err != nil || p > 0o777 {
			return fmt.Errorf("permissions %q: want octal 0000-0777", w.Permissions)
		}
		w.Perm = uint32(p)
	}
	return nil
}

// ValidHostname checks RFC 1123 labels, at most 253 bytes overall.
func ValidHostname(h string) error {
	if h == "" || len(h) > 253 {
		return fmt.Errorf("bad length %d", len(h))
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("bad label in %q", h)
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return fmt.Errorf("bad character %q in %q", r, h)
			}
		}
	}
	return nil
}

// ValidUserName accepts the portable user name set.
func ValidUserName(n string) bool {
	if n == "" || len(n) > 32 || n[0] == '-' {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

var keyTypes = map[string]bool{
	"ssh-ed25519": true, "ssh-rsa": true, "ssh-dss": true,
	"ecdsa-sha2-nistp256": true, "ecdsa-sha2-nistp384": true, "ecdsa-sha2-nistp521": true,
	"sk-ssh-ed25519@openssh.com": true, "sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// ValidKey accepts exactly one authorized_keys line made of a known key type, a
// base64 blob and an optional comment. Options (command=, from=) are refused:
// a key that arrives from metadata must grant a plain login, nothing more, and
// a newline must not smuggle in a second line.
func ValidKey(k string) error {
	if len(k) > 16384 {
		return errors.New("key too long")
	}
	for _, r := range k {
		if r < 0x20 || r == 0x7f {
			return errors.New("key holds a control character")
		}
	}
	f := strings.Fields(k)
	if len(f) < 2 {
		return errors.New("key needs a type and a blob")
	}
	if !keyTypes[f[0]] {
		return fmt.Errorf("unsupported key type %q", f[0])
	}
	if _, err := base64.StdEncoding.DecodeString(f[1]); err != nil {
		return fmt.Errorf("key blob is not base64: %w", err)
	}
	return nil
}
