package config

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/datasource"
	"github.com/cloud-boot/hcl2eval/pkg/hcl2eval"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

const goodKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl user@host"

const hdr = "#guest-init\n"

func inst() *datasource.Data {
	return &datasource.Data{Meta: datasource.Meta{
		UUID: "11111111-2222-3333-4444-555555555555", Name: "web", Hostname: "web.novalocal",
		AvailZone: "az1", ProjectID: "proj", UserMetadata: map[string]string{"role": "db", "tier": "gold"},
	}}
}

func mustParse(t *testing.T, in string) *Config {
	t.Helper()
	c, err := Parse([]byte(in), inst())
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	return c
}

func mustRefuse(t *testing.T, in, want string) {
	t.Helper()
	var err error
	func() {
		// A refusal is an error, never a crash: a panic is a defect, reported as one.
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("Parse panicked instead of refusing: %v", r)
			}
		}()
		_, err = Parse([]byte(in), inst())
	}()
	if err == nil {
		t.Fatalf("accepted, want error containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func TestValidDocuments(t *testing.T) {
	cases := []struct {
		name, in string
		check    func(t *testing.T, c *Config)
	}{
		{"header only", hdr, func(t *testing.T, c *Config) {
			if c.Hostname != "" || len(c.Users) != 0 || len(c.WriteFiles) != 0 || len(c.RunCmd) != 0 {
				t.Errorf("%+v", c)
			}
		}},
		{"interpolation", hdr + `hostname = "${instance.name}-${meta.role}-${instance.availability_zone}"` + "\n", func(t *testing.T, c *Config) {
			if c.Hostname != "web-db-az1" {
				t.Error(c.Hostname)
			}
		}},
		{"all instance variables", hdr + `
file "/etc/vars" {
  content = "${instance.id}|${instance.name}|${instance.hostname}|${instance.availability_zone}|${instance.project_id}|${os}"
}`, func(t *testing.T, c *Config) {
			want := "11111111-2222-3333-4444-555555555555|web|web.novalocal|az1|proj|" + runtime.GOOS
			if string(c.WriteFiles[0].Data) != want {
				t.Error(string(c.WriteFiles[0].Data))
			}
		}},
		{"locals chain in any order", hdr + `
locals {
  c = "${local.b}-c"
  a = "a"
}
locals {
  b = "${local.a}-b"
}
hostname = local.c
`, func(t *testing.T, c *Config) {
			if c.Hostname != "a-b-c" {
				t.Error(c.Hostname)
			}
		}},
		{"local by index", hdr + "locals {\n a = \"x\"\n b = local[\"a\"]\n}\nhostname = local.b\n", func(t *testing.T, c *Config) {
			if c.Hostname != "x" {
				t.Error(c.Hostname)
			}
		}},
		{"functions", hdr + `
locals {
  parts = split(".", instance.hostname)
}
hostname = upper(element(local.parts, 0))
file "/etc/b64" { content = base64encode("hi") }
file "/etc/dec" { content = base64decode("aGk=") }
file "/etc/net" { content = "${cidrhost("10.0.0.0/24", 5)} ${cidrsubnet("10.0.0.0/16", 8, 3)} ${cidrnetmask("10.0.0.0/20")}" }
file "/etc/fmt" { content = format("%s-%03d", "n", 7) }
file "/etc/json" { content = jsonencode({a = [1, 2]}) }
file "/etc/jd" { content = jsondecode("{\"k\":\"v\"}").k }
file "/etc/rx" { content = regex("[0-9]+", "ab123c") }
file "/etc/csv" { content = csvdecode("a,b\n1,2")[0].b }
file "/etc/fl" { content = join(",", formatlist("x%s", ["1", "2"])) }
file "/etc/lk" { content = lookup(meta, "tier", "none") }
file "/etc/lk2" { content = lookup(meta, "absent", "none") }
file "/etc/ra" { content = length(regexall("a", "banana")) }
`, func(t *testing.T, c *Config) {
			want := map[string]string{
				"/etc/b64": "aGk=", "/etc/dec": "hi", "/etc/net": "10.0.0.5 10.0.3.0/24 255.255.240.0",
				"/etc/fmt": "n-007", "/etc/json": `{"a":[1,2]}`, "/etc/jd": "v", "/etc/rx": "123",
				"/etc/csv": "2", "/etc/fl": "x1,x2", "/etc/lk": "gold", "/etc/lk2": "none", "/etc/ra": "3",
			}
			if c.Hostname != "WEB" {
				t.Error(c.Hostname)
			}
			for _, w := range c.WriteFiles {
				if want[w.Path] != string(w.Data) {
					t.Errorf("%s = %q, want %q", w.Path, w.Data, want[w.Path])
				}
				delete(want, w.Path)
			}
			if len(want) != 0 {
				t.Errorf("missing %v", want)
			}
		}},
		{"heredoc with interpolation", hdr + "file \"/etc/h\" {\n  content = <<-EOT\n    host ${instance.name}\n      keep\n    EOT\n}\n", func(t *testing.T, c *Config) {
			if string(c.WriteFiles[0].Data) != "host web\n  keep\n" {
				t.Errorf("%q", c.WriteFiles[0].Data)
			}
		}},
		{"plain heredoc", hdr + "file \"/x\" {\n  content = <<EOT\nline ${os}\nEOT\n}\n", func(t *testing.T, c *Config) {
			if string(c.WriteFiles[0].Data) != "line "+runtime.GOOS+"\n" {
				t.Errorf("%q", c.WriteFiles[0].Data)
			}
		}},
		{"escaped interpolation stays literal", hdr + "file \"/q\" { content = \"cost $${HOME} and %%{ if }\" }\nfile \"/h\" {\n  content = <<EOT\n$${literal} ${os}\nEOT\n}\n", func(t *testing.T, c *Config) {
			if string(c.WriteFiles[0].Data) != "cost ${HOME} and %{ if }" {
				t.Errorf("%q", c.WriteFiles[0].Data)
			}
			if string(c.WriteFiles[1].Data) != "${literal} "+runtime.GOOS+"\n" {
				t.Errorf("%q", c.WriteFiles[1].Data)
			}
		}},
		{"directives and comments", hdr + "# c\n// c\n/* c */\nfile \"/d\" { content = \"%{ if strlen(os) == 0 }no%{ else }yes%{ endif }\" }\n", func(t *testing.T, c *Config) {
			if string(c.WriteFiles[0].Data) != "yes" {
				t.Errorf("%q", c.WriteFiles[0].Data)
			}
		}},
		{"users files run", hdr + `
user "openbsd" { ssh_authorized_keys = ["` + goodKey + `"] }
user "root" {}
file "/etc/motd" {
  content     = "hello"
  permissions = "0600"
}
file "/etc/plain" { content = "x" }
run = [["echo", "hi"], ["touch", "/x"]]
`, func(t *testing.T, c *Config) {
			if len(c.Users) != 2 || c.Users[0].Name != "openbsd" || len(c.Users[0].SSHAuthorizedKeys) != 1 {
				t.Errorf("%+v", c.Users)
			}
			if c.WriteFiles[0].Perm != 0o600 || c.WriteFiles[1].Perm != 0o644 {
				t.Errorf("%+v", c.WriteFiles)
			}
			if len(c.RunCmd) != 2 || c.RunCmd[0].Argv[0] != "echo" || c.RunCmd[1].Argv[1] != "/x" {
				t.Errorf("%+v", c.RunCmd)
			}
		}},
		{"run built from a local", hdr + "locals { pkg = \"vim\" }\nrun = [[\"pkg_add\", local.pkg]]\n", func(t *testing.T, c *Config) {
			if c.RunCmd[0].Argv[1] != "vim" {
				t.Error(c.RunCmd)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.check(t, mustParse(t, tc.in)) })
	}
}

func TestMissingValuesAreEmptyNeverUnknown(t *testing.T) {
	c, err := Parse([]byte(hdr+"hostname = \"a${length(meta)}${instance.id}${instance.name}x\"\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Hostname != "a0x" {
		t.Error(c.Hostname)
	}
	c, err = Parse([]byte(hdr+"hostname = \"h${lookup(meta, \"k\", \"d\")}\"\n"), &datasource.Data{})
	if err != nil || c.Hostname != "hd" {
		t.Fatal(c, err)
	}
}

func TestDeterministic(t *testing.T) {
	in := hdr + "locals {\n a = \"${meta.role}\"\n b = \"${local.a}x\"\n}\nhostname = local.b\n"
	first := mustParse(t, in)
	for i := 0; i < 20; i++ {
		if got := mustParse(t, in); got.Hostname != first.Hostname {
			t.Fatal("not deterministic")
		}
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"no header", "hostname = \"a\"\n", "first line must be #guest-init"},
		{"unknown attribute", hdr + "hostnme = \"a\"\n", "user-data:2:1"},
		{"unknown attribute text", hdr + "hostnme = \"a\"\n", "Unsupported argument"},
		{"unknown block", hdr + "package \"vim\" {}\n", "Unsupported block type"},
		{"unknown nested attribute", hdr + "user \"a\" {\n  sudo = true\n}\n", "user-data:3:3"},
		{"yaml style key", hdr + "runcmd = [[\"a\"]]\n", "Unsupported argument"},
		{"encoding dropped", hdr + "file \"/x\" {\n content = \"a\"\n encoding = \"b64\"\n}\n", "Unsupported argument"},
		{"locals cycle", hdr + "locals {\n a = local.b\n b = local.a\n}\n", "a -> b -> a"},
		{"locals self cycle", hdr + "locals {\n a = \"${local.a}\"\n}\n", "Cycle in locals"},
		{"locals three cycle", hdr + "locals {\n a = local.b\n b = local.c\n c = local.a\n}\n", "Cycle in locals"},
		{"unknown local", hdr + "locals {\n a = local.zz\n}\n", "local.zz is not defined"},
		{"unknown local in body", hdr + "hostname = local.zz\n", "Unsupported attribute"},
		{"bare local", hdr + "locals {\n a = local\n}\n", "write local.NAME"},
		{"duplicate local", hdr + "locals {\n a = \"x\"\n}\nlocals {\n a = \"y\"\n}\n", "Duplicate local"},
		{"unknown variable", hdr + "hostname = foo.bar\n", "foo"},
		{"env", hdr + "hostname = env(\"HOME\")\n", "unknown function"},
		{"file", hdr + "file \"/x\" { content = file(\"/etc/passwd\") }\n", "unknown function"},
		{"templatefile", hdr + "file \"/x\" { content = templatefile(\"/a\", {}) }\n", "unknown function"},
		{"timestamp", hdr + "hostname = timestamp()\n", "unknown function"},
		{"uuid", hdr + "hostname = uuid()\n", "unknown function"},
		{"bad hostname", hdr + "hostname = \"a;rm -rf /\"\n", "hostname"},
		{"hostname type", hdr + "hostname = [\"a\"]\n", "string required"},
		{"relative path", hdr + "file \"etc/x\" { content = \"a\" }\n", "must be absolute"},
		{"dotdot path", hdr + "file \"/etc/../../x\" { content = \"a\" }\n", "contains .."},
		{"NUL path", hdr + "file \"/x\\u0000y\" { content = \"a\" }\n", "NUL"},
		{"bad perm", hdr + "file \"/x\" {\n content = \"a\"\n permissions = \"4755\"\n}\n", "want octal"},
		{"perm not octal", hdr + "file \"/x\" {\n content = \"a\"\n permissions = \"abc\"\n}\n", "want octal"},
		{"missing content", hdr + "file \"/x\" {}\n", "content"},
		{"duplicate file", hdr + "file \"/x\" { content = \"a\" }\nfile \"/x\" { content = \"b\" }\n", "defined twice"},
		{"duplicate user", hdr + "user \"a\" {}\nuser \"a\" {}\n", "defined twice"},
		{"bad user", hdr + "user \"a b\" {}\n", "bad name"},
		{"key with option", hdr + "user \"a\" { ssh_authorized_keys = [\"command=\\\"x\\\" " + goodKey + "\"] }\n", "unsupported key type"},
		{"run string", hdr + "run = [\"echo hi\"]\n", "list of string required"},
		{"run empty argv", hdr + "run = [[]]\n", "1..1024 arguments"},
		{"run empty program", hdr + "run = [[\"\"]]\n", "empty program name"},
		{"locals with a label", hdr + "locals \"x\" {\n a = 1\n}\n", "Extraneous label"},
		{"locals with a nested block", hdr + "locals {\n a = 1\n b {\n }\n}\n", "Unexpected"},
		{"local that fails to evaluate", hdr + "locals {\n a = nosuchfn()\n}\nhostname = \"h\"\n", "unknown function"},
		{"syntax", hdr + "hostname = \n", "user-data:2"},
		{"unterminated string", hdr + "hostname = \"abc\n", "user-data:2"},
		{"bad base64", hdr + "hostname = base64decode(\"!!\")\n", "base64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { mustRefuse(t, tc.in, tc.want) })
	}
}

// TestVolumeBlocksRefusedUntilMounted holds hcl2eval back. From v0.3.0 the
// schema accepts volume blocks, and nothing in this agent mounts one: with that
// version alone the block would be dropped without a word, and files meant for
// the data disk would land on the system disk. The change that mounts volumes
// replaces this test.
func TestVolumeBlocksRefusedUntilMounted(t *testing.T) {
	mustRefuse(t, hdr+"volume \"data\" {\n  size  = \"20G\"\n  mount = \"/data\"\n}\n", "Unsupported block type")
}

func TestLegacyCloudConfigRefused(t *testing.T) {
	for _, in := range []string{"#cloud-config\nhostname: a\n", "#cloud-config\r\n", "#cloud-config  \nx: 1"} {
		_, err := Parse([]byte(in), inst())
		if !errors.Is(err, ErrLegacy) {
			t.Errorf("%q: %v", in, err)
		}
		if !IsLegacy([]byte(in)) || HasHeader([]byte(in)) {
			t.Errorf("detection of %q", in)
		}
	}
	if err := ErrLegacy.Error(); !strings.Contains(err, "#guest-init") || !strings.Contains(err, "HCL") {
		t.Error(err)
	}
	if HasHeader([]byte("#guest-initx\n")) || IsLegacy([]byte("# cloud-config\n")) {
		t.Error("prefix match")
	}
}

func TestOversizeInput(t *testing.T) {
	ok := hdr + strings.Repeat("#", MaxInput-len(hdr))
	if len(ok) != MaxInput {
		t.Fatal(len(ok))
	}
	mustParse(t, ok)
	mustRefuse(t, ok+"#", "exceeds the")
}

func TestCountBoundaries(t *testing.T) {
	users := func(n int) string {
		var b strings.Builder
		b.WriteString(hdr)
		for i := 0; i < n; i++ {
			b.WriteString("user \"u" + strings.Repeat("a", i) + "\" {}\n")
		}
		return b.String()
	}
	mustParse(t, users(MaxUsers))
	mustRefuse(t, users(MaxUsers+1), "user: more than")

	keys := func(n int) string {
		return hdr + "user \"u\" { ssh_authorized_keys = [" + strings.Repeat("\""+goodKey+"\",", n) + "] }\n"
	}
	mustParse(t, keys(MaxKeys))
	mustRefuse(t, keys(MaxKeys+1), "keys")

	files := func(n int) string {
		var b strings.Builder
		b.WriteString(hdr)
		for i := 0; i < n; i++ {
			b.WriteString("file \"/x" + strings.Repeat("a", i) + "\" { content = \"\" }\n")
		}
		return b.String()
	}
	mustParse(t, files(MaxFiles))
	mustRefuse(t, files(MaxFiles+1), "file: more than")

	cmds := func(n int) string { return hdr + "run = [" + strings.Repeat("[\"a\"],", n) + "]\n" }
	mustParse(t, cmds(MaxCommands))
	mustRefuse(t, cmds(MaxCommands+1), "run: more than")

	args := func(n int) string { return hdr + "run = [[\"a\"," + strings.Repeat("\"b\",", n-1) + "]]\n" }
	mustParse(t, args(MaxArgs))
	mustRefuse(t, args(MaxArgs+1), "arguments")
}

func TestFileSizeCap(t *testing.T) {
	text := func(n int) error {
		_, err := schema.Build(&schema.Document{Files: []schema.FileBlock{{Path: "/x", Content: strings.Repeat("a", n)}}})
		return err
	}
	if err := text(MaxFileBytes); err != nil {
		t.Errorf("at the cap: %v", err)
	}
	if err := text(MaxFileBytes + 1); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Errorf("over the cap: %v", err)
	}
}

// An expression can build content larger than the input: the cap applies to
// the evaluated value.
func TestFileSizeCapAppliesAfterEvaluation(t *testing.T) {
	in := hdr + "locals {\n  a = \"" + strings.Repeat("a", 60000) + "\"\n  s = \"" + strings.Repeat("${local.a}", 19) + "\"\n}\nfile \"/big\" { content = local.s }\n"
	mustRefuse(t, in, "byte cap")
}

func TestPermissionsBounds(t *testing.T) {
	for _, p := range []string{"0000", "0777", "644", "0"} {
		if _, err := schema.Build(&schema.Document{Files: []schema.FileBlock{{Path: "/x", Permissions: &p}}}); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"1000", "0778", "", "-1", "0o644"} {
		if _, err := schema.Build(&schema.Document{Files: []schema.FileBlock{{Path: "/x", Permissions: &p}}}); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestHostnameBounds(t *testing.T) {
	l63 := strings.Repeat("a", 63)
	h253 := l63 + "." + l63 + "." + l63 + "." + strings.Repeat("a", 61)
	h254 := h253 + "a"
	if len(h253) != 253 || len(h254) != 254 {
		t.Fatalf("fixture %d %d", len(h253), len(h254))
	}
	if err := ValidHostname(h253); err != nil {
		t.Errorf("253: %v", err)
	}
	if err := ValidHostname(h254); err == nil || !strings.Contains(err.Error(), "length") {
		t.Errorf("254: %v", err)
	}
	if err := ValidHostname(""); err == nil || !strings.Contains(err.Error(), "length") {
		t.Errorf("empty: %v", err)
	}
	if err := ValidHostname("a."); err != nil {
		t.Errorf("trailing dot: %v", err)
	}
	if err := ValidHostname(l63); err != nil {
		t.Errorf("63 label: %v", err)
	}
	bad := []string{"a..b", ".a", "a..", "-a", "a-", "-", "a.-b", "a-.b", strings.Repeat("a", 64), "a." + strings.Repeat("b", 64)}
	for _, h := range bad {
		if err := ValidHostname(h); err == nil || !strings.Contains(err.Error(), "bad label") {
			t.Errorf("%q: %v", h, err)
		}
	}
	if err := ValidHostname("a_b"); err == nil || !strings.Contains(err.Error(), "bad character") {
		t.Errorf("underscore: %v", err)
	}
}

func TestUserNameBounds(t *testing.T) {
	for _, n := range []string{"a", strings.Repeat("a", 32), "a-b", "a_b.c", "A9"} {
		if !ValidUserName(n) {
			t.Errorf("refused %q", n)
		}
	}
	for _, n := range []string{"", strings.Repeat("a", 33), "-a", "a b", "a/b"} {
		if ValidUserName(n) {
			t.Errorf("accepted %q", n)
		}
	}
}

func TestValidKey(t *testing.T) {
	if err := ValidKey(goodKey); err != nil {
		t.Error(err)
	}
	for _, k := range []string{"", "ssh-ed25519", goodKey + "\nssh-rsa AAAA", "rsa-foo AAAA x", "ssh-ed25519 !!!"} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("ValidKey(%q) panicked: %v", k, r)
				}
			}()
			if ValidKey(k) == nil {
				t.Errorf("accepted %q", k)
			}
		}()
	}
	k := "ssh-ed25519 " + strings.Repeat("A", 16384-len("ssh-ed25519 "))
	if err := ValidKey(k); err != nil {
		t.Errorf("at the cap: %v", err)
	}
	if err := ValidKey(k + " "); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("over the cap: %v", err)
	}
	if err := ValidKey("ssh-ed25519 AAAA\x00"); err == nil || !strings.Contains(err.Error(), "control") {
		t.Errorf("control: %v", err)
	}
}

func TestFunctionTableHasNoImpureFunction(t *testing.T) {
	for _, n := range []string{"env", "file", "templatefile", "timestamp", "uuid", "bcrypt", "md5", "sha256", "fileexists", "abspath"} {
		if _, ok := hcl2eval.Functions()[n]; ok {
			t.Errorf("%s must not exist", n)
		}
	}
	for _, n := range []string{"base64encode", "base64decode", "cidrhost", "cidrsubnet", "cidrnetmask", "format", "formatlist", "regex", "regexall", "jsonencode", "jsondecode", "csvdecode", "upper", "merge"} {
		if _, ok := hcl2eval.Functions()[n]; !ok {
			t.Errorf("%s missing", n)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(hdr))
	f.Add([]byte(hdr + "hostname = \"a-${instance.name}\"\n"))
	f.Add([]byte(hdr + "locals {\n a = local.b\n b = local.a\n}\n"))
	f.Add([]byte(hdr + "file \"/x\" {\n content = <<-EOT\n  ${os} $${x}\n  EOT\n}\nrun = [[\"a\", \"b\"]]\n"))
	f.Add([]byte(hdr + "user \"u\" { ssh_authorized_keys = [\"" + goodKey + "\"] }\n"))
	f.Add([]byte("#cloud-config\nhostname: a\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 4096 {
			return // keep nested-loop expressions from stalling the fuzzer
		}
		c, err := Parse(b, inst())
		if err != nil {
			return
		}
		for _, w := range c.WriteFiles {
			dotdot := false
			for _, el := range strings.Split(w.Path, "/") {
				if el == ".." {
					dotdot = true
				}
			}
			if !strings.HasPrefix(w.Path, "/") || dotdot || w.Perm > 0o777 || len(w.Data) > MaxFileBytes {
				t.Fatalf("unsafe accepted: %+v", w)
			}
		}
		for _, cmd := range c.RunCmd {
			if len(cmd.Argv) == 0 || cmd.Argv[0] == "" {
				t.Fatalf("bad argv accepted: %+v", cmd)
			}
		}
	})
}
