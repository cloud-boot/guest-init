package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/config"
	"github.com/cloud-boot/guest-init/internal/datasource"
)

// TestMain makes this binary its own evaluator child: the agent's default
// parseConfig starts os.Executable() with config.ChildArg.
func TestMain(m *testing.M) {
	config.ChildMain()
	os.Exit(m.Run())
}

func withChild(t *testing.T, spec config.ChildSpec) {
	t.Helper()
	old := config.Child
	config.Child = spec
	t.Cleanup(func() { config.Child = old })
}

// An evaluator that hangs, or is killed, costs the config step alone: the
// metadata steps still run, the failure is recorded, and the next boot does not
// start the evaluator again (a document that hung it would otherwise hang every
// boot, until rc.d's daemon_timeout sends SIGALRM and no key is installed).
func TestEvaluatorFailureDoesNotStopMetadataSteps(t *testing.T) {
	for name, spec := range map[string]struct {
		spec config.ChildSpec
		want string
	}{
		"hang":   {config.ChildSpec{Exe: "/bin/sleep", Args: []string{"60"}, Timeout: 300 * time.Millisecond, MaxOutput: 1 << 20}, "did not finish"},
		"killed": {config.ChildSpec{Exe: "/bin/sh", Args: []string{"-c", "kill -9 $$"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "evaluator failed"},
	} {
		t.Run(name, func(t *testing.T) {
			withChild(t, spec.spec)
			e := setup(t)
			start := time.Now()
			err := e.a.Apply(context.Background(), data("id-1", "#guest-init\nhostname = \"web\"\n"))
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("boot took %v", took)
			}
			mustContain(t, err, spec.want)
			if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "vm1\n" {
				t.Errorf("myname = %q, want the metadata hostname", got)
			}
			if got := read(t, filepath.Join(e.dir, "home/openbsd/.ssh/authorized_keys")); got != key1+"\n" {
				t.Errorf("authorized_keys = %q", got)
			}
			if _, err := os.Stat(filepath.Join(e.dir, "etc/ssh/ssh_host_ed25519_key.pub")); err != nil {
				t.Errorf("host keys: %v", err)
			}
			st := filepath.Join(e.dir, "var/lib/guest-init/id-1")
			mustContain(t, errors.New(read(t, filepath.Join(st, "config.failed"))), spec.want)
			// The failure is recorded before the metadata steps run.
			cfg, err1 := os.Stat(filepath.Join(st, "config"))
			host, err2 := os.Stat(filepath.Join(st, "hostname"))
			if err1 != nil || err2 != nil {
				t.Fatalf("markers: %v, %v", err1, err2)
			}
			if cfg.ModTime().After(host.ModTime()) {
				t.Errorf("config recorded at %v, after the hostname step at %v", cfg.ModTime(), host.ModTime())
			}
			// A boot where a metadata step is not done yet still does not start the
			// evaluator again.
			if err := os.Remove(filepath.Join(st, "hostname")); err != nil {
				t.Fatal(err)
			}
			calls := 0
			old := parseConfig
			parseConfig = func(b []byte, d *datasource.Data) (*config.Config, error) {
				calls++
				return old(b, d)
			}
			t.Cleanup(func() { parseConfig = old })
			if err := e.a.Apply(context.Background(), data("id-1", "#guest-init\nhostname = \"web\"\n")); err != nil {
				t.Fatalf("second boot: %v", err)
			}
			if calls != 0 {
				t.Errorf("the evaluator was started %d times at the second boot", calls)
			}
		})
	}
}

// The default path: the document is evaluated by the child, the test binary.
func TestDocumentEvaluatedByChild(t *testing.T) {
	e := setup(t)
	if err := e.a.Apply(context.Background(), data("id-1", "#guest-init\nhostname = \"web\"\n")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "web\n" {
		t.Errorf("myname = %q, want the document's hostname", got)
	}
}
