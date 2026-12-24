//go:build unix

package agent

import "syscall"

func mkfifo(p string) error { return syscall.Mkfifo(p, 0o600) }
