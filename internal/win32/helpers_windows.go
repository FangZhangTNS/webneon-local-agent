//go:build windows

package win32

import (
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func appendBackgroundSwitches(existing string) (string, error) {
	args, err := windows.DecomposeCommandLine("wla-desktop " + existing)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(args))
	for _, arg := range args[1:] {
		name, _, _ := strings.Cut(arg, "=")
		seen[name] = true
	}
	for _, arg := range []string{
		"--disable-renderer-backgrounding",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
	} {
		if !seen[arg] {
			if existing != "" {
				existing += " "
			}
			existing += arg
		}
	}
	return existing, nil
}

const controllerSetBounds = 6

func putControllerBounds(controller *webViewCOM, bounds rect) uintptr {
	switch runtime.GOARCH {
	case "386":
		return controller.call(controllerSetBounds, uintptr(bounds.Left), uintptr(bounds.Top), uintptr(bounds.Right), uintptr(bounds.Bottom))
	case "arm64":
		words := (*[2]uint64)(unsafe.Pointer(&bounds))
		return controller.call(controllerSetBounds, uintptr(words[0]), uintptr(words[1]))
	default:
		return controller.call(controllerSetBounds, uintptr(unsafe.Pointer(&bounds)))
	}
}
