//go:build linux

package platform

import (
	"context"
	"syscall"
)

// Linux is a compiling stub for v0: files are written, but the unit-specific
// bits are minimal. See the README roadmap.
func current() Platform {
	return Platform{
		Name:         "linux",
		HostnameFile: "/etc/hostname",
		DefaultUser:  "root",
		ConfigDriveDevices: []string{
			"/dev/disk/by-label/config-2", "/dev/disk/by-label/CONFIG-2", "/dev/sr0",
		},
		SetHostname: func(n string) error { return syscall.Sethostname([]byte(n)) },
		RestartSSHD: func(context.Context, func(context.Context, string, ...string) error) error {
			return ErrUnsupported
		},
	}
}
