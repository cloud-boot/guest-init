//go:build openbsd

package platform

import (
	"context"
	"os/exec"
)

func current() Platform {
	return Platform{
		Name:         "openbsd",
		HostnameFile: "/etc/myname",
		DefaultUser:  "openbsd",
		Users:        OpenBSDUsers(),
		Network:      OpenBSDNetwork(),
		// Block (not raw) devices: they accept the unaligned reads the
		// filesystem drivers make. sd0 is the system disk and is skipped.
		ConfigDriveDevices: []string{"/dev/cd0c", "/dev/cd1c", "/dev/sd1c", "/dev/sd2c", "/dev/sd3c"},
		// The syscall package has no Sethostname on OpenBSD; hostname(1) sets
		// kern.hostname. The name is validated (RFC 1123) and passed as one
		// argv element, never through a shell.
		SetHostname: func(n string) error { return exec.Command("/bin/hostname", n).Run() },
		RestartSSHD: func(ctx context.Context, run func(context.Context, string, ...string) error) error {
			return run(ctx, "rcctl", "restart", "sshd")
		},
	}
}
