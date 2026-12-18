//go:build !windows

package server

import "os/exec"

func hideConsoleWindow(cmd *exec.Cmd) {}
