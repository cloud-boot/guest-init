package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/platform"
)

const userDoc = `#guest-init
user "alice" {
  create              = true
  doas                = "nopass"
  groups              = ["wheel"]
  shell               = "/bin/ksh"
  ssh_authorized_keys = ["` + key1 + `"]
}
user "carol" {
  create = true
}
user "openbsd" {}
`

// fakeUsers records what the agent asks of the platform. Ensure adds the
// account to the passwd file of the root, as useradd does.
type fakeUsers struct {
	accounts []platform.Account
	doas     [][]string
	fail     string
	doasErr  error
	live     []bool
}

func (f *fakeUsers) ops() *platform.UserOps {
	return &platform.UserOps{
		Ensure: func(_ context.Context, h platform.Host, a platform.Account) error {
			f.accounts = append(f.accounts, a)
			f.live = append(f.live, h.Live)
			if a.Name == f.fail {
				return errors.New("boom")
			}
			b, err := h.Root.ReadFile("/etc/passwd", 1<<20)
			if err != nil {
				return err
			}
			if err := h.Root.MkdirAll("/home/"+a.Name, 0o755); err != nil {
				return err
			}
			b = fmt.Appendf(b, "%s:*:%d:%d::/home/%s:/bin/ksh\n", a.Name, os.Getuid(), os.Getgid(), a.Name)
			return h.Root.WriteFile("/etc/passwd", b, 0o644)
		},
		Doas: func(_ context.Context, _ platform.Host, names []string) error {
			f.doas = append(f.doas, names)
			return f.doasErr
		},
	}
}

func TestApplyCreatesUsers(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	f := &fakeUsers{}
	e.a.Platform.Users = f.ops()
	if err := e.a.Apply(context.Background(), data("id-1", userDoc)); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if len(f.accounts) != 2 || f.accounts[0].Name != "alice" || !slices.Equal(f.accounts[0].Groups, []string{"wheel"}) ||
		f.accounts[0].Shell != "/bin/ksh" || f.accounts[1].Name != "carol" {
		t.Errorf("accounts = %+v", f.accounts)
	}
	if len(f.doas) != 1 || !slices.Equal(f.doas[0], []string{"alice"}) {
		t.Errorf("doas = %q", f.doas)
	}
	// The keys went in after the account existed.
	if got := read(t, filepath.Join(e.dir, "home/alice/.ssh/authorized_keys")); !strings.Contains(got, key1) {
		t.Errorf("authorized_keys = %q", got)
	}
	if err := e.a.Apply(context.Background(), data("id-1", userDoc)); err != nil {
		t.Fatal(err)
	}
	if len(f.accounts) != 2 || len(f.doas) != 1 {
		t.Errorf("a second boot ran again: %+v %q", f.accounts, f.doas)
	}
}

// A user that fails gets no doas rule, does not stop the others, and is tried
// again at the next boot.
func TestApplyUserFails(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	f := &fakeUsers{fail: "alice", doasErr: errors.New("bad conf")}
	e.a.Platform.Users = f.ops()
	err := e.a.Apply(context.Background(), data("id-1", userDoc))
	for _, want := range []string{"user alice: boom", "doas: bad conf"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if len(f.accounts) != 2 || len(f.doas) != 1 || len(f.doas[0]) != 0 {
		t.Errorf("accounts = %+v, doas = %q", f.accounts, f.doas)
	}
	f.fail, f.doasErr = "", nil
	if err := e.a.Apply(context.Background(), data("id-1", userDoc)); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if !slices.Equal(f.doas[len(f.doas)-1], []string{"alice"}) {
		t.Errorf("doas = %q", f.doas)
	}
}

func TestApplyUsersUnsupported(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("a platform without account operations must refuse, not panic: %v", r)
		}
	}()
	err := e.a.Apply(context.Background(), data("id-1", userDoc))
	if !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	// A document that creates nobody needs no support.
	e = setup(t)
	if err := e.a.Apply(context.Background(), data("id-2", "#guest-init\nuser \"openbsd\" {}\n")); err != nil {
		t.Fatal(err)
	}
}

// Under --root nothing is executed: a user that would have been created has no
// keys installed, and that is not a failure. A missing user that is not to be
// created still is.
func TestApplyUsersDryRun(t *testing.T) {
	skipUnixPerms(t)
	e := setup(t)
	f := &fakeUsers{}
	ops := f.ops()
	ops.Ensure = func(context.Context, platform.Host, platform.Account) error { return nil }
	e.a.Platform.Users = ops
	if err := e.a.Apply(context.Background(), data("id-1", userDoc)); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if !strings.Contains(e.out.String(), "not created in a dry run") {
		t.Errorf("out = %s", e.out)
	}
	e = setup(t)
	doc := "#guest-init\nuser \"nobody2\" {\n  ssh_authorized_keys = [\"" + key1 + "\"]\n}\n"
	if err := e.a.Apply(context.Background(), data("id-2", doc)); !errors.Is(err, errNoUser) {
		t.Errorf("err = %v", err)
	}
}
