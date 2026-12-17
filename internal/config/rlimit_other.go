//go:build !(linux || darwin || netbsd || openbsd)

package config

// limitSelf has no kernel limits to set here: the wall timeout of the parent
// and the runtime's soft memory limit still hold.
func limitSelf(cpuSeconds, dataBytes uint64) {}
