package confine

import (
	"runtime"
	"testing"
)

// skipUnixPerms skips a test that asserts Unix permission bits, chown or
// unreadable-directory errors, none of which Windows models. The Windows ACL
// step (a later PR) replaces these skips with Windows-specific assertions.
func skipUnixPerms(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits/chown semantics; lifted by the Windows ACL step")
	}
}
