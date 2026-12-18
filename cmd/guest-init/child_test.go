package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/cloud-boot/guest-init/internal/config"
)

// TestMain makes this binary its own evaluator child for the tests that apply a
// #guest-init document.
func TestMain(m *testing.M) {
	config.ChildMain()
	os.Exit(m.Run())
}

// The hidden subcommand reads the envelope on stdin and writes the result on
// stdout, and limits the process it runs in (not the test process).
func TestEvaluatorSubcommand(t *testing.T) {
	limited := false
	old := limitChild
	limitChild = func() { limited = true }
	t.Cleanup(func() { limitChild = old })
	var out, errOut bytes.Buffer
	cmd := RootCmd()
	cmd.SetIn(strings.NewReader(`{"Doc":"I2d1ZXN0LWluaXQKaG9zdG5hbWUgPSAid2ViIgo="}`))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{config.ChildArg})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !limited {
		t.Error("the child did not limit itself")
	}
	if !strings.Contains(out.String(), `"Hostname":"web"`) {
		t.Errorf("result = %q", out.String())
	}
	// It is not advertised.
	var help bytes.Buffer
	cmd = RootCmd()
	cmd.SetOut(&help)
	cmd.SetArgs([]string{"--help"})
	_ = cmd.Execute()
	if strings.Contains(help.String(), config.ChildArg) {
		t.Error("the evaluator subcommand is listed in the help")
	}
	// A protocol fault is an error.
	cmd = RootCmd()
	cmd.SetIn(strings.NewReader("junk"))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{config.ChildArg})
	if err := cmd.Execute(); err == nil {
		t.Error("an unreadable envelope was accepted")
	}
}
