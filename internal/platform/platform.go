// Package platform holds the per-OS facts and operations. Each supported GOOS
// has one small file; other systems compile with stubs that refuse.
package platform

import (
	"context"
	"errors"
)

// ErrUnsupported is returned by operations this OS does not implement yet.
var ErrUnsupported = errors.New("platform: not supported on this OS")

// Platform is what the agent needs to know about the host OS.
type Platform struct {
	Name string
	// HostnameFile persists the hostname across boots (/etc/myname on OpenBSD).
	HostnameFile string
	// DefaultUser receives the metadata public keys unless --user says otherwise.
	DefaultUser string
	// ConfigDriveDevices are the block devices probed, in order, for a volume
	// labelled config-2.
	ConfigDriveDevices []string
	// SetHostname changes the running system's hostname.
	SetHostname func(name string) error
	// RestartSSHD makes sshd pick up freshly generated host keys.
	RestartSSHD func(ctx context.Context, run func(ctx context.Context, name string, args ...string) error) error
	// Users creates accounts; nil where that is not implemented.
	Users *UserOps
	// Network configures static networking; nil where that is not implemented.
	Network *NetworkOps
}

// Current returns the platform of the running GOOS.
func Current() Platform { return current() }
