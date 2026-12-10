//go:build !windows

package engine

import "os/exec"

func backgroundCommand(*exec.Cmd) {}
