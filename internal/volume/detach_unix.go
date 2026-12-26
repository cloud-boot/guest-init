//go:build unix

package volume

import (
	"os/exec"
	"syscall"
)

// detach starts a tool in a session of its own, so that a signal sent to the
// process group or by the terminal of guest-init (hangup, interrupt) does not
// stop growfs(8) or newfs(8) in the middle of their writes.
//
// The boot of OpenBSD 7.9 does not depend on this: once rc.d has stopped
// waiting and /etc/rc exits, the SIGHUP sent to the console's foreground group
// is ignored by guest-init and growfs, which inherit that from /etc/rc.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
