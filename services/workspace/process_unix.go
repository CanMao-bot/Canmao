//go:build !windows

package workspace

import "os/exec"

func configureProcess(cmd *exec.Cmd) {}
