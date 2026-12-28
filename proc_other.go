//go:build !unix

package main

import "os/exec"

// useProcessGroup has no process groups to use here: it returns the function
// that kills only the direct child.
func useProcessGroup(c *exec.Cmd) func() error {
	return func() error { return c.Process.Kill() }
}
