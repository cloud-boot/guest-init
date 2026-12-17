//go:build windows

package confine

import (
	"fmt"
	"os"

	"github.com/cloud-boot/guest-init/internal/platform"
)

// lchown reports that Windows has no uid/gid ownership; the Windows ACL step
// will replace it.
func lchown(_ *os.Root, n string, _, _ int) error {
	return fmt.Errorf("confine: chown %s: %w", n, platform.ErrUnsupported)
}
