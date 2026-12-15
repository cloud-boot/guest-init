package cloudconfig

import (
	"encoding/base64"
	"strings"
	"testing"
)

const hdr = "#cloud-config\n"

func mustParse(t *testing.T, in string) *Config {
	t.Helper()
	c, err := Parse([]byte(in))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	return c
}

func mustRefuse(t *testing.T, in, want string) {
	t.Helper()
	_, err := Parse([]byte(in))
	if err == nil {
		t.Fatalf("accepted, want error containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func TestHeaderOnly(t *testing.T) {
	c, err := Parse([]byte(hdr))
	if err != nil || c == nil {
		t.Fatalf("header only: %v %v", c, err)
	}
	if c.Hostname != "" || len(c.Users) != 0 {
		t.Errorf("%+v", c)
	}
}

func TestRuncmdShapes(t *testing.T) {
	mustRefuse(t, hdr+"runcmd:\n  - 5\n", "must be a string")
	mustRefuse(t, hdr+"runcmd:\n  - []\n", "empty runcmd argv")
	mustRefuse(t, hdr+"runcmd:\n  - [a, [b]]\n", "must be scalars")
	mustRefuse(t, hdr+"runcmd:\n  - {a: b}\n", "string or a list")
}

func TestCountBoundaries(t *testing.T) {
	users := func(n int) string {
		return hdr + "users:\n" + strings.Repeat("  - name: u\n", n)
	}
	mustParse(t, users(MaxUsers))
	mustRefuse(t, users(MaxUsers+1), "users: more than")

	keys := func(n int) string {
		return hdr + "users:\n  - name: u\n    ssh_authorized_keys:\n" + strings.Repeat("      - "+goodKey+"\n", n)
	}
	mustParse(t, keys(MaxKeys))
	mustRefuse(t, keys(MaxKeys+1), "keys")

	files := func(n int) string {
		return hdr + "write_files:\n" + strings.Repeat("  - path: /x\n", n)
	}
	mustParse(t, files(MaxFiles))
	mustRefuse(t, files(MaxFiles+1), "write_files: more than")

	cmds := func(n int) string {
		return hdr + "runcmd:\n" + strings.Repeat("  - a\n", n)
	}
	mustParse(t, cmds(MaxCommands))
	mustRefuse(t, cmds(MaxCommands+1), "runcmd: more than")
}

func TestPathNUL(t *testing.T) {
	mustRefuse(t, hdr+"write_files:\n  - path: \"/x\\0y\"\n", "NUL")
}

func TestFileSizeCaps(t *testing.T) {
	// Parse is bounded by MaxInput, so the per-file caps are driven on decode.
	text := func(n int) error {
		w := WriteFile{Path: "/x", Content: strings.Repeat("a", n)}
		return w.decode()
	}
	if err := text(MaxFileBytes); err != nil {
		t.Errorf("text at the cap: %v", err)
	}
	if err := text(MaxFileBytes + 1); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Errorf("text over the cap: %v", err)
	}
	b64 := func(n int) error {
		w := WriteFile{Path: "/x", Encoding: "b64", Content: base64.StdEncoding.EncodeToString(make([]byte, n))}
		return w.decode()
	}
	if err := b64(MaxFileBytes); err != nil {
		t.Errorf("b64 at the cap: %v", err)
	}
	if err := b64(MaxFileBytes + 1); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Errorf("b64 over the cap: %v", err)
	}
	// The encoded length alone is refused before any decoding is tried.
	limit := MaxFileBytes*4/3 + 8
	w := WriteFile{Path: "/x", Encoding: "b64", Content: strings.Repeat("!", limit)}
	if err := w.decode(); err == nil || strings.Contains(err.Error(), "cap") {
		t.Errorf("at the encoded limit want a base64 error: %v", err)
	}
	w = WriteFile{Path: "/x", Encoding: "b64", Content: strings.Repeat("!", limit+1)}
	if err := w.decode(); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Errorf("over the encoded limit: %v", err)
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

func TestKeyLengthBoundary(t *testing.T) {
	k := "ssh-ed25519 " + strings.Repeat("A", 16384-len("ssh-ed25519 "))
	if len(k) != 16384 {
		t.Fatal(len(k))
	}
	if err := ValidKey(k); err != nil {
		t.Errorf("at the cap: %v", err)
	}
	if err := ValidKey(k + " "); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("over the cap: %v", err)
	}
}
