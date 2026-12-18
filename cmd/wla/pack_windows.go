package main

import "golang.org/x/sys/windows"

// Expand 8.3 aliases without following links. Workspace.Resolve still checks
// both the requested path and its destination before a file can be packed.
func expandPackPath(path string) string {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return path
	}
	n, _ := windows.GetLongPathName(p, nil, 0)
	if n == 0 {
		return path
	}
	buf := make([]uint16, n)
	written, err := windows.GetLongPathName(p, &buf[0], n)
	if err != nil || written == 0 || written >= n {
		return path
	}
	return windows.UTF16ToString(buf[:written])
}
