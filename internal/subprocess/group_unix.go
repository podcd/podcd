//go:build unix

package subprocess

import (
	"os/exec"
	"syscall"
)

// killGroup kills the whole process group on cancel: a killed git otherwise leaves its transport
// helper (git remote-https) running, holding the connection and the pipes.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
