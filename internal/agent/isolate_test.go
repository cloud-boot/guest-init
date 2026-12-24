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
	"github.com/cloud-boot/hcl2eval/pkg/schema"
)

// TestMain makes this binary its own evaluator child: the agent's default
// parseConfig starts os.Executable() with config.ChildArg.
//
// It also plays the misbehaving evaluators of the tests below, on every OS: a
// child that hangs, and one that dies without answering. /bin/sleep and
// /bin/sh exist on Unix only, and on Windows the "killed" case used to pass
// for the wrong reason ("executable file not found" also reads "evaluator
// failed").
func TestMain(m *testing.M) {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case hangArg:
			time.Sleep(time.Minute)
			os.Exit(0)
		case dieArg:
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				_ = p.Kill()
			}
			time.Sleep(time.Minute)
			os.Exit(0)
		}
	}
	config.ChildMain()
	os.Exit(m.Run())
}

const (
	hangArg = "-guest-init-test-hang"
	dieArg  = "-guest-init-test-die"
)

func self(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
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
		"hang":   {config.ChildSpec{Exe: self(t), Args: []string{hangArg}, Timeout: 300 * time.Millisecond, MaxOutput: 1 << 20}, "did not finish"},
		"killed": {config.ChildSpec{Exe: self(t), Args: []string{dieArg}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "evaluator failed"},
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

// A failed run command records config.failed but leaves the document
// evaluable: when the hostname step must be retried at the next boot, it still
// sees the document's hostname (it must not fall back to the metadata name).
func TestRunFailureLeavesDocumentEvaluable(t *testing.T) {
	e := setup(t)
	e.run.fail = "/bin/false"
	doc := "#guest-init\nhostname = \"web\"\nrun = [[\"/bin/false\"]]\n"
	err := e.a.Apply(context.Background(), data("id-1", doc))
	mustContain(t, err, "config")
	st := filepath.Join(e.dir, "var/lib/guest-init/id-1")
	if _, err := os.Stat(filepath.Join(st, "config.failed")); err != nil {
		t.Fatalf("config.failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(st, "config.evalfailed")); err == nil {
		t.Fatal("a failed run command was recorded as a failed evaluation")
	}
	for _, f := range []string{filepath.Join(st, "hostname"), filepath.Join(e.dir, "etc/myname")} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	e.a.Apply(context.Background(), data("id-1", doc))
	if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "web\n" {
		t.Errorf("myname at the second boot = %q, want the document's hostname", got)
	}
}

// Only a refusal is final at once; any other evaluator failure is tried once
// more in the same boot, then recorded.
func TestEvaluatorRetry(t *testing.T) {
	transient := errors.New("config: evaluator did not finish in 8s, killed")
	run := func(t *testing.T, fn func(call int) (*config.Config, error)) (calls int, e *env) {
		t.Helper()
		old := parseConfig
		parseConfig = func([]byte, *datasource.Data) (*config.Config, error) {
			calls++
			return fn(calls)
		}
		t.Cleanup(func() { parseConfig = old })
		e = setup(t)
		e.a.Apply(context.Background(), data("id-1", "#guest-init\nhostname = \"web\"\n"))
		return calls, e
	}
	evalFailed := func(e *env) bool {
		_, err := os.Stat(filepath.Join(e.dir, "var/lib/guest-init/id-1/config.evalfailed"))
		return err == nil
	}
	t.Run("transient then ok", func(t *testing.T) {
		calls, e := run(t, func(n int) (*config.Config, error) {
			if n == 1 {
				return nil, transient
			}
			return &config.Config{Config: schema.Config{Hostname: "web"}}, nil
		})
		if calls != 2 || evalFailed(e) {
			t.Errorf("calls=%d evalfailed=%v", calls, evalFailed(e))
		}
		if got := read(t, filepath.Join(e.dir, "etc/myname")); got != "web\n" {
			t.Errorf("myname = %q", got)
		}
	})
	t.Run("transient twice", func(t *testing.T) {
		calls, e := run(t, func(int) (*config.Config, error) { return nil, transient })
		if calls != 2 || !evalFailed(e) {
			t.Errorf("calls=%d evalfailed=%v", calls, evalFailed(e))
		}
	})
	t.Run("refusal", func(t *testing.T) {
		calls, e := run(t, func(int) (*config.Config, error) {
			_, err := config.ParseIsolated(make([]byte, config.MaxInput+1), nil)
			return nil, err
		})
		if calls != 1 || !evalFailed(e) {
			t.Errorf("calls=%d evalfailed=%v", calls, evalFailed(e))
		}
	})
}
