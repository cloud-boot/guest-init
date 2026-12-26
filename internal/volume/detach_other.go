//go:build !unix

package volume

import "os/exec"

// detach does nothing: volumes are only handled on unix.
func detach(*exec.Cmd) {}
