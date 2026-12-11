//go:build !windows

package update

import (
	"os/exec"
	"syscall"
)

// detach puts the restart in its own session, so it outlives the process it stops.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
