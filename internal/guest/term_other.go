//go:build !linux

package guest

import (
	"os/exec"
	"syscall"
)

// waitProgram waits for the program of a terminal and then calls gone. A
// sandbox is Linux, where the program is not collected before gone runs;
// this is for the tests of the daemon on another system.
func waitProgram(cmd *exec.Cmd, stopped func(syscall.Signal), gone func()) error {
	err := cmd.Wait()
	gone()
	return err
}
