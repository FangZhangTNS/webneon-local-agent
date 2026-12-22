package shellbridge

import (
	"context"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const edgeSupported = true

var (
	edgeUser       = windows.NewLazySystemDLL("user32.dll")
	edgeDPI        = edgeUser.NewProc("SetThreadDpiAwarenessContext")
	edgeMonitorDPI = windows.NewLazySystemDLL("shcore.dll").NewProc("GetDpiForMonitor")
	edgeMetrics    = edgeUser.NewProc("GetSystemMetricsForDpi")
	edgeMonitors   = edgeUser.NewProc("EnumDisplayMonitors")
	edgeInfo       = edgeUser.NewProc("GetMonitorInfoW")
	edgeTitle      = edgeUser.NewProc("GetWindowTextW")
	edgeIconic     = edgeUser.NewProc("IsIconic")
	edgeForeground = edgeUser.NewProc("GetForegroundWindow")
	edgeGetPos     = edgeUser.NewProc("GetWindowPlacement")
	edgeSetPos     = edgeUser.NewProc("SetWindowPlacement")
	edgeSetWinPos  = edgeUser.NewProc("SetWindowPos")
	edgeBounds     = edgeUser.NewProc("GetWindowRect")
	edgeShow       = edgeUser.NewProc("ShowWindow")
	edgeEnumWindow = windows.NewCallback(matchEdgeWindow)
	edgeEnumScreen = windows.NewCallback(readEdgeScreen)
)

type edgePlacement struct {
	size, flags, show uint32
	minPos, maxPos    [2]int32
	normal            edgeRect
}

type edgeSearch struct {
	tag   string
	hwnd  uintptr
	count int
}

func matchEdgeWindow(hwnd uintptr, search *edgeSearch) uintptr {
	if iconic, _, _ := edgeIconic.Call(hwnd); iconic == 0 {
		return 1
	}
	var class [64]uint16
	if _, err := windows.GetClassName(windows.HWND(hwnd), &class[0], int32(len(class))); err != nil || windows.UTF16ToString(class[:]) != "Chrome_WidgetWin_1" {
		return 1
	}
	if hasEdgeTag(hwnd, search.tag) {
		search.count++
		search.hwnd = hwnd
	}
	return 1
}

func hasEdgeTag(hwnd uintptr, tag string) bool {
	var title [512]uint16
	n, _, _ := edgeTitle.Call(hwnd, uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
	return n > 0 && strings.Contains(windows.UTF16ToString(title[:]), tag)
}

func readEdgeScreen(monitor, _, _ uintptr, screens *[]edgeScreen) uintptr {
	var info struct {
		size         uint32
		bounds, work edgeRect
		flags        uint32
	}
	info.size = uint32(unsafe.Sizeof(info))
	var x, y uint32
	ok, _, _ := edgeInfo.Call(monitor, uintptr(unsafe.Pointer(&info)))
	hr, _, _ := edgeMonitorDPI.Call(monitor, 0, uintptr(unsafe.Pointer(&x)), uintptr(unsafe.Pointer(&y)))
	if ok == 0 || hr != 0 || x == 0 || y == 0 {
		return 0
	}
	frame, _, _ := edgeMetrics.Call(32, uintptr(x))
	pad, _, _ := edgeMetrics.Call(92, uintptr(x))
	*screens = append(*screens, edgeScreen{info.bounds, info.work, int32(frame + pad)})
	return 1
}

func showWorkerEdge(ctx context.Context, tag string) error {
	if edgeDPI.Find() != nil || edgeMonitorDPI.Find() != nil || edgeMetrics.Find() != nil {
		return edgeFailure()
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	old, _, _ := edgeDPI.Call(^uintptr(3))
	if old == 0 {
		return edgeFailure()
	}
	defer edgeDPI.Call(old)
	var screens []edgeScreen
	if ok, _, _ := edgeMonitors.Call(0, 0, edgeEnumScreen, uintptr(unsafe.Pointer(&screens))); ok == 0 {
		return edgeFailure()
	}
	var search edgeSearch
	for limit := time.Now().Add(time.Second); ; {
		search = edgeSearch{tag: tag}
		if err := windows.EnumWindows(edgeEnumWindow, unsafe.Pointer(&search)); err != nil || search.count > 1 {
			return edgeFailure()
		}
		if search.count == 1 {
			break
		}
		if time.Now().After(limit) {
			return edgeFailure()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	hwnd := search.hwnd
	var pid uint32
	tid, err := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid)
	if err != nil || tid == 0 || pid == 0 {
		return edgeFailure()
	}
	same := func() bool {
		var current uint32
		id, err := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &current)
		return err == nil && current == pid && id == tid
	}
	minimized := func() bool { v, _, _ := edgeIconic.Call(hwnd); return v != 0 }
	focused := func() bool { v, _, _ := edgeForeground.Call(); return v == hwnd }
	var saved edgePlacement
	saved.size = uint32(unsafe.Sizeof(saved))
	if ok, _, _ := edgeGetPos.Call(hwnd, uintptr(unsafe.Pointer(&saved))); ok == 0 || !minimized() || focused() {
		return edgeFailure()
	}
	target, screen, ok := edgeCorner(screens, max(1024, saved.normal.right-saved.normal.left), max(720, saved.normal.bottom-saved.normal.top))
	if !ok || !hasEdgeTag(hwnd, tag) || budgetErr(ctx) != nil {
		return edgeFailure()
	}
	// WINDOWPLACEMENT uses workspace coordinates, GetWindowRect uses screen coordinates.
	dx, dy := screen.work.left-screen.bounds.left, screen.work.top-screen.bounds.top
	pos := saved
	pos.flags, pos.show = 0, 7
	pos.normal = edgeRect{target.left - dx, target.top - dy, target.right - dx, target.bottom - dy}
	if changed, _, _ := edgeSetPos.Call(hwnd, uintptr(unsafe.Pointer(&pos))); changed == 0 {
		return edgeFailure()
	}
	defer func() {
		if same() && minimized() {
			saved.show = 7
			edgeSetPos.Call(hwnd, uintptr(unsafe.Pointer(&saved)))
		}
	}()
	check := pos
	if read, _, _ := edgeGetPos.Call(hwnd, uintptr(unsafe.Pointer(&check))); read == 0 || check.normal != pos.normal || !same() || !minimized() || focused() || !hasEdgeTag(hwnd, tag) || budgetErr(ctx) != nil {
		return edgeFailure()
	}
	edgeShow.Call(hwnd, 4) // SW_SHOWNOACTIVATE
	// Keep the edge-render corner at the bottom of Z-order so it never rises over user windows.
	edgeSetWinPos.Call(hwnd, 1, 0, 0, 0, 0, 0x0001|0x0002|0x0010|0x0200) // HWND_BOTTOM, SWP_NOSIZE|SWP_NOMOVE|SWP_NOACTIVATE|SWP_NOOWNERZORDER
	defer func() {
		if same() && !minimized() && !focused() {
			edgeShow.Call(hwnd, 7) // SW_SHOWMINNOACTIVE
		}
	}()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	end := time.NewTimer(3 * time.Second)
	defer end.Stop()
	for {
		var actual edgeRect
		if read, _, _ := edgeBounds.Call(hwnd, uintptr(unsafe.Pointer(&actual))); read == 0 || actual != target || !same() || minimized() || focused() {
			return edgeFailure()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			return nil
		case <-tick.C:
		}
	}
}
