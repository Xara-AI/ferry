//go:build !unix

package deploy

import "os/exec"

// setProcessGroup is a no-op off unix: a timeout kills the shell only.
func setProcessGroup(*exec.Cmd) {}
