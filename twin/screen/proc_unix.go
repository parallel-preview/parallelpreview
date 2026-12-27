//go:build !windows

package screen

import (
	"os/exec"
	"syscall"
)

// The browser runs in its own process group so Close takes its helper processes down with it.
func setProcessGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killProcessGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
