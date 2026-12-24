package config

import (
	"os"
	"testing"
)

// TestMain makes this binary its own evaluator child (ChildMain) and the helper
// processes of the tests. It is built everywhere: without it, a test that calls
// ParseIsolated would start the whole suite again as its child.
func TestMain(m *testing.M) {
	ChildMain()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "helper-busy":
			// A loop that never allocates: only RLIMIT_CPU stops it. Go ignores
			// SIGXCPU, so the hard limit (one second later) does the killing.
			LimitChild()
			for {
			}
		}
	}
	os.Exit(m.Run())
}
