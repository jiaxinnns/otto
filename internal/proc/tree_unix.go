//go:build !windows

package proc

import (
	"os/exec"
	"syscall"
)

const envIgnoreCase = false

// startTree starts cmd in its own process group, so cancelling also stops
// anything the command started.
func startTree(cmd *exec.Cmd) (release func(), err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return func() {}, cmd.Start()
}
