package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-wasmcontainers/engine/image"

	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// The `app` block (EXPERIMENTAL). It is not in the shared schema of hcl2eval
// yet: guest-init decodes it beside the schema's own fields.

// Bounds of the app blocks.
const (
	MaxApps     = 16
	MaxEnv      = 256
	MaxArgBytes = 1 << 16 // args and env of one app, together
	MaxMirrors  = 8

	DefaultCacheDir      = "/var/cache/guest-init"
	DefaultCacheMaxBytes = int64(1) << 30
	minCacheBytes        = int64(1) << 20
	maxCacheBytes        = int64(1) << 40
)

// RuntimeWasm is the only implemented runtime.
const RuntimeWasm = "wasm"

// App is one validated `app "name" { ... }` block.
type App struct {
	Name            string
	Image           string // reg/repo@sha256:...
	Runtime         string
	Args            []string
	Env             map[string]string
	Mirrors         []string // base URLs tried before the registry
	CredentialsFile string
}

// Config is a parsed, evaluated and validated document: the schema's Config
// and the guest-init extensions.
type Config struct {
	schema.Config
	Apps          []App
	CacheDir      string // set when there are apps
	CacheMaxBytes int64
}

type appBlock struct {
	Name            string            `hcl:"name,label"`
	Image           string            `hcl:"image"`
	Runtime         string            `hcl:"runtime"`
	Args            []string          `hcl:"args,optional"`
	Env             map[string]string `hcl:"env,optional"`
	Mirrors         []string          `hcl:"mirrors,optional"`
	CredentialsFile *string           `hcl:"credentials_file,optional"`
}

// document is schema.Document plus the extensions; gohcl does not decode an
// embedded struct, so the schema's fields are repeated here.
type document struct {
	Hostname      *string            `hcl:"hostname,optional"`
	Users         []schema.UserBlock `hcl:"user,block"`
	Files         []schema.FileBlock `hcl:"file,block"`
	Run           [][]string         `hcl:"run,optional"`
	Apps          []appBlock         `hcl:"app,block"`
	CacheDir      *string            `hcl:"cache_dir,optional"`
	CacheMaxBytes *int64             `hcl:"cache_max_bytes,optional"`
}

func build(d *document) (*Config, error) {
	sc, err := schema.Build(&schema.Document{Hostname: d.Hostname, Users: d.Users, Files: d.Files, Run: d.Run})
	if err != nil {
		return nil, err
	}
	c := &Config{Config: *sc}
	if len(d.Apps) > MaxApps {
		return nil, fmt.Errorf("app: more than %d", MaxApps)
	}
	seen := map[string]bool{}
	for _, b := range d.Apps {
		a := App{Name: b.Name, Image: b.Image, Runtime: b.Runtime, Args: b.Args, Env: b.Env, Mirrors: b.Mirrors}
		if b.CredentialsFile != nil {
			a.CredentialsFile = *b.CredentialsFile
			if !absolute(a.CredentialsFile) {
				return nil, fmt.Errorf("app %q: credentials_file must be an absolute path", a.Name)
			}
		}
		if err := validApp(&a); err != nil {
			return nil, fmt.Errorf("app %q: %w", a.Name, err)
		}
		if seen[a.Name] {
			return nil, fmt.Errorf("app %q: defined twice", a.Name)
		}
		seen[a.Name] = true
		c.Apps = append(c.Apps, a)
	}
	if len(c.Apps) == 0 {
		if d.CacheDir != nil || d.CacheMaxBytes != nil {
			return nil, errors.New("cache_dir and cache_max_bytes need an app block")
		}
		return c, nil
	}
	c.CacheDir, c.CacheMaxBytes = DefaultCacheDir, DefaultCacheMaxBytes
	if d.CacheDir != nil {
		c.CacheDir = *d.CacheDir
	}
	if d.CacheMaxBytes != nil {
		c.CacheMaxBytes = *d.CacheMaxBytes
	}
	if !absolute(c.CacheDir) {
		return nil, errors.New("cache_dir must be an absolute path")
	}
	if c.CacheMaxBytes < minCacheBytes || c.CacheMaxBytes > maxCacheBytes {
		return nil, fmt.Errorf("cache_max_bytes must be between %d and %d", minCacheBytes, maxCacheBytes)
	}
	return c, nil
}

// document is the inverse of build, to validate again a result that crossed
// the trust boundary of the evaluator child.
func (c *Config) document() *document {
	s := c.Config.Document()
	d := &document{Hostname: s.Hostname, Users: s.Users, Files: s.Files, Run: s.Run}
	for _, a := range c.Apps {
		b := appBlock{Name: a.Name, Image: a.Image, Runtime: a.Runtime, Args: a.Args, Env: a.Env, Mirrors: a.Mirrors}
		if a.CredentialsFile != "" {
			b.CredentialsFile = &a.CredentialsFile
		}
		d.Apps = append(d.Apps, b)
	}
	if c.CacheDir != "" {
		d.CacheDir = &c.CacheDir
	}
	if c.CacheMaxBytes != 0 {
		d.CacheMaxBytes = &c.CacheMaxBytes
	}
	return d
}

func absolute(p string) bool {
	return !strings.ContainsRune(p, 0) && (path.IsAbs(p) || filepath.IsAbs(p))
}

func validAppName(n string) bool {
	if n == "" || len(n) > 63 || n[0] == '-' || n[0] == '_' {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func validApp(a *App) error {
	if !validAppName(a.Name) {
		return errors.New("bad name (letters, digits, - and _, at most 63)")
	}
	if _, err := ParseImage(a.Image); err != nil {
		return err
	}
	switch a.Runtime {
	case RuntimeWasm:
	case "native", "vmm":
		return fmt.Errorf("runtime %q is not implemented", a.Runtime)
	default:
		return fmt.Errorf("unknown runtime (only %q)", RuntimeWasm)
	}
	if len(a.Args) > MaxArgs {
		return fmt.Errorf("args: more than %d", MaxArgs)
	}
	if len(a.Env) > MaxEnv {
		return fmt.Errorf("env: more than %d", MaxEnv)
	}
	total := 0
	for _, s := range a.Args {
		if strings.ContainsRune(s, 0) {
			return errors.New("args: NUL byte")
		}
		total += len(s)
	}
	for k, v := range a.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return errors.New("env: bad name or value")
		}
		total += len(k) + len(v)
	}
	if total > MaxArgBytes {
		return fmt.Errorf("args and env: more than %d bytes", MaxArgBytes)
	}
	if len(a.Mirrors) > MaxMirrors {
		return fmt.Errorf("mirrors: more than %d", MaxMirrors)
	}
	for i, m := range a.Mirrors {
		if err := validMirror(m); err != nil {
			return fmt.Errorf("mirrors[%d]: %w", i, err)
		}
	}
	return nil
}

// ParseImage parses the image of an app: the registry host is explicit and the
// digest is mandatory. No error repeats a string that could hold a password.
func ParseImage(s string) (image.Reference, error) {
	var zero image.Reference
	if strings.Count(s, "@") != 1 {
		return zero, errors.New("image must be registry/repository@sha256:<digest> (a tag alone is refused)")
	}
	r, err := image.ParseReference(s)
	if err != nil {
		return zero, errors.New("image is not a valid registry/repository@sha256:<digest> reference")
	}
	if !strings.HasPrefix(s, r.Domain+"/") {
		return zero, errors.New("image must name its registry host")
	}
	return r, nil
}

// Loopback reports whether host (with or without a port) is this machine.
func Loopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validMirror accepts https://host[:port][/prefix]; plain http only for a
// loopback host.
func validMirror(m string) error {
	u, err := url.Parse(m)
	if err != nil || len(m) > 512 || u.Host == "" || u.Opaque != "" {
		return errors.New("not a URL with a host")
	}
	if u.User != nil {
		return errors.New("a URL must not carry credentials (use credentials_file)")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("a mirror URL has no query or fragment")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && Loopback(u.Host)) {
		return errors.New("want https (http only for a loopback host)")
	}
	return nil
}
