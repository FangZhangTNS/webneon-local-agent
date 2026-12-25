//go:build !windows

package server

import "os/exec"

func startDetachedChromeProcess(chromeExe string, args []string) (int, error) {
	cmd := exec.Command(chromeExe, args...)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
		_ = cmd.Process.Release()
	}
	return pid, nil
}
