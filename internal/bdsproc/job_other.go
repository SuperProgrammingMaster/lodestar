//go:build !windows

package bdsproc

import "os/exec"

func prepare(*exec.Cmd)   {}
func bindToJob(*exec.Cmd) {}
