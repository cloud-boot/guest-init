//go:build windows

package confine

import (
	"errors"
	"testing"

	"github.com/cloud-boot/guest-init/internal/platform"
)

func TestChownUnsupportedOnWindows(t *testing.T) {
	r, _ := open(t)
	if err := r.WriteFile("/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Chown("/f", 0, 0); !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("Chown = %v, want platform.ErrUnsupported", err)
	}
}
