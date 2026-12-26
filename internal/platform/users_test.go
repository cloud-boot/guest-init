// The operations are OpenBSD's. Not built on Windows, where internal/confine
// imports this package and so cannot be imported by its tests.

//go:build !windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/confine"
)

const stars = "*************"

type fakeHost struct {
	Host
	t     *testing.T
	dir   string
	calls []string
	logs  []string
	// fail makes the named program fail; silent makes useradd and usermod
	// succeed without touching the groups, as they do after a warning.
	fail   string
	silent bool
}

func newHost(t *testing.T) *fakeHost {
	t.Helper()
	f := &fakeHost{t: t, dir: t.TempDir()}
	f.put("etc/passwd", "root:*:0:0:Charlie:/root:/bin/ksh\nold:*:1000:1000:Old:/home/old:/bin/ksh\ntoor:*:0:0::/root:/bin/sh\n")
	f.put("etc/group", "wheel:*:0:root\noperator:*:5:root\nold:*:1000:\nlone:*:1001:\n")
	f.put("etc/shells", "# shells\n/bin/sh\n/bin/ksh\n/bin/gone\n/bin\n")
	f.put("bin/sh", "")
	f.put("bin/ksh", "")
	r, err := confine.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	f.Host = Host{Root: r, Run: f.run, Live: true, Logf: func(s string, a ...any) { f.logs = append(f.logs, fmt.Sprintf(s, a...)) }}
	return f
}

func (f *fakeHost) put(p, s string) {
	f.t.Helper()
	full := filepath.Join(f.dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) get(p string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, p))
	if errors.Is(err, os.ErrNotExist) {
		return "<absent>"
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fakeHost) run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if path.Base(name) == f.fail {
		return errors.New("boom")
	}
	if name != "/usr/sbin/useradd" && name != "/usr/sbin/usermod" {
		return nil
	}
	user := args[len(args)-1]
	if name == "/usr/sbin/useradd" {
		f.put("etc/passwd", f.get("etc/passwd")+user+":*:2000:2000::/home/"+user+":/bin/ksh\n")
	}
	if i := slices.Index(args, "-G"); i >= 0 && !f.silent {
		g := f.get("etc/group")
		for _, n := range strings.Split(args[i+1], ",") {
			g += n + ":*:" + map[string]string{"wheel": "0", "operator": "5", "lone": "1001"}[n] + ":" + user + "\n"
		}
		f.put("etc/group", g)
	}
	return nil
}

func TestEnsureCreates(t *testing.T) {
	for _, c := range []struct {
		a    Account
		want string
	}{
		{Account{Name: "new"}, "/usr/sbin/useradd -m -p " + stars + " -- new"},
		{Account{Name: "new", Groups: []string{"wheel", "operator"}, Shell: "/bin/sh"}, "/usr/sbin/useradd -m -p " + stars + " -G wheel,operator -s /bin/sh -- new"},
	} {
		f := newHost(t)
		if err := OpenBSDUsers().Ensure(context.Background(), f.Host, c.a); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.calls, []string{c.want}) {
			t.Errorf("calls = %q, want %q", f.calls, c.want)
		}
		// A second time changes nothing.
		f.calls = nil
		if err := OpenBSDUsers().Ensure(context.Background(), f.Host, c.a); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 0 {
			t.Errorf("second run: %q", f.calls)
		}
	}
}

// Every refusal comes before any program runs.
func TestEnsureRefuses(t *testing.T) {
	many := make([]string, obsdMaxGroups+1)
	for i := range many {
		many[i] = "wheel"
	}
	for name, c := range map[string]struct {
		a    Account
		want string
	}{
		"long name":      {Account{Name: strings.Repeat("a", 32)}, "longer than 31"},
		"many groups":    {Account{Name: "new", Groups: many}, "more than 14"},
		"missing group":  {Account{Name: "new", Groups: []string{"wheel", "nope"}}, `group "nope" does not exist`},
		"unlisted shell": {Account{Name: "new", Shell: "/bin/zsh"}, "not listed"},
		"absent shell":   {Account{Name: "new", Shell: "/bin/gone"}, "shell /bin/gone"},
		"shell dir":      {Account{Name: "new", Shell: "/bin"}, "is a directory"},
		"group exists":   {Account{Name: "lone"}, `a group "lone" exists`},
		"uid 0":          {Account{Name: "toor"}, "uid 0"},
		"root":           {Account{Name: "root", Groups: []string{"operator"}}, "uid 0"},
	} {
		f := newHost(t)
		err := OpenBSDUsers().Ensure(context.Background(), f.Host, c.a)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: ran %q", name, f.calls)
		}
	}
	// The limits themselves are accepted.
	f := newHost(t)
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: strings.Repeat("a", 31), Groups: many[:14]}); err != nil {
		t.Error(err)
	}
}

func TestEnsureUnreadable(t *testing.T) {
	for _, p := range []string{"etc/passwd", "etc/group", "etc/shells"} {
		f := newHost(t)
		os.Remove(filepath.Join(f.dir, p))
		if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "new", Shell: "/bin/sh"}); err == nil || len(f.calls) != 0 {
			t.Errorf("without %s: err = %v, calls = %q", p, err, f.calls)
		}
	}
	f := newHost(t)
	f.put("etc/passwd", "bad:*:x:1:::/bin/sh\n")
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "bad"}); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("err = %v", err)
	}
}

func TestEnsureExisting(t *testing.T) {
	f := newHost(t)
	a := Account{Name: "old", Groups: []string{"wheel", "old"}, Shell: "/bin/sh"}
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, a); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/usr/sbin/usermod -G wheel -- old"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	if len(f.logs) != 2 || !strings.Contains(f.logs[0], "which is kept") || !strings.Contains(f.logs[1], "old: the account already exists (uid ") {
		t.Errorf("logs = %q", f.logs)
	}
	// Said too when there is nothing to change.
	f.calls, f.logs = nil, nil
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "old"}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || len(f.logs) != 1 || !strings.Contains(f.logs[0], "adopted") {
		t.Errorf("calls = %q, logs = %q", f.calls, f.logs)
	}
}

// A marker edited by hand leaves the file alone, rather than the old rules in
// force beside a new block; blanks at the end of a marker are tolerated.
func TestDoasEditedMarker(t *testing.T) {
	ctx := context.Background()
	doas := OpenBSDUsers().Doas
	old := `permit nopass "gone"` + "\n"
	for name, conf := range map[string]string{
		"begin reworded": "# BEGIN guest-init (mine)\n" + old + doasEnd + "\n",
		"begin indented": "  " + doasBegin + "\n" + old + doasEnd + "\n",
		"begin no space": "#begin guest-init\n" + old,
		"end reworded":   doasBegin + "\n" + old + "# END guest-init.\n" + own + doasEnd + "\n",
		"end alone":      old + doasEnd + "\n",
		"two blanks":     "# BEGIN  guest-init\n" + old,
		"two hashes":     "## BEGIN guest-init\n" + old,
		"spaced hashes":  "# #\tEND\tguest-init\n" + old,
	} {
		f := newHost(t)
		f.put("etc/doas.conf", conf)
		if err := doas(ctx, f.Host, []string{"alice"}); err == nil || !strings.Contains(err.Error(), "guest-init") || f.get("etc/doas.conf") != conf || len(f.calls) != 0 {
			t.Errorf("%s: err = %v, conf = %q", name, err, f.get("etc/doas.conf"))
		}
	}
	f := newHost(t)
	f.put("etc/doas.conf", own+doasBegin+" \r\n"+old+doasEnd+"\t\r\n")
	if err := doas(ctx, f.Host, []string{"alice"}); err != nil || f.get("etc/doas.conf") != own+block("alice") {
		t.Errorf("trailing blanks: %v %q", err, f.get("etc/doas.conf"))
	}
}

func TestEnsureProgramFails(t *testing.T) {
	for prog, a := range map[string]Account{
		"useradd": {Name: "new"},
		"usermod": {Name: "old", Groups: []string{"wheel"}},
	} {
		f := newHost(t)
		f.fail = prog
		if err := OpenBSDUsers().Ensure(context.Background(), f.Host, a); err == nil || !strings.HasPrefix(err.Error(), prog+":") {
			t.Errorf("%s: err = %v", prog, err)
		}
	}
}

// useradd and usermod exit 0 after leaving a group out.
func TestEnsureVerifies(t *testing.T) {
	for _, name := range []string{"new", "old"} {
		f := newHost(t)
		f.silent = true
		a := Account{Name: name, Groups: []string{"wheel"}}
		if err := OpenBSDUsers().Ensure(context.Background(), f.Host, a); err == nil || !strings.Contains(err.Error(), "not in group(s) wheel") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Nothing ran, so nothing to read back.
	f := newHost(t)
	f.Live = false
	f.Run = func(context.Context, string, ...string) error { return nil }
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "new"}); err != nil {
		t.Error(err)
	}
	f.Live = true
	if err := OpenBSDUsers().Ensure(context.Background(), f.Host, Account{Name: "new"}); err == nil || !strings.Contains(err.Error(), "not in /etc/passwd") {
		t.Errorf("err = %v", err)
	}
}

const own = "permit persist :wheel\ndeny alice\n"

func block(names ...string) string {
	s := doasBegin + "\n"
	for _, n := range names {
		s += `permit nopass "` + n + `"` + "\n"
	}
	return s + doasEnd + "\n"
}

func TestDoas(t *testing.T) {
	ctx := context.Background()
	doas := OpenBSDUsers().Doas

	f := newHost(t)
	if err := doas(ctx, f.Host, nil); err != nil || f.get("etc/doas.conf") != "<absent>" || len(f.calls) != 0 {
		t.Fatalf("no names, no file: %v %q %q", err, f.get("etc/doas.conf"), f.calls)
	}
	if err := doas(ctx, f.Host, []string{"bob", "alice"}); err != nil {
		t.Fatal(err)
	}
	if got := f.get("etc/doas.conf"); got != block("alice", "bob") {
		t.Errorf("new file = %q", got)
	}
	if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "/usr/bin/doas -C ") || !strings.HasSuffix(f.calls[0], "doas.conf.guest-init") {
		t.Errorf("calls = %q", f.calls)
	}

	// Rules of others are kept, the block goes after them.
	f = newHost(t)
	f.put("etc/doas.conf", strings.TrimSuffix(own, "\n"))
	if err := doas(ctx, f.Host, []string{"alice"}); err != nil {
		t.Fatal(err)
	}
	if got := f.get("etc/doas.conf"); got != own+block("alice") {
		t.Errorf("appended = %q", got)
	}
	if fi, err := os.Stat(filepath.Join(f.dir, "etc/doas.conf")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
	f.calls = nil
	if err := doas(ctx, f.Host, []string{"alice"}); err != nil || len(f.calls) != 0 {
		t.Errorf("second run: %v %q", err, f.calls)
	}
	// A rule added after the block ends up before it: the block stays last.
	f.put("etc/doas.conf", block("alice")+own)
	if err := doas(ctx, f.Host, []string{"alice"}); err != nil || f.get("etc/doas.conf") != own+block("alice") {
		t.Errorf("moved: %v %q", err, f.get("etc/doas.conf"))
	}
	if err := doas(ctx, f.Host, nil); err != nil || f.get("etc/doas.conf") != own {
		t.Errorf("removed: %v %q", err, f.get("etc/doas.conf"))
	}
}

func TestDoasRefuses(t *testing.T) {
	ctx := context.Background()
	doas := OpenBSDUsers().Doas
	for name, conf := range map[string]string{
		"unterminated": own + doasBegin + "\npermit nopass x\n",
		"twice":        doasBegin + "\n" + doasBegin + "\n" + doasEnd + "\n",
	} {
		f := newHost(t)
		f.put("etc/doas.conf", conf)
		if err := doas(ctx, f.Host, []string{"alice"}); err == nil || f.get("etc/doas.conf") != conf || len(f.calls) != 0 {
			t.Errorf("%s: err = %v, conf = %q", name, err, f.get("etc/doas.conf"))
		}
	}
	// A new file doas(1) refuses never becomes the live one.
	f := newHost(t)
	f.put("etc/doas.conf", own)
	f.fail = "doas"
	if err := doas(ctx, f.Host, []string{"alice"}); err == nil || f.get("etc/doas.conf") != own || f.get("etc/doas.conf.guest-init") != "<absent>" {
		t.Errorf("doas -C fails: err = %v, conf = %q", err, f.get("etc/doas.conf"))
	}
	f = newHost(t)
	f.put("etc/doas.conf/x", "")
	if err := doas(ctx, f.Host, []string{"alice"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
	f = newHost(t)
	f.put("etc/doas.conf", own)
	if err := os.Chmod(filepath.Join(f.dir, "etc/doas.conf"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := doas(ctx, f.Host, []string{"alice"}); err == nil || f.get("etc/doas.conf") != own {
		t.Errorf("world-writable: err = %v, conf = %q", err, f.get("etc/doas.conf"))
	}
}

// FuzzStripDoasBlock checks that no line outside the managed block is lost:
// whatever strip keeps survives adding the block and stripping it again.
func FuzzStripDoasBlock(f *testing.F) {
	f.Add("")
	f.Add(own)
	f.Add(own + block("alice"))
	f.Add(block("a") + own + doasEnd)
	f.Add(doasBegin)
	f.Add("permit x\r\n" + doasEnd + "\nno newline")
	f.Fuzz(func(t *testing.T, conf string) {
		kept, err := stripDoasBlock(conf)
		if err != nil {
			return
		}
		if len(kept) > len(conf) {
			t.Fatalf("grew: %q to %q", conf, kept)
		}
		if !strings.Contains(conf, doasBegin) && kept != conf {
			t.Fatalf("no block, yet %q became %q", conf, kept)
		}
		again, err := stripDoasBlock(doasRules(kept, []string{"alice"}))
		if err != nil {
			t.Fatalf("%q: %v", conf, err)
		}
		want := kept
		if want != "" && !strings.HasSuffix(want, "\n") {
			want += "\n"
		}
		if again != want {
			t.Fatalf("%q: kept %q, then %q", conf, want, again)
		}
	})
}
