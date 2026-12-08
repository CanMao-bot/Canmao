//go:build !windows

package web

import "os/exec"

func configureProcess(cmd *exec.Cmd) {}
