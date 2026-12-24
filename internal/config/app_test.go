package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

var appDigest = "sha256:" + strings.Repeat("ab", 32)

// appDoc is a document with one app block named name and the given body, over
// defaults for image and runtime.
func appDoc(name, body string) []byte {
	if !strings.Contains(body, "image =") {
		body = "image = \"reg.example/demo/app@" + appDigest + "\"\n" + body
	}
	if !strings.Contains(body, "runtime =") {
		body = "runtime = \"wasm\"\n" + body
	}
	return []byte(hdr + "app \"" + name + "\" {\n" + body + "}\n")
}

func TestAppBlock(t *testing.T) {
	c, err := Parse(appDoc("web-1", `args = ["-a", "b"]
env = { N = "v" }
mirrors = ["https://mirror.example/pre", "http://127.0.0.1:5000", "http://[::1]:5000", "http://localhost"]
credentials_file = "/etc/guest-init/auth.json"
`), inst())
	if err != nil {
		t.Fatal(err)
	}
	want := []App{{
		Name: "web-1", Image: "reg.example/demo/app@" + appDigest, Runtime: "wasm",
		Args: []string{"-a", "b"}, Env: map[string]string{"N": "v"},
		Mirrors:         []string{"https://mirror.example/pre", "http://127.0.0.1:5000", "http://[::1]:5000", "http://localhost"},
		CredentialsFile: "/etc/guest-init/auth.json",
	}}
	if !reflect.DeepEqual(c.Apps, want) || c.CacheDir != DefaultCacheDir || c.CacheMaxBytes != DefaultCacheMaxBytes {
		t.Fatalf("%+v %q %d", c.Apps, c.CacheDir, c.CacheMaxBytes)
	}
	// What the evaluator child returns is validated again the same way.
	again, err := build(c.document())
	if err != nil || !reflect.DeepEqual(again, c) {
		t.Fatalf("%v\n%+v\n%+v", err, again, c)
	}
	iso, err := ParseIsolated(appDoc("a", ""), inst())
	if err != nil || len(iso.Apps) != 1 {
		t.Fatal(iso, err)
	}
}

func TestCacheSettings(t *testing.T) {
	doc := append(appDoc("a", ""), []byte("cache_dir = \"/srv/c\"\ncache_max_bytes = 1048576\n")...)
	c, err := Parse(doc, inst())
	if err != nil || c.CacheDir != "/srv/c" || c.CacheMaxBytes != 1<<20 {
		t.Fatal(c, err)
	}
	none, err := Parse([]byte(hdr), inst())
	if err != nil || none.CacheDir != "" || none.CacheMaxBytes != 0 || none.Apps != nil {
		t.Fatal(none, err)
	}
}

func TestAppRefusals(t *testing.T) {
	img := func(s string) []byte { return appDoc("a", fmt.Sprintf("image = %q\n", s)) }
	list := func(attr string, n int) []byte {
		return appDoc("a", attr+" = ["+strings.Repeat(`"https://m.example",`, n)+"]\n")
	}
	var env strings.Builder
	for i := range MaxEnv + 1 {
		fmt.Fprintf(&env, "K%d = \"\"\n", i)
	}
	var many strings.Builder
	many.WriteString(hdr)
	for i := range MaxApps + 1 {
		fmt.Fprintf(&many, "app \"a%d\" {\n image = \"reg.example/a@%s\"\n runtime = \"wasm\"\n}\n", i, appDigest)
	}
	twice := append(appDoc("a", ""), appDoc("a", "")[len(hdr):]...)
	with := func(extra string) []byte { return append(appDoc("a", ""), extra...) }
	for name, c := range map[string]struct {
		doc  []byte
		want string
	}{
		"tag only":             {img("reg.example/demo/app:v1"), "tag alone is refused"},
		"no tag, no digest":    {img("reg.example/demo/app"), "tag alone is refused"},
		"two @":                {img("u@reg.example/demo/app@" + appDigest), "tag alone is refused"},
		"bad digest":           {img("reg.example/demo/app@sha256:12"), "not a valid"},
		"no host":              {img("demo/app@" + appDigest), "registry host"},
		"native":               {appDoc("a", "runtime = \"native\"\n"), "not implemented"},
		"vmm":                  {appDoc("a", "runtime = \"vmm\"\n"), "not implemented"},
		"runtime":              {appDoc("a", "runtime = \"jvm\"\n"), "unknown runtime"},
		"empty name":           {appDoc("", ""), "bad name"},
		"dash name":            {appDoc("-a", ""), "bad name"},
		"underscore name":      {appDoc("_a", ""), "bad name"},
		"path name":            {appDoc("../a", ""), "bad name"},
		"long name":            {appDoc(strings.Repeat("a", 64), ""), "bad name"},
		"args":                 {appDoc("a", "args = ["+strings.Repeat(`"",`, MaxArgs+1)+"]\n"), "args: more than"},
		"env":                  {appDoc("a", "env = {\n"+env.String()+"}\n"), "env: more than"},
		"NUL arg":              {appDoc("a", `args = ["\u0000"]`+"\n"), "NUL"},
		"env name =":           {appDoc("a", `env = { "A=B" = "" }`+"\n"), "bad name or value"},
		"env name empty":       {appDoc("a", `env = { "" = "" }`+"\n"), "bad name or value"},
		"env value NUL":        {appDoc("a", `env = { A = "\u0000" }`+"\n"), "bad name or value"},
		"bytes":                {appDoc("a", `args = ["`+strings.Repeat("x", MaxArgBytes/2)+`"]`+"\n"+`env = { A = "`+strings.Repeat("y", MaxArgBytes/2)+`" }`+"\n"), "bytes"},
		"mirrors":              {list("mirrors", MaxMirrors+1), "mirrors: more than"},
		"mirror http":          {appDoc("a", `mirrors = ["http://m.example"]`+"\n"), "want https"},
		"mirror scheme":        {appDoc("a", `mirrors = ["ftp://localhost"]`+"\n"), "want https"},
		"mirror user":          {appDoc("a", `mirrors = ["https://u:s3cret@m.example"]`+"\n"), "credentials"},
		"mirror query":         {appDoc("a", `mirrors = ["https://m.example/?t=s3cret"]`+"\n"), "no query"},
		"mirror fragment":      {appDoc("a", `mirrors = ["https://m.example/#f"]`+"\n"), "no query"},
		"mirror relative":      {appDoc("a", `mirrors = ["m.example"]`+"\n"), "URL with a host"},
		"mirror long":          {appDoc("a", `mirrors = ["https://m.example/`+strings.Repeat("p", 512)+`"]`+"\n"), "URL with a host"},
		"relative secret":      {appDoc("a", `credentials_file = "auth.json"`+"\n"), "absolute"},
		"empty secret":         {appDoc("a", `credentials_file = ""`+"\n"), "absolute"},
		"inline secret":        {appDoc("a", `password = "s3cret"`+"\n"), "password"},
		"too many apps":        {[]byte(many.String()), "more than"},
		"twice":                {twice, "defined twice"},
		"relative cache":       {with("cache_dir = \"c\"\n"), "absolute"},
		"NUL cache":            {with(`cache_dir = "/a\u0000"` + "\n"), "absolute"},
		"small cache":          {with("cache_max_bytes = 1048575\n"), "between"},
		"huge cache":           {with("cache_max_bytes = 1099511627777\n"), "between"},
		"cache dir alone":      {[]byte(hdr + "cache_dir = \"/c\"\n"), "need an app block"},
		"cache size alone":     {[]byte(hdr + "cache_max_bytes = 2000000\n"), "need an app block"},
		"other blocks checked": {append(appDoc("a", ""), "run = [[]]\n"...), "run"},
	} {
		_, err := Parse(c.doc, inst())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
		// A refused image or mirror may hold a password: not repeated. The
		// HCL diagnostic of an unknown attribute names it, not its value.
		if err != nil && name != "inline secret" && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the error repeats a secret: %v", name, err)
		}
	}
}

// The bound on args and env is on their sum, at MaxArgBytes exactly.
func TestArgBytesBound(t *testing.T) {
	a := App{Name: "a", Image: "reg.example/a@" + appDigest, Runtime: RuntimeWasm,
		Args: []string{strings.Repeat("x", MaxArgBytes-3)}, Env: map[string]string{"K": "vv"}}
	if err := validApp(&a); err != nil {
		t.Fatalf("at the bound: %v", err)
	}
	a.Env["K"] = "vvv"
	if err := validApp(&a); err == nil || !strings.Contains(err.Error(), "args and env: more than") {
		t.Fatalf("above the bound: %v", err)
	}
}

func TestLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "localhost:1": true, "127.0.0.1": true, "127.9.9.9:80": true, "[::1]": true, "[::1]:5000": true,
		"10.0.0.1": false, "localhost.example": false, "example.com:443": false, "": false,
	} {
		if Loopback(host) != want {
			t.Errorf("Loopback(%q) = %v", host, !want)
		}
	}
}

func FuzzParseApps(f *testing.F) {
	f.Add(appDoc("a", ""))
	f.Add(appDoc("a", `mirrors = ["http://localhost:1"]`+"\nargs = [\"x\"]\nenv = { A = \"b\" }\n"))
	f.Add(append(appDoc("a", ""), "cache_dir = \"/c\"\ncache_max_bytes = 1048576\n"...))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 4096 {
			return
		}
		c, err := Parse(b, inst())
		if err != nil {
			return
		}
		if len(c.Apps) > MaxApps {
			t.Fatal("too many apps")
		}
		for _, a := range c.Apps {
			r, err := ParseImage(a.Image)
			if err != nil || r.Digest == "" || a.Runtime != RuntimeWasm || !validAppName(a.Name) {
				t.Fatalf("unsafe accepted: %+v", a)
			}
			for _, m := range a.Mirrors {
				if !strings.HasPrefix(m, "http") || strings.Contains(strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(m, "https://"), "http://"), "/", 2)[0], "@") {
					t.Fatalf("unsafe mirror: %q", m)
				}
			}
		}
		if len(c.Apps) > 0 && (!absolute(c.CacheDir) || c.CacheMaxBytes < minCacheBytes || c.CacheMaxBytes > maxCacheBytes) {
			t.Fatalf("unsafe cache: %q %d", c.CacheDir, c.CacheMaxBytes)
		}
	})
}
