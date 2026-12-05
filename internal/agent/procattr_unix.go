//go:build unix

package agent

import (
	"os/exec"
	"syscall"
)

// setProcAttr puts the command into its own process group so a timeout kills
// mtr/traceroute children too.
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
