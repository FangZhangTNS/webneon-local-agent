//go:build windows

package server

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

const swShowMinNoActive = 7

// startDetachedChromeProcess launches Chrome detached from the current console.
// When silent/minimized flags are present, it starts without stealing foreground focus:
// --no-startup-window uses HideWindow, while a minimized anchor launch uses SW_SHOWMINNOACTIVE.
func startDetachedChromeProcess(chromeExe string, args []string) (int, error) {
	noStartup := false
	minimized := false
	for _, a := range args {
		switch a {
		case "--no-startup-window":
			noStartup = true
		case "about:blank":
			minimized = true
		}
	}
	if minimized && !noStartup {
		return startMinimizedNoFocusProcess(chromeExe, args)
	}
	cmd := exec.Command(chromeExe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    noStartup,
	}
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

func startMinimizedNoFocusProcess(exe string, args []string) (int, error) {
	var b strings.Builder
	b.WriteString(syscall.EscapeArg(exe))
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(syscall.EscapeArg(arg))
	}
	appPtr, err := syscall.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	cmdPtr, err := syscall.UTF16PtrFromString(b.String())
	if err != nil {
		return 0, err
	}
	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = syscall.STARTF_USESHOWWINDOW
	si.ShowWindow = swShowMinNoActive

	var pi syscall.ProcessInformation
	flags := uint32(syscall.CREATE_NEW_PROCESS_GROUP)
	if err := syscall.CreateProcess(appPtr, cmdPtr, nil, nil, false, flags, nil, nil, &si, &pi); err != nil {
		return 0, fmt.Errorf("create minimized Chrome process: %w", err)
	}
	pid := int(pi.ProcessId)
	_ = syscall.CloseHandle(pi.Thread)
	_ = syscall.CloseHandle(pi.Process)
	return pid, nil
}
