//go:build windows

package win32

import (
	_ "embed"
	"unsafe"
)

var procCreateIconFromResourceEx = user32.NewProc("CreateIconFromResourceEx")

//go:embed icon16.png
var embeddedIcon16 []byte

//go:embed icon32.png
var embeddedIcon32 []byte

// buildStageIcon creates a crisp branded HICON from the embedded PNG icon resources
// (matching wla.ico, desktop shortcuts, and Chrome extension icons) for titlebar, taskbar, and tray.
func buildStageIcon(size int) uintptr {
	pngBytes := embeddedIcon32
	if size <= 16 && len(embeddedIcon16) > 0 {
		pngBytes = embeddedIcon16
	}
	if len(pngBytes) == 0 {
		return 0
	}
	hIcon, _, _ := procCreateIconFromResourceEx.Call(
		uintptr(unsafe.Pointer(&pngBytes[0])),
		uintptr(len(pngBytes)),
		1,          // fIcon = TRUE
		0x00030000, // dwVer
		uintptr(size),
		uintptr(size),
		0,
	)
	return hIcon
}
