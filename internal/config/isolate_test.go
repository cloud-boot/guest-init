//go:build unix

package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/datasource"
)

// TestMain makes this binary its own evaluator child (ChildMain) and the helper
// processes of the tests below.
func TestMain(m *testing.M) {
	ChildMain()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "helper-busy":
			// A loop that never allocates: only RLIMIT_CPU stops it. Go ignores
			// SIGXCPU, so the hard limit (one second later) does the killing.
			limitSelf(1, 0)
			for {
			}
		case "helper-limits":
			var d0 syscall.Rlimit
			_ = syscall.Getrlimit(syscall.RLIMIT_DATA, &d0)
			limitSelf(7, 0) // 0 = no data limit: the data limit stays as it was
			var c, d1 syscall.Rlimit
			_ = syscall.Getrlimit(syscall.RLIMIT_CPU, &c)
			_ = syscall.Getrlimit(syscall.RLIMIT_DATA, &d1)
			fmt.Printf("cpu=%d/%d data-kept=%v\n", c.Cur, c.Max, d0 == d1)
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// withChild points ParseIsolated at a program for the length of a test.
func withChild(t *testing.T, spec ChildSpec) {
	t.Helper()
	old := Child
	Child = spec
	t.Cleanup(func() { Child = old })
}

func TestIsolatedKilledChildIsAnError(t *testing.T) {
	// A crash comes first in this file: an assertion on its error must fail
	// before anything dereferences a result.
	withChild(t, ChildSpec{Exe: "/bin/sh", Args: []string{"-c", "kill -9 $$"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20})
	c, err := ParseIsolated([]byte("#guest-init\n"), nil)
	if err == nil || c != nil || !strings.Contains(err.Error(), "evaluator failed") {
		t.Fatalf("a killed child gave %v, %v", c, err)
	}
	if IsRefusal(err) {
		t.Errorf("a killed child is not a refusal: %v", err)
	}
}

// What the child returns is what Parse returns, errors included. It runs before
// the failure table: a wrong guard on the result then fails here by assertion.
func TestIsolatedMatchesParse(t *testing.T) {
	const good = "#guest-init\nhostname = \"web-${instance.name}\"\n" +
		"file \"/etc/motd\" {\n  content = \"hi\"\n  permissions = \"0600\"\n}\n" +
		"user \"root\" {\n  ssh_authorized_keys = [\"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"]\n}\n" +
		"run = [[\"echo\", \"a\"], [\"true\"]]\n"
	d := &datasource.Data{Source: "test", Version: "2018-08-27", Meta: datasource.Meta{UUID: "u-1", Name: "n1"}}
	want, werr := Parse([]byte(good), d)
	got, gerr := ParseIsolated([]byte(good), d)
	if (werr == nil) != (gerr == nil) || (werr != nil && werr.Error() != gerr.Error()) {
		t.Fatalf("Parse: %v; ParseIsolated: %v", werr, gerr)
	}
	if werr == nil && !reflect.DeepEqual(want, got) {
		t.Errorf("Parse: %+v\nParseIsolated: %+v", want, got)
	}
	for _, bad := range []string{"#guest-init\nhostname = \"-\"\n", "#guest-init\nnope = 1\n", "#guest-init\nhostname = jsondecode(\"{\")\n"} {
		_, werr := Parse([]byte(bad), d)
		_, gerr := ParseIsolated([]byte(bad), d)
		if werr == nil || gerr == nil || werr.Error() != gerr.Error() {
			t.Errorf("%q: Parse: %v; ParseIsolated: %v", bad, werr, gerr)
		}
		if !IsRefusal(gerr) {
			t.Errorf("%q: %v is not a refusal", bad, gerr)
		}
	}
}

// A result with neither an error nor a config is refused, not dereferenced.
func TestIsolatedEmptyResultIsRefused(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("an empty result was used: %v", r)
		}
	}()
	withChild(t, ChildSpec{Exe: "/bin/echo", Args: []string{"{}"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20})
	c, err := ParseIsolated([]byte("#guest-init\n"), nil)
	if err == nil || c != nil || !strings.Contains(err.Error(), "no result") {
		t.Errorf("an empty result gave %v, %v", c, err)
	}
}

func TestIsolatedChildFailures(t *testing.T) {
	const doc = "#guest-init\n"
	cpuWant, cpuMax := "evaluator failed", 8*time.Second
	if runtime.GOOS == "darwin" {
		// darwin accepts RLIMIT_CPU and does not enforce it: the wall timeout is
		// what stops the loop there.
		cpuWant, cpuMax = "did not finish", 5*time.Second
	}
	cpuTimeout := 20 * time.Second
	if runtime.GOOS == "darwin" {
		cpuTimeout = 2 * time.Second
	}
	for _, c := range []struct {
		name string
		spec ChildSpec
		want string
		max  time.Duration
	}{
		{"hang", ChildSpec{Exe: "/bin/sleep", Args: []string{"60"}, Timeout: 300 * time.Millisecond, MaxOutput: 1 << 20}, "did not finish", 5 * time.Second},
		{"hang holding the pipe", ChildSpec{Exe: "/bin/sh", Args: []string{"-c", "sleep 60 & wait"}, Timeout: 300 * time.Millisecond, MaxOutput: 1 << 20}, "did not finish", 5 * time.Second},
		{"cpu bomb", ChildSpec{Exe: os.Args[0], Args: []string{"helper-busy"}, Timeout: cpuTimeout, MaxOutput: 1 << 20}, cpuWant, cpuMax},
		{"exit status", ChildSpec{Exe: "/bin/sh", Args: []string{"-c", "echo oops >&2; exit 3"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "oops", 5 * time.Second},
		{"garbage", ChildSpec{Exe: "/bin/echo", Args: []string{"not json"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "unreadable result", 5 * time.Second},
		{"empty", ChildSpec{Exe: "/bin/sh", Args: []string{"-c", "exit 0"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "unreadable result", 5 * time.Second},
		{"no result", ChildSpec{Exe: "/bin/echo", Args: []string{"{}"}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "no result", 5 * time.Second},
		{"child error", ChildSpec{Exe: "/bin/echo", Args: []string{`{"Error":"boom"}`}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "boom", 5 * time.Second},
		{"invalid result", ChildSpec{Exe: "/bin/echo", Args: []string{`{"Config":{"Hostname":"-bad-"}}`}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "evaluator result: hostname", 5 * time.Second},
		{"invalid file", ChildSpec{Exe: "/bin/echo", Args: []string{`{"Config":{"WriteFiles":[{"Path":"../x","Perm":420}]}}`}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "evaluator result: file", 5 * time.Second},
		{"bad permissions", ChildSpec{Exe: "/bin/echo", Args: []string{`{"Config":{"WriteFiles":[{"Path":"/x","Perm":4095}]}}`}, Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "permissions", 5 * time.Second},
		{"too many bytes", ChildSpec{Exe: "/usr/bin/yes", Timeout: 5 * time.Second, MaxOutput: 1024}, "wrote more than 1024 bytes", 5 * time.Second},
		{"missing program", ChildSpec{Exe: "/nonexistent/evaluator", Timeout: 5 * time.Second, MaxOutput: 1 << 20}, "evaluator failed", 5 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			withChild(t, c.spec)
			start := time.Now()
			cfg, err := ParseIsolated([]byte(doc), nil)
			took := time.Since(start)
			if err == nil || cfg != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, %v; want an error containing %q", cfg, err, c.want)
			}
			if took > c.max {
				t.Errorf("took %v, bound %v", took, c.max)
			}
		})
	}
}

func TestIsolatedInputCaps(t *testing.T) {
	// No child can start: only the check in the agent can say "exceeds".
	withChild(t, ChildSpec{Exe: "/nonexistent/evaluator", Timeout: time.Second, MaxOutput: 1 << 10})
	if _, err := ParseIsolated(make([]byte, MaxInput+1), nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("a document over the cap gave %v", err)
	} else if !IsRefusal(err) {
		t.Errorf("a document over the cap is a refusal, got %v", err)
	}
	if _, err := ParseIsolated(make([]byte, MaxInput), nil); err == nil || strings.Contains(err.Error(), "exceeds") {
		t.Errorf("a document at the cap gave %v, want the child to be started", err)
	}
	d := &datasource.Data{Meta: datasource.Meta{Name: strings.Repeat("a", MaxChildInput)}}
	if _, err := ParseIsolated([]byte("#guest-init\n"), d); err == nil || !strings.Contains(err.Error(), "instance data") {
		t.Errorf("instance data over the cap gave %v", err)
	}
}

func TestHelpersClipAndNote(t *testing.T) {
	if got := clip(strings.Repeat("x", maxChildNote+1)); len(got) != maxChildNote {
		t.Errorf("clip over the cap kept %d bytes", len(got))
	}
	if got := clip(strings.Repeat("x", maxChildNote)); len(got) != maxChildNote {
		t.Errorf("clip at the cap kept %d bytes", len(got))
	}
	if got := note(nil); got != "" {
		t.Errorf("note(nil) = %q", got)
	}
	if got := note([]byte(" boom \n")); got != ": boom" {
		t.Errorf("note = %q", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestRunChildReadError(t *testing.T) {
	var out bytes.Buffer
	if err := RunChild(failingReader{}, &out); err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Errorf("an unreadable stdin gave %v", err)
	}
}

// Every bomb of the corpus is refused through the child as well, in bounded
// time, and the child leaves nothing behind.
func TestIsolatedBombs(t *testing.T) {
	for name, doc := range bombs() {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := ParseIsolated([]byte(doc), nil)
			if err == nil {
				t.Fatal("a bomb was accepted")
			}
			if took := time.Since(start); took > 6*time.Second {
				t.Errorf("a refused bomb took %v", took)
			}
		})
	}
}

func TestRunChildProtocol(t *testing.T) {
	var out bytes.Buffer
	if err := RunChild(strings.NewReader("not json"), &out); err == nil {
		t.Error("an unreadable envelope was accepted")
	}
	if err := RunChild(strings.NewReader(strings.Repeat(" ", MaxChildInput+1)), &out); err == nil || !strings.Contains(err.Error(), "over the cap") {
		t.Errorf("an envelope over the cap gave %v", err)
	}
	if err := RunChild(strings.NewReader(strings.Repeat(" ", MaxChildInput)), &out); err == nil || strings.Contains(err.Error(), "over the cap") {
		t.Errorf("an envelope at the cap gave %v, want a decoding error", err)
	}
	out.Reset()
	if err := RunChild(strings.NewReader(`{"Doc":"I2d1ZXN0LWluaXQK"}`), &out); err != nil || !strings.Contains(out.String(), `"Config"`) {
		t.Errorf("a valid envelope gave %v, %q", err, out.String())
	}
	out.Reset()
	if err := RunChild(strings.NewReader(`{"Doc":"bm9wZQ=="}`), &out); err != nil || !strings.Contains(out.String(), `"Error"`) {
		t.Errorf("a refused document gave %v, %q", err, out.String())
	}
}

func TestCapWriter(t *testing.T) {
	// stderr keeps the head and never fails.
	w := &capWriter{max: 4}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("a stderr writer without a kill switch failed: %v", r)
		}
	}()
	if n, err := w.Write([]byte("abcdefgh")); n != 8 || err != nil || w.buf.String() != "abcd" || w.over {
		t.Errorf("stderr writer: %d, %v, %q, over=%v", n, err, w.buf.String(), w.over)
	}
	// stdout fails past the cap and kills.
	killed := false
	w = &capWriter{max: 4, cancel: func() { killed = true }}
	if _, err := w.Write([]byte("abcd")); err != nil || w.over || killed {
		t.Errorf("at the cap: %v over=%v killed=%v", err, w.over, killed)
	}
	if _, err := w.Write([]byte("e")); err == nil || !w.over || !killed || w.buf.String() != "abcd" {
		t.Errorf("past the cap: %v over=%v killed=%v %q", err, w.over, killed, w.buf.String())
	}
}

func TestLimitSelf(t *testing.T) {
	if !strings.HasSuffix(os.Args[0], ".test") {
		t.Skip("not a test binary")
	}
	out, err := exec.Command(os.Args[0], "helper-limits").Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "cpu=7/8 data-kept=true\n"; string(out) != want {
		t.Errorf("limits = %q, want %q", out, want)
	}
}
