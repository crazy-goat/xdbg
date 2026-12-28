//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// useProcessGroup starts c in its own process group and returns the function
// that kills the whole group: the shell and its children, such as the docker
// compose plugin of the docker client.
func useProcessGroup(c *exec.Cmd) func() error {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return func() error {
		err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
