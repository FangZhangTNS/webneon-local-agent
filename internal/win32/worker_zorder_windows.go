//go:build windows

package win32

import (
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procEnumWindows     = user32.NewProc("EnumWindows")
	procGetWindowTextW  = user32.NewProc("GetWindowTextW")
	procGetDpiForWindow = user32.NewProc("GetDpiForWindow")
)

const swpNoOwnerZOrder = 0x0200

// ChromeWindowBounds represents the logical DIP coordinates reported by chrome.windows.get.
type ChromeWindowBounds struct {
	Left   int `json:"left"`
	Top    int `json:"top"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// matchesChromeWindowBounds checks whether a Win32 RECT (either physical pixels at dpi or
// DPI-virtualized logical pixels) matches Chrome's reported logical DIP bounds.
func matchesChromeWindowBounds(r rect, dpi uint32, want ChromeWindowBounds) bool {
	if want.Width <= 0 || want.Height <= 0 {
		return false
	}
	rawW := int(r.Right - r.Left)
	rawH := int(r.Bottom - r.Top)
	if rawW <= 0 || rawH <= 0 {
		return false
	}
	const posTol = 32
	const sizeTol = 40
	// Case 1: Direct logical-pixel match (96 DPI or DPI-unaware process).
	if absInt(int(r.Left)-want.Left) <= posTol &&
		absInt(int(r.Top)-want.Top) <= posTol &&
		absInt(rawW-want.Width) <= sizeTol &&
		absInt(rawH-want.Height) <= sizeTol {
		return true
	}
	// Case 2: Physical-pixel match on HiDPI monitors (Per-Monitor DPI aware process).
	if dpi > 0 && dpi != 96 {
		dipLeft := (int(r.Left) * 96) / int(dpi)
		dipTop := (int(r.Top) * 96) / int(dpi)
		dipW := (rawW * 96) / int(dpi)
		dipH := (rawH * 96) / int(dpi)
		if absInt(dipLeft-want.Left) <= posTol &&
			absInt(dipTop-want.Top) <= posTol &&
			absInt(dipW-want.Width) <= sizeTol &&
			absInt(dipH-want.Height) <= sizeTol {
			return true
		}
	}
	return false
}

type windowSearch struct {
	bounds  ChromeWindowBounds
	matched uintptr
}

// Windows callback slots are never freed. Pass the per-call state to one synchronous callback.
var matchWorkerWindow = windows.NewCallback(func(hwnd uintptr, search *windowSearch) uintptr {
	vis, _, _ := procIsWindowVisible.Call(hwnd)
	if vis == 0 {
		return 1
	}
	iconic, _, _ := procIsIconic.Call(hwnd)
	if iconic != 0 {
		return 1
	}
	zoomed, _, _ := procIsZoomed.Call(hwnd)
	if zoomed != 0 {
		return 1
	}
	var clsBuf [64]uint16
	nCls, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&clsBuf[0])), uintptr(len(clsBuf)))
	if nCls == 0 || windows.UTF16ToString(clsBuf[:nCls]) != "Chrome_WidgetWin_1" {
		return 1
	}
	var r rect
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return 1
	}
	var dpi uint32 = 96
	if procGetDpiForWindow.Find() == nil {
		if d, _, _ := procGetDpiForWindow.Call(hwnd); d >= 72 && d <= 480 {
			dpi = uint32(d)
		}
	}
	if !matchesChromeWindowBounds(r, dpi, search.bounds) {
		return 1
	}
	var titleBuf [256]uint16
	nTitle, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&titleBuf[0])), uintptr(len(titleBuf)))
	title := strings.ToLower(windows.UTF16ToString(titleBuf[:nTitle]))
	if title != "" && !strings.Contains(title, "gemini") && !strings.Contains(title, "google chrome") && !strings.Contains(title, "about:blank") {
		return 1
	}
	if search.matched != 0 {
		search.matched = 0
		return 0 // Several overlapping windows: ownership is ambiguous.
	}
	search.matched = hwnd
	return 1
})

func SinkChromeWorkerWindow(bounds ChromeWindowBounds) bool {
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return false
	}
	search := windowSearch{bounds: bounds}
	ok, _, _ := procEnumWindows.Call(matchWorkerWindow, uintptr(unsafe.Pointer(&search)))
	runtime.KeepAlive(&search)
	if ok == 0 || search.matched == 0 {
		return false
	}
	res, _, _ := procSetWindowPos.Call(
		search.matched,
		hwndBottom,
		0,
		0,
		0,
		0,
		uintptr(swpNoMove|swpNoSize|swpNoActivate|swpNoOwnerZOrder),
	)
	return res != 0
}
