//go:build !unix

package shellcmd

import (
	"os"
	"os/exec"
)

func configureProcessGroup(*exec.Cmd) {}

// On platforms without Unix process groups only the direct process is killed.
func killProcessGroup(process *os.Process) error { return process.Kill() }
