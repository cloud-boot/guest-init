package confine

import (
	"runtime"
	"testing"
)

// unixPerms reports whether Unix mode bits and chown are meaningful here.
func unixPerms() bool { return runtime.GOOS != "windows" }

// skipUnixPerms skips a test that asserts Unix permission bits, chown or
// unreadable-directory errors, none of which Windows models. The Windows ACL
// step (a later PR) replaces these skips with Windows-specific assertions.
func skipUnixPerms(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits/chown semantics; lifted by the Windows ACL step")
	}
}
