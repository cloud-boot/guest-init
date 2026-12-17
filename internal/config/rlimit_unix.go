//go:build linux || darwin || netbsd || openbsd

package config

import "syscall"

// limitSelf sets RLIMIT_CPU (hard limit one second above the soft one: SIGXCPU,
// then SIGKILL) and RLIMIT_DATA. The data limit is best effort: some kernels do
// not enforce it (darwin) and the wall timeout and the runtime's soft memory
// limit still hold there. The CPU limit is what bounds a loop that never
// allocates.
func limitSelf(cpuSeconds, dataBytes uint64) {
	_ = syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds + 1})
	if dataBytes > 0 {
		_ = syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: dataBytes, Max: dataBytes})
	}
}
