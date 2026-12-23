//go:build unix

package agent

import "syscall"

// noFollow makes open fail (ELOOP) when the last element is a symbolic link.
const noFollow = syscall.O_NOFOLLOW
