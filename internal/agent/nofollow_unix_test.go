//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// The open itself refuses a link, so a link swapped in after the Lstat of
// openLog is not followed either.
func TestNoFollowRefusesLinkAtOpen(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(link, os.O_RDWR|os.O_APPEND|os.O_CREATE|noFollow, 0o600)
	if err == nil {
		f.Close()
		t.Fatal("open followed the link")
	}
}
