//go:build !openbsd && !linux

package platform

import "context"

func current() Platform {
	return Platform{
		Name:         "other",
		HostnameFile: "/etc/hostname",
		DefaultUser:  "root",
		SetHostname:  func(string) error { return ErrUnsupported },
		RestartSSHD: func(context.Context, func(context.Context, string, ...string) error) error {
			return ErrUnsupported
		},
	}
}
