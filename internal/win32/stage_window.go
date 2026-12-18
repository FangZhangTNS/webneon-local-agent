//go:build windows

package win32

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"

	"webllm-local-agent/internal/protocol"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	dwmapi   = windows.NewLazySystemDLL("dwmapi.dll")
	ole32    = windows.NewLazySystemDLL("ole32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")

	procRegisterClassExW          = user32.NewProc("RegisterClassExW")
	procUnregisterClassW          = user32.NewProc("UnregisterClassW")
	procCreateWindowExW           = user32.NewProc("CreateWindowExW")
	procDefWindowProcW            = user32.NewProc("DefWindowProcW")
	procShowWindow                = user32.NewProc("ShowWindow")
	procUpdateWindow              = user32.NewProc("UpdateWindow")
	procInvalidateRect            = user32.NewProc("InvalidateRect")
	procDestroyWindow             = user32.NewProc("DestroyWindow")
	procPostQuitMessage           = user32.NewProc("PostQuitMessage")
	procGetMessageW               = user32.NewProc("GetMessageW")
	procTranslateMessage          = user32.NewProc("TranslateMessage")
	procDispatchMessageW          = user32.NewProc("DispatchMessageW")
	procPostMessageW              = user32.NewProc("PostMessageW")
	procGetWindowLongPtrW         = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtrW         = user32.NewProc("SetWindowLongPtrW")
	procGetClientRect             = user32.NewProc("GetClientRect")
	procGetWindowRect             = user32.NewProc("GetWindowRect")
	procSetWindowPos              = user32.NewProc("SetWindowPos")
	procIsIconic                  = user32.NewProc("IsIconic")
	procIsWindowVisible           = user32.NewProc("IsWindowVisible")
	procGetParent                 = user32.NewProc("GetParent")
	procGetClassNameW             = user32.NewProc("GetClassNameW")
	procEnumChildWindows          = user32.NewProc("EnumChildWindows")
	procClientToScreen            = user32.NewProc("ClientToScreen")
	procGetForegroundWindow       = user32.NewProc("GetForegroundWindow")
	procSetForegroundWindow       = user32.NewProc("SetForegroundWindow")
	procIsZoomed                  = user32.NewProc("IsZoomed")
	procGetWindowPlacement        = user32.NewProc("GetWindowPlacement")
	procSetWindowPlacement        = user32.NewProc("SetWindowPlacement")
	procMonitorFromWindow         = user32.NewProc("MonitorFromWindow")
	procMonitorFromRect           = user32.NewProc("MonitorFromRect")
	procGetMonitorInfoW           = user32.NewProc("GetMonitorInfoW")
	procGetSystemMetrics          = user32.NewProc("GetSystemMetrics")
	procGetDpiForSystem           = user32.NewProc("GetDpiForSystem")
	procLoadIconW                 = user32.NewProc("LoadIconW")
	procDestroyIcon               = user32.NewProc("DestroyIcon")
	procLoadCursorW               = user32.NewProc("LoadCursorW")
	procCreatePopupMenu           = user32.NewProc("CreatePopupMenu")
	procAppendMenuW               = user32.NewProc("AppendMenuW")
	procTrackPopupMenu            = user32.NewProc("TrackPopupMenu")
	procDestroyMenu               = user32.NewProc("DestroyMenu")
	procGetCursorPos              = user32.NewProc("GetCursorPos")
	procSetProcessDpiAwarenessCtx = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetKeyState               = user32.NewProc("GetKeyState")
	procFlashWindowEx             = user32.NewProc("FlashWindowEx")
	procCreateSolidBrush          = gdi32.NewProc("CreateSolidBrush")
	procDeleteObject              = gdi32.NewProc("DeleteObject")
	procDwmSetWindowAttribute     = dwmapi.NewProc("DwmSetWindowAttribute")
	procCoInitializeEx            = ole32.NewProc("CoInitializeEx")
	procCoUninitialize            = ole32.NewProc("CoUninitialize")
	procGetModuleHandleW          = kernel32.NewProc("GetModuleHandleW")
	procRtlMoveMemory             = kernel32.NewProc("RtlMoveMemory")
	procShellNotifyIconW          = shell32.NewProc("Shell_NotifyIconW")

	stageWndProcCallback = windows.NewCallback(stageWndProc)
)

const (
	wsOverlapped       = 0x00000000
	wsPopup            = 0x80000000
	wsCaption          = 0x00C00000
	wsSysMenu          = 0x00080000
	wsThickFrame       = 0x00040000
	wsMinimizeBox      = 0x00020000
	wsMaximizeBox      = 0x00010000
	wsOverlappedWindow = wsOverlapped | wsCaption | wsSysMenu | wsThickFrame | wsMinimizeBox | wsMaximizeBox

	wsExAppWindow = 0x00040000

	swShowNormal      = 1
	swShowMaximized   = 3
	swShowNoActivate  = 4
	swShowMinNoActive = 7
	swHide            = 0
	swRestore         = 9

	swpNoSize       = 0x0001
	swpNoMove       = 0x0002
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010
	swpFrameChanged = 0x0020
	swpShowWindow   = 0x0040

	hwndTop       = uintptr(0)
	hwndTopmost   = ^uintptr(0) // -1
	hwndBottom    = uintptr(1)
	hwndNoTopmost = ^uintptr(1) // -2

	gwlStyle = ^uintptr(15) // -16

	wmNull          = 0x0000
	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmClose         = 0x0010
	wmShowWindow    = 0x0018
	wmContextMenu   = 0x007B
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmMoving        = 0x0216
	wmDPIChanged    = 0x02E0
	wmApp           = 0x8000
	wmAppDispatch   = wmApp + 1
	wmAppTray       = wmApp + 2

	sizeRestored  = 0
	sizeMinimized = 1
	sizeMaximized = 2

	monitorDefaultToNull    = 0
	monitorDefaultToPrimary = 1
	monitorDefaultToNearest = 2

	defaultDPI = 96

	nimAdd    = 0x00000000
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString       = 0x00000000
	tpmRightButton = 0x0002
	tpmNoNotify    = 0x0080
	tpmReturnCmd   = 0x0100

	trayIconID  = 1
	trayCmdShow = 1001
	trayCmdQuit = 1002

	wpfRestoreToMaximized = 0x0002

	smCxScreen = 0
	smCyScreen = 1

	idiApplication = 32512
	idcArrow       = 32512

	vkReturn = 0x0D
	vkMenu   = 0x12
	vkF11    = 0x7A

	dwmwaUseImmersiveDarkModeBefore20H1 = 19
	dwmwaUseImmersiveDarkMode           = 20
	coinitApartmentThreaded             = 0x2

	restoreReflowScript = "requestAnimationFrame(()=>{void document.body.offsetHeight;})"

	flashwTray = 0x00000002
)

type flashwInfo struct {
	CbSize    uint32
	Hwnd      uintptr
	DwFlags   uint32
	UCount    uint32
	DwTimeout uint32
}

type rect struct {
	Left, Top, Right, Bottom int32
}

type point struct {
	X, Y int32
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type monitorInfo struct {
	CbSize    uint32
	RcMonitor rect
	RcWork    rect
	DwFlags   uint32
}

type windowPlacement struct {
	Length           uint32
	Flags            uint32
	ShowCmd          uint32
	PtMinPosition    point
	PtMaxPosition    point
	RcNormalPosition rect
}

type notifyIconDataW struct {
	CbSize           uint32
	Hwnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

var (
	winRegistryMu sync.RWMutex
	winRegistry   = map[uintptr]*StageWindow{}
)

type StageWindowConfig struct {
	Language      func() string
	Title         string
	Width         int32
	Height        int32
	DataPath      string
	URL           string
	LaunchState   protocol.LaunchState
	InitialMode   protocol.WindowMode
	Debug         bool
	OnModeChanged func(mode protocol.WindowMode)
	OnReady       func()
}

type StageWindow struct {
	cfg                 StageWindowConfig
	hwnd                uintptr
	publicHWND          atomic.Uintptr
	chromium            *edge.Chromium
	mode                protocol.WindowMode
	pendingMode         protocol.WindowMode
	savedRect           rect
	hasSavedRect        bool
	inBorderless        bool
	alwaysOnTop         bool
	uiHost              uintptr
	restoreSync         restoreSyncState
	suppressRestoreSync bool
	webViewReady        bool
	darkTitleBar        bool
	trayAdded           bool
	restoreOps          *webViewRestoreOps
	applyDarkTitleBarFn func(hwnd uintptr, dark bool)
	setWindowPosFn      func(hwnd uintptr, rc rect, flags uintptr)
	revealFromTrayFn    func()
	quitFromTrayFn      func()
	showTrayMenuFn      func()
	postMessageFn       func(hwnd, message, wp, lp uintptr)
	dispatchMu          sync.Mutex
	dispatchQueue       []func()
	closed              chan struct{}
}

type restoreSyncState struct {
	needsSync  bool
	hasBounds  bool
	lastBounds rect
}

type webViewRestoreOps struct {
	ready           func() bool
	clientRect      func() (rect, bool)
	putIsVisible    func(bool)
	notifyPosChange func()
	putBounds       func(rect)
	resize          func()
	invalidate      func()
	update          func()
	eval            func(string)
}

func newRestoreSyncState(launchState protocol.LaunchState) restoreSyncState {
	// Parent HWND is always created hidden (no WS_VISIBLE) before WebView2 Embed(hwnd),
	// so every launch state requires an explicit visibility/bounds sync once shown.
	_ = launchState
	return restoreSyncState{needsSync: true}
}

func (s *restoreSyncState) markNeedsSync() {
	s.needsSync = true
}

func (s *restoreSyncState) recordBounds(rc rect) {
	if rc.Right-rc.Left > 0 && rc.Bottom-rc.Top > 0 {
		s.lastBounds = rc
		s.hasBounds = true
	}
}

func (s *restoreSyncState) onSize(sizeType uintptr, visible bool, minimized bool) bool {
	if sizeType == sizeMinimized {
		s.needsSync = true
		return false
	}
	return (sizeType == sizeRestored || sizeType == sizeMaximized) && s.needsSync && visible && !minimized
}

func (s *restoreSyncState) onShowWindow(shown bool, minimized bool) bool {
	if !shown {
		s.needsSync = true
		return false
	}
	return s.needsSync && !minimized
}

func (s *restoreSyncState) consumeForRestore(current rect) (rect, bool) {
	s.needsSync = false
	width := current.Right - current.Left
	height := current.Bottom - current.Top
	if width > 2 && height > 2 && s.hasBounds && s.lastBounds == current {
		return rect{
			Left:   current.Left,
			Top:    current.Top,
			Right:  current.Right - 1,
			Bottom: current.Bottom,
		}, true
	}
	return rect{}, false
}

func (s *restoreSyncState) sync(ops webViewRestoreOps) bool {
	if ops.ready == nil || !ops.ready() {
		return false
	}
	rc, ok := ops.clientRect()
	if !ok || rc.Right-rc.Left <= 0 || rc.Bottom-rc.Top <= 0 {
		return false
	}
	nudgeRect, needNudge := s.consumeForRestore(rc)
	if ops.putIsVisible != nil {
		ops.putIsVisible(false)
		ops.putIsVisible(true)
	}
	if ops.notifyPosChange != nil {
		ops.notifyPosChange()
	}
	if needNudge && ops.putBounds != nil {
		ops.putBounds(nudgeRect)
	}
	if ops.resize != nil {
		ops.resize()
	}
	s.recordBounds(rc)
	if ops.invalidate != nil {
		ops.invalidate()
	}
	if ops.update != nil {
		ops.update()
	}
	if ops.eval != nil {
		ops.eval(restoreReflowScript)
	}
	return true
}

type webViewSettingsTarget interface {
	PutAreDefaultContextMenusEnabled(enabled bool) error
	PutAreDevToolsEnabled(enabled bool) error
}

func configureStageWebViewSettings(settings webViewSettingsTarget, debug bool) {
	if settings == nil {
		return
	}
	_ = settings.PutAreDefaultContextMenusEnabled(true)
	_ = settings.PutAreDevToolsEnabled(debug)
}

func NewStageWindow(cfg StageWindowConfig) *StageWindow {
	if cfg.Title == "" {
		cfg.Title = "WebNeon"
	}
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 760
	}
	if cfg.InitialMode == "" {
		cfg.InitialMode = protocol.ModeWindowed
	}
	if cfg.LaunchState == "" {
		cfg.LaunchState = protocol.LaunchMinimized
	}
	return &StageWindow{
		cfg:          cfg,
		mode:         protocol.ModeWindowed,
		restoreSync:  newRestoreSyncState(cfg.LaunchState),
		darkTitleBar: true,
		closed:       make(chan struct{}),
	}
}

func (w *StageWindow) Dispatch(fn func()) {
	w.dispatchMu.Lock()
	select {
	case <-w.closed:
		w.dispatchMu.Unlock()
		return
	default:
	}
	w.dispatchQueue = append(w.dispatchQueue, fn)
	hwnd := w.publicHWND.Load()
	w.dispatchMu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmAppDispatch, 0, 0)
	}
}

func (w *StageWindow) SetModeAsync(mode protocol.WindowMode, activate bool) {
	w.Dispatch(func() {
		w.applyMode(mode, activate)
	})
}

// SetAlwaysOnTopAsync pins or unpins the stage window above every other window.
func (w *StageWindow) SetAlwaysOnTopAsync(enabled bool) {
	w.Dispatch(func() {
		if w.hwnd == 0 {
			return
		}
		w.alwaysOnTop = enabled
		insertAfter := hwndNoTopmost
		if enabled {
			insertAfter = hwndTopmost
		}
		_, _, _ = procSetWindowPos.Call(w.hwnd, insertAfter, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
	})
}

// SetDarkTitleBar switches the native Win32 immersive dark title bar attribute on the UI thread.
func (w *StageWindow) SetDarkTitleBar(dark bool) {
	w.Dispatch(func() {
		w.applyDarkTitleBar(dark)
	})
}

func (w *StageWindow) applyDarkTitleBar(dark bool) {
	w.darkTitleBar = dark
	if w.hwnd == 0 {
		return
	}
	if w.applyDarkTitleBarFn != nil {
		w.applyDarkTitleBarFn(w.hwnd, dark)
		return
	}
	applyDwmDarkTitleBar(w.hwnd, dark)
	if w.isVisible() && !w.isMinimized() {
		_, _, _ = procSetWindowPos.Call(
			w.hwnd,
			0,
			0,
			0,
			0,
			0,
			swpNoMove|swpNoSize|swpNoZOrder|swpNoActivate|swpFrameChanged,
		)
	}
}

func applyDwmDarkTitleBar(hwnd uintptr, dark bool) {
	var darkMode int32
	if dark {
		darkMode = 1
	}
	r, _, _ := procDwmSetWindowAttribute.Call(
		hwnd,
		dwmwaUseImmersiveDarkMode,
		uintptr(unsafe.Pointer(&darkMode)),
		unsafe.Sizeof(darkMode),
	)
	if int32(r) < 0 {
		_, _, _ = procDwmSetWindowAttribute.Call(
			hwnd,
			dwmwaUseImmersiveDarkModeBefore20H1,
			uintptr(unsafe.Pointer(&darkMode)),
			unsafe.Sizeof(darkMode),
		)
	}
}

func (w *StageWindow) NotifyTaskbarAsync() {
	w.Dispatch(func() {
		if w.hwnd == 0 || !w.isMinimized() {
			return
		}
		info := flashwInfo{
			CbSize:  uint32(unsafe.Sizeof(flashwInfo{})),
			Hwnd:    w.hwnd,
			DwFlags: flashwTray,
			UCount:  1,
		}
		_, _, _ = procFlashWindowEx.Call(uintptr(unsafe.Pointer(&info)))
	})
}

func (w *StageWindow) HWND() uintptr {
	return w.publicHWND.Load()
}

const gwlExStyle = ^uintptr(19) // -20

func (w *StageWindow) WindowStatus() (hwnd uintptr, visible bool, iconic bool, appWindow bool) {
	hwnd = w.HWND()
	if hwnd == 0 {
		return 0, false, false, false
	}
	v, _, _ := procIsWindowVisible.Call(hwnd)
	i, _, _ := procIsIconic.Call(hwnd)
	ex, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
	return hwnd, v != 0, i != 0, (ex & wsExAppWindow) != 0
}

func (w *StageWindow) QuitAsync() {
	w.Dispatch(func() {
		if w.hwnd != 0 {
			_, _, _ = procPostMessageW.Call(w.hwnd, wmClose, 0, 0)
		}
	})
}

func stageWndProc(hwnd, message, wp, lp uintptr) uintptr {
	winRegistryMu.RLock()
	w := winRegistry[hwnd]
	winRegistryMu.RUnlock()

	if w == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, message, wp, lp)
		return r
	}

	switch message {
	case wmAppDispatch:
		w.drainDispatch()
		return 0
	case wmAppTray:
		w.handleTrayMessage(lp)
		return 0
	case wmDPIChanged:
		if lp != 0 {
			w.handleDPIChanged(readRectFromLParam(lp))
		}
		return 0
	case wmMove, wmMoving:
		if w.chromium != nil {
			_ = w.chromium.NotifyParentWindowPositionChanged()
		}
		return 0
	case wmShowWindow:
		if !w.suppressRestoreSync {
			if w.restoreSync.onShowWindow(wp != 0, w.isMinimized()) {
				w.syncWebViewOnRestore()
			}
		} else if wp == 0 {
			w.restoreSync.markNeedsSync()
		}
		r, _, _ := procDefWindowProcW.Call(hwnd, message, wp, lp)
		return r
	case wmSize:
		if wp == sizeMinimized {
			w.restoreSync.onSize(wp, false, true)
		} else {
			if w.chromium != nil {
				w.chromium.Resize()
			}
			if !w.suppressRestoreSync && w.restoreSync.onSize(wp, w.isVisible(), w.isMinimized()) {
				w.syncWebViewOnRestore()
			} else if w.chromium != nil {
				if rc, ok := w.clientRect(); ok {
					w.restoreSync.recordBounds(rc)
				}
			}
		}
		if wp == sizeRestored && w.pendingMode != "" {
			pm := w.pendingMode
			w.pendingMode = ""
			w.applyMode(pm, true)
		} else if wp == sizeMaximized && !w.inBorderless && w.mode != protocol.ModeBordered {
			w.mode = protocol.ModeBordered
			if w.cfg.OnModeChanged != nil {
				w.cfg.OnModeChanged(w.mode)
			}
		} else if wp == sizeRestored && !w.inBorderless && w.mode == protocol.ModeBordered {
			w.mode = protocol.ModeWindowed
			if w.cfg.OnModeChanged != nil {
				w.cfg.OnModeChanged(w.mode)
			}
		}
		return 0
	case wmClose:
		w.removeTrayIcon()
		if w.chromium != nil && w.chromium.GetController() != nil {
			(*webViewCOM)(unsafe.Pointer(w.chromium.GetController())).call(controllerClose)
		}
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		w.removeTrayIcon()
		w.stopDispatch()
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	default:
		r, _, _ := procDefWindowProcW.Call(hwnd, message, wp, lp)
		return r
	}
}

func (w *StageWindow) stopDispatch() {
	w.dispatchMu.Lock()
	defer w.dispatchMu.Unlock()
	select {
	case <-w.closed:
		return
	default:
		close(w.closed)
	}
	w.publicHWND.Store(0)
	w.dispatchQueue = nil
}

func (w *StageWindow) drainDispatch() {
	w.dispatchMu.Lock()
	q := w.dispatchQueue
	w.dispatchQueue = nil
	w.dispatchMu.Unlock()
	for _, fn := range q {
		fn()
	}
}

func (w *StageWindow) isMinimized() bool {
	if w.hwnd == 0 {
		return false
	}
	r, _, _ := procIsIconic.Call(w.hwnd)
	return r != 0
}

func (w *StageWindow) isVisible() bool {
	if w.hwnd == 0 {
		return false
	}
	r, _, _ := procIsWindowVisible.Call(w.hwnd)
	return r != 0
}

func (w *StageWindow) isMaximized() bool {
	if w.hwnd == 0 {
		return false
	}
	r, _, _ := procIsZoomed.Call(w.hwnd)
	return r != 0
}

func (w *StageWindow) clientRect() (rect, bool) {
	if w.hwnd == 0 {
		return rect{}, false
	}
	var rc rect
	r, _, _ := procGetClientRect.Call(w.hwnd, uintptr(unsafe.Pointer(&rc)))
	return rc, r != 0
}

func (w *StageWindow) defaultRestoreOps() webViewRestoreOps {
	return webViewRestoreOps{
		ready: func() bool {
			return w.hwnd != 0 && w.chromium != nil && w.chromium.GetController() != nil
		},
		clientRect: w.clientRect,
		putIsVisible: func(visible bool) {
			if w.chromium != nil {
				if ctrl := w.chromium.GetController(); ctrl != nil {
					_ = ctrl.PutIsVisible(visible)
				}
			}
		},
		notifyPosChange: func() {
			if w.chromium != nil {
				_ = w.chromium.NotifyParentWindowPositionChanged()
			}
		},
		putBounds: func(rc rect) {
			if w.chromium != nil {
				if ctrl := w.chromium.GetController(); ctrl != nil {
					_ = putControllerBounds((*webViewCOM)(unsafe.Pointer(ctrl)), rc)
				}
			}
		},
		resize: func() {
			if w.chromium != nil {
				w.chromium.Resize()
			}
		},
		invalidate: func() {
			if w.hwnd != 0 {
				_, _, _ = procInvalidateRect.Call(w.hwnd, 0, 0)
			}
		},
		update: func() {
			if w.hwnd != 0 {
				_, _, _ = procUpdateWindow.Call(w.hwnd)
			}
		},
		eval: func(script string) {
			if w.chromium != nil && w.webViewReady {
				w.chromium.Eval(script)
			}
		},
	}
}

// syncWebViewOnRestore forces WebView2 to rebind its DirectComposition surface to
// the now-visible HWND and bypasses PutBounds equality no-op when restoring from
// minimized or hidden state with unchanged client dimensions. Must run on UI thread.
func (w *StageWindow) syncWebViewOnRestore() bool {
	ops := w.defaultRestoreOps()
	if w.restoreOps != nil {
		ops = *w.restoreOps
	}
	return w.restoreSync.sync(ops)
}

func (w *StageWindow) saveNormalRect() {
	if w.inBorderless || w.isMinimized() || w.isMaximized() {
		return
	}
	var rc rect
	r, _, _ := procGetWindowRect.Call(w.hwnd, uintptr(unsafe.Pointer(&rc)))
	if r != 0 && rc.Right > rc.Left && rc.Bottom > rc.Top {
		w.savedRect = rc
		w.hasSavedRect = true
	}
}

func (w *StageWindow) currentMonitorInfo() (monitorInfo, bool) {
	hMon, _, _ := procMonitorFromWindow.Call(w.hwnd, monitorDefaultToNearest)
	if hMon == 0 {
		return monitorInfo{}, false
	}
	var mi monitorInfo
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi)))
	return mi, r != 0
}

func getSystemDPI() uint32 {
	if procGetDpiForSystem.Find() == nil {
		if r, _, _ := procGetDpiForSystem.Call(); r > 0 {
			return uint32(r)
		}
	}
	return defaultDPI
}

func scaleForDPI(px int32, dpi uint32) int32 {
	if px <= 0 || dpi == 0 || dpi == defaultDPI {
		return px
	}
	scaled := int32((int64(px)*int64(dpi) + int64(defaultDPI)/2) / int64(defaultDPI))
	if scaled <= 0 {
		return px
	}
	return scaled
}

func primaryWorkArea() rect {
	origin := rect{Left: 0, Top: 0, Right: 1, Bottom: 1}
	hMon, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&origin)), monitorDefaultToPrimary)
	if hMon != 0 {
		var mi monitorInfo
		mi.CbSize = uint32(unsafe.Sizeof(mi))
		if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 &&
			mi.RcWork.Right > mi.RcWork.Left && mi.RcWork.Bottom > mi.RcWork.Top {
			return mi.RcWork
		}
	}
	scrW, _, _ := procGetSystemMetrics.Call(smCxScreen)
	scrH, _, _ := procGetSystemMetrics.Call(smCyScreen)
	if scrW == 0 {
		scrW = 1280
	}
	if scrH == 0 {
		scrH = 760
	}
	return rect{Left: 0, Top: 0, Right: int32(scrW), Bottom: int32(scrH)}
}

// rectIntersectsVisibleWorkArea verifies that a restored window has an accessible
// titlebar and meaningful visible overlap inside a monitor's work area.
func rectIntersectsVisibleWorkArea(rc, work rect) bool {
	if rc.Right <= rc.Left || rc.Bottom <= rc.Top || work.Right <= work.Left || work.Bottom <= work.Top {
		return false
	}
	interLeft := max(rc.Left, work.Left)
	interTop := max(rc.Top, work.Top)
	interRight := min(rc.Right, work.Right)
	interBottom := min(rc.Bottom, work.Bottom)
	if interRight-interLeft < 80 || interBottom-interTop < 40 {
		return false
	}
	if rc.Top < work.Top-8 || rc.Top > work.Bottom-40 {
		return false
	}
	return true
}

// clampRectToWorkArea fits rc into work; if rc has no visible overlap with work,
// it centers the clamped rectangle inside work.
func clampRectToWorkArea(rc, work rect) rect {
	workW := work.Right - work.Left
	workH := work.Bottom - work.Top
	if workW <= 0 || workH <= 0 {
		return rc
	}
	w := rc.Right - rc.Left
	h := rc.Bottom - rc.Top
	if w <= 0 {
		w = min(int32(1280), workW)
	}
	if h <= 0 {
		h = min(int32(760), workH)
	}
	if w > workW {
		w = workW
	}
	if h > workH {
		h = workH
	}
	if !rectIntersectsVisibleWorkArea(rc, work) {
		left := work.Left + (workW-w)/2
		top := work.Top + (workH-h)/2
		return rect{Left: left, Top: top, Right: left + w, Bottom: top + h}
	}
	left, top := rc.Left, rc.Top
	if left < work.Left {
		left = work.Left
	}
	if top < work.Top {
		top = work.Top
	}
	if left+w > work.Right {
		left = work.Right - w
	}
	if top+h > work.Bottom {
		top = work.Bottom - h
	}
	return rect{Left: left, Top: top, Right: left + w, Bottom: top + h}
}

func (w *StageWindow) ensureRectVisible(rc rect) rect {
	if rc.Right > rc.Left && rc.Bottom > rc.Top {
		hMon, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&rc)), monitorDefaultToNull)
		if hMon != 0 {
			var mi monitorInfo
			mi.CbSize = uint32(unsafe.Sizeof(mi))
			if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
				if rectIntersectsVisibleWorkArea(rc, mi.RcWork) {
					return rc
				}
			}
		}
	}
	return clampRectToWorkArea(rc, primaryWorkArea())
}

func readRectFromLParam(lp uintptr) rect {
	var rc rect
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&rc)), lp, unsafe.Sizeof(rc))
	return rc
}

func (w *StageWindow) handleDPIChanged(suggested rect) {
	if w.hwnd == 0 || suggested.Right <= suggested.Left || suggested.Bottom <= suggested.Top {
		return
	}
	flags := uintptr(swpNoZOrder | swpNoActivate)
	if w.setWindowPosFn != nil {
		w.setWindowPosFn(w.hwnd, suggested, flags)
	} else {
		_, _, _ = procSetWindowPos.Call(
			w.hwnd,
			0,
			uintptr(suggested.Left),
			uintptr(suggested.Top),
			uintptr(suggested.Right-suggested.Left),
			uintptr(suggested.Bottom-suggested.Top),
			flags,
		)
	}
	if !w.inBorderless && !w.isMinimized() && !w.isMaximized() {
		w.savedRect = suggested
		w.hasSavedRect = true
	}
	if w.chromium != nil {
		_ = w.chromium.NotifyParentWindowPositionChanged()
		w.chromium.Resize()
	}
	if w.setWindowPosFn == nil {
		_, _, _ = procInvalidateRect.Call(w.hwnd, 0, 0)
		_, _, _ = procUpdateWindow.Call(w.hwnd)
	}
}

func buildNotifyIconData(hwnd, hIcon uintptr, tip string) notifyIconDataW {
	nid := notifyIconDataW{
		CbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
		Hwnd:             hwnd,
		UID:              trayIconID,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: wmAppTray,
		HIcon:            hIcon,
	}
	if tip == "" {
		tip = "WebNeon"
	}
	if utf16Tip, err := windows.UTF16FromString(tip); err == nil {
		n := min(len(utf16Tip), len(nid.SzTip)-1)
		copy(nid.SzTip[:n], utf16Tip[:n])
		nid.SzTip[len(nid.SzTip)-1] = 0
	}
	return nid
}

func (w *StageWindow) addTrayIcon(hIcon uintptr) bool {
	if w.hwnd == 0 || w.trayAdded {
		return w.trayAdded
	}
	nid := buildNotifyIconData(w.hwnd, hIcon, w.cfg.Title)
	r, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r != 0 {
		w.trayAdded = true
	}
	return w.trayAdded
}

func (w *StageWindow) removeTrayIcon() {
	if !w.trayAdded || w.hwnd == 0 {
		return
	}
	nid := notifyIconDataW{
		CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
		Hwnd:   w.hwnd,
		UID:    trayIconID,
	}
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	w.trayAdded = false
}

func (w *StageWindow) revealFromTray() {
	if w.revealFromTrayFn != nil {
		w.revealFromTrayFn()
		return
	}
	if w.hwnd == 0 {
		return
	}
	mode := w.mode
	if mode == "" {
		mode = protocol.ModeWindowed
	}
	w.applyMode(mode, true)
	_, _, _ = procSetForegroundWindow.Call(w.hwnd)
}

func (w *StageWindow) handleTrayCommand(cmd uintptr) {
	switch cmd {
	case trayCmdShow:
		w.revealFromTray()
	case trayCmdQuit:
		if w.quitFromTrayFn != nil {
			w.quitFromTrayFn()
			return
		}
		if w.hwnd != 0 {
			_, _, _ = procPostMessageW.Call(w.hwnd, wmClose, 0, 0)
		}
	}
}

func (w *StageWindow) trayLabels() (string, string) {
	lang := "auto"
	if w.cfg.Language != nil {
		lang = w.cfg.Language()
	}
	if lang == "auto" {
		if tags, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME); err == nil && len(tags) > 0 {
			lang, _, _ = strings.Cut(tags[0], "-")
		}
	}
	if strings.EqualFold(lang, "zh") {
		return "\u663e\u793a\u7a97\u53e3", "\u9000\u51fa"
	}
	return "Show Window", "Quit"
}

func (w *StageWindow) showTrayMenu() {
	if w.showTrayMenuFn != nil {
		w.showTrayMenuFn()
		return
	}
	if w.hwnd == 0 {
		return
	}
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	show, quit := w.trayLabels()
	showLabel, _ := windows.UTF16PtrFromString(show)
	quitLabel, _ := windows.UTF16PtrFromString(quit)
	_, _, _ = procAppendMenuW.Call(hMenu, mfString, trayCmdShow, uintptr(unsafe.Pointer(showLabel)))
	_, _, _ = procAppendMenuW.Call(hMenu, mfString, trayCmdQuit, uintptr(unsafe.Pointer(quitLabel)))

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(w.hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightButton|tpmReturnCmd|tpmNoNotify,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		w.hwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(w.hwnd, wmNull, 0, 0)
	if cmd != 0 {
		w.handleTrayCommand(cmd)
	}
}

func (w *StageWindow) handleTrayMessage(lp uintptr) {
	switch lp & 0xFFFF {
	case wmLButtonDblClk:
		w.revealFromTray()
	case wmRButtonUp, wmContextMenu:
		w.showTrayMenu()
	}
}

func (w *StageWindow) postEarlyDispatch(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	if w.postMessageFn != nil {
		w.postMessageFn(hwnd, wmAppDispatch, 0, 0)
		return
	}
	_, _, _ = procPostMessageW.Call(hwnd, wmAppDispatch, 0, 0)
}

func (w *StageWindow) applyMode(mode protocol.WindowMode, activate bool) {
	if w.hwnd == 0 {
		return
	}
	wasMinimized := w.isMinimized()
	wasHidden := !w.isVisible()
	// If minimized and caller requested non-activating mode switch (CLI silent mode),
	// defer visual mode transition until user restores the window so we NEVER steal focus or pop up.
	if wasMinimized && !activate {
		w.restoreSync.markNeedsSync()
		w.mode = mode
		if mode == protocol.ModeBorderless {
			w.pendingMode = protocol.ModeBorderless
		} else {
			w.pendingMode = ""
			var wp windowPlacement
			wp.Length = uint32(unsafe.Sizeof(wp))
			if ok, _, _ := procGetWindowPlacement.Call(w.hwnd, uintptr(unsafe.Pointer(&wp))); ok != 0 {
				if mode == protocol.ModeBordered {
					wp.Flags |= wpfRestoreToMaximized
				} else {
					wp.Flags &^= wpfRestoreToMaximized
				}
				_, _, _ = procSetWindowPlacement.Call(w.hwnd, uintptr(unsafe.Pointer(&wp)))
			}
		}
		if w.cfg.OnModeChanged != nil {
			w.cfg.OnModeChanged(mode)
		}
		return
	}
	if wasHidden && !activate {
		w.restoreSync.markNeedsSync()
	}

	wasHiddenOrMinimized := wasHidden || wasMinimized
	prevSuppress := w.suppressRestoreSync
	if wasHiddenOrMinimized && activate {
		w.suppressRestoreSync = true
		defer func() { w.suppressRestoreSync = prevSuppress }()
	}

	w.pendingMode = ""

	switch mode {
	case protocol.ModeWindowed:
		w.inBorderless = false
		style, _, _ := procGetWindowLongPtrW.Call(w.hwnd, gwlStyle)
		style &^= wsPopup
		style |= wsOverlappedWindow
		_, _, _ = procSetWindowLongPtrW.Call(w.hwnd, gwlStyle, style)

		if w.isMaximized() || w.isMinimized() || (wasHidden && activate) {
			if activate {
				_, _, _ = procShowWindow.Call(w.hwnd, swRestore)
			} else {
				_, _, _ = procShowWindow.Call(w.hwnd, swShowNoActivate)
			}
		}
		rc := w.savedRect
		if !w.hasSavedRect {
			dpi := getSystemDPI()
			rc = rect{
				Left:   120,
				Top:    80,
				Right:  120 + scaleForDPI(w.cfg.Width, dpi),
				Bottom: 80 + scaleForDPI(w.cfg.Height, dpi),
			}
		}
		rc = w.ensureRectVisible(rc)
		w.savedRect = rc
		w.hasSavedRect = true
		flags := uintptr(swpFrameChanged | swpNoZOrder)
		if !activate {
			flags |= swpNoActivate
		}
		_, _, _ = procSetWindowPos.Call(
			w.hwnd,
			hwndNoTopmost,
			uintptr(rc.Left),
			uintptr(rc.Top),
			uintptr(rc.Right-rc.Left),
			uintptr(rc.Bottom-rc.Top),
			flags,
		)

	case protocol.ModeBordered:
		w.saveNormalRect()
		w.inBorderless = false
		style, _, _ := procGetWindowLongPtrW.Call(w.hwnd, gwlStyle)
		style &^= wsPopup
		style |= wsOverlappedWindow
		_, _, _ = procSetWindowLongPtrW.Call(w.hwnd, gwlStyle, style)

		if activate {
			_, _, _ = procShowWindow.Call(w.hwnd, swShowMaximized)
		} else if mi, ok := w.currentMonitorInfo(); ok {
			// Fill work area with standard OS border/titlebar without activating.
			_, _, _ = procSetWindowPos.Call(
				w.hwnd,
				hwndNoTopmost,
				uintptr(mi.RcWork.Left),
				uintptr(mi.RcWork.Top),
				uintptr(mi.RcWork.Right-mi.RcWork.Left),
				uintptr(mi.RcWork.Bottom-mi.RcWork.Top),
				swpFrameChanged|swpNoZOrder|swpNoActivate,
			)
		}

	case protocol.ModeBorderless:
		w.saveNormalRect()
		if w.isMaximized() || w.isMinimized() || (wasHidden && activate) {
			if activate {
				_, _, _ = procShowWindow.Call(w.hwnd, swRestore)
			} else {
				_, _, _ = procShowWindow.Call(w.hwnd, swShowNoActivate)
			}
		}
		w.inBorderless = true
		style, _, _ := procGetWindowLongPtrW.Call(w.hwnd, gwlStyle)
		style &^= wsOverlappedWindow
		style |= wsPopup
		_, _, _ = procSetWindowLongPtrW.Call(w.hwnd, gwlStyle, style)

		if mi, ok := w.currentMonitorInfo(); ok {
			flags := uintptr(swpFrameChanged)
			insertAfter := hwndTop
			if !activate {
				flags |= swpNoActivate | swpNoZOrder
				insertAfter = hwndNoTopmost
			} else if wasHidden {
				flags |= swpShowWindow
			}
			_, _, _ = procSetWindowPos.Call(
				w.hwnd,
				insertAfter,
				uintptr(mi.RcMonitor.Left),
				uintptr(mi.RcMonitor.Top),
				uintptr(mi.RcMonitor.Right-mi.RcMonitor.Left),
				uintptr(mi.RcMonitor.Bottom-mi.RcMonitor.Top),
				flags,
			)
		}
	}

	w.mode = mode
	if w.alwaysOnTop && w.hwnd != 0 {
		_, _, _ = procSetWindowPos.Call(w.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
	}
	if w.chromium != nil {
		w.chromium.Resize()
	}
	if (wasHiddenOrMinimized || w.restoreSync.needsSync) && w.isVisible() && !w.isMinimized() {
		w.restoreSync.markNeedsSync()
		w.syncWebViewOnRestore()
	} else if w.chromium != nil {
		if rc, ok := w.clientRect(); ok {
			w.restoreSync.recordBounds(rc)
		}
	}
	if w.cfg.OnModeChanged != nil {
		w.cfg.OnModeChanged(mode)
	}
}

// Run creates the native Win32 window on a locked OS thread, embeds WebView2
// with pure black background and strict non-focus-stealing launch semantics,
// then runs the Win32 message loop until closed.
func (w *StageWindow) Run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer w.stopDispatch()

	const argsEnv = "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"
	args, err := appendBackgroundSwitches(os.Getenv(argsEnv))
	if err != nil {
		return fmt.Errorf("read WebView2 browser arguments: %w", err)
	}
	if err := os.Setenv(argsEnv, args); err != nil {
		return fmt.Errorf("set WebView2 background arguments: %w", err)
	}

	// Per-Monitor DPI Aware V2 (-4)
	_, _, _ = procSetProcessDpiAwarenessCtx.Call(^uintptr(3))
	hrCOM, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if hrCOM == 0 || hrCOM == 1 {
		defer procCoUninitialize.Call()
	}

	hInst, _, _ := procGetModuleHandleW.Call(0)
	hIcon := buildStageIcon(32)
	ownedIcon := hIcon != 0
	if ownedIcon {
		defer procDestroyIcon.Call(hIcon)
	} else {
		hIcon, _, _ = procLoadIconW.Call(0, idiApplication)
	}
	hIconSm := buildStageIcon(16)
	ownedIconSm := hIconSm != 0
	if ownedIconSm {
		defer procDestroyIcon.Call(hIconSm)
	} else {
		hIconSm = hIcon
	}
	hCursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	blackBrush, _, _ := procCreateSolidBrush.Call(0x00000000)
	if blackBrush != 0 {
		defer procDeleteObject.Call(blackBrush)
	}

	className, err := windows.UTF16PtrFromString("WebLLMLocalAgentWindowClass")
	if err != nil {
		return err
	}
	titlePtr, err := windows.UTF16PtrFromString(w.cfg.Title)
	if err != nil {
		return err
	}

	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   stageWndProcCallback,
		HInstance:     hInst,
		HIcon:         hIcon,
		HIconSm:       hIconSm,
		HCursor:       hCursor,
		HbrBackground: blackBrush,
		LpszClassName: className,
	}
	if atom, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom != 0 {
		defer procUnregisterClassW.Call(uintptr(unsafe.Pointer(className)), hInst)
	}

	dpi := getSystemDPI()
	initW := scaleForDPI(w.cfg.Width, dpi)
	initH := scaleForDPI(w.cfg.Height, dpi)
	work := primaryWorkArea()
	initRect := clampRectToWorkArea(rect{
		Left:   work.Left + (work.Right-work.Left-initW)/2,
		Top:    work.Top + (work.Bottom-work.Top-initH)/2,
		Right:  work.Left + (work.Right-work.Left-initW)/2 + initW,
		Bottom: work.Top + (work.Bottom-work.Top-initH)/2 + initH,
	}, work)
	posX := initRect.Left
	posY := initRect.Top
	winW := initRect.Right - initRect.Left
	winH := initRect.Bottom - initRect.Top

	// Created hidden (no WS_VISIBLE) with WS_EX_APPWINDOW so it reliably gets a taskbar button.
	hwnd, _, createErr := procCreateWindowExW.Call(
		wsExAppWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		uintptr(posX),
		uintptr(posY),
		uintptr(winW),
		uintptr(winH),
		0,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW failed: %v", createErr)
	}
	w.hwnd = hwnd
	w.savedRect = initRect
	w.hasSavedRect = true
	defer func() {
		if w.hwnd != 0 {
			_, _, _ = procDestroyWindow.Call(w.hwnd)
			w.hwnd = 0
		}
	}()

	winRegistryMu.Lock()
	winRegistry[hwnd] = w
	winRegistryMu.Unlock()
	w.publicHWND.Store(hwnd)
	// Drain any Dispatch callbacks that were queued before hwnd existed.
	w.postEarlyDispatch(hwnd)

	w.addTrayIcon(hIconSm)
	defer w.removeTrayIcon()

	// Enable dark titlebar on Windows 10/11
	w.applyDarkTitleBar(true)

	defer func() {
		winRegistryMu.Lock()
		delete(winRegistry, hwnd)
		winRegistryMu.Unlock()
	}()

	chromium := edge.NewChromium()
	chromium.DataPath = w.cfg.DataPath
	chromium.AcceleratorKeyCallback = func(vkey uint) bool {
		switch vkey {
		case vkF11:
			next := protocol.ModeBorderless
			if w.mode == protocol.ModeBorderless {
				next = protocol.ModeWindowed
			}
			w.applyMode(next, true)
			return true
		case vkReturn:
			altState, _, _ := procGetKeyState.Call(vkMenu)
			if int16(altState) < 0 {
				next := protocol.ModeBordered
				if w.mode == protocol.ModeBordered {
					next = protocol.ModeWindowed
				}
				w.applyMode(next, true)
				return true
			}
		}
		return false
	}
	w.chromium = chromium

	if !chromium.Embed(hwnd) {
		return fmt.Errorf("WebView2 Embed failed; ensure Microsoft Edge WebView2 Runtime is installed")
	}
	w.webViewReady = true
	if settings, err := chromium.GetSettings(); err == nil && settings != nil {
		configureStageWebViewSettings(settings, w.cfg.Debug)
		(*webViewCOM)(unsafe.Pointer(settings)).call(2)
	}
	if ctrl := chromium.GetController(); ctrl != nil {
		if ctrl2 := ctrl.GetICoreWebView2Controller2(); ctrl2 != nil {
			_ = ctrl2.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{A: 255, R: 0, G: 0, B: 0})
			(*webViewCOM)(unsafe.Pointer(ctrl2)).call(2)
		}
	}

	chromium.Resize()
	if rc, ok := w.clientRect(); ok {
		w.restoreSync.recordBounds(rc)
	}
	chromium.Navigate(w.cfg.URL)

	// Reveal window strictly according to launchState WITHOUT stealing focus for minimized/background!
	// Call ShowWindow twice so Windows never overrides the first call with STARTUPINFO.wShowWindow.
	switch w.cfg.LaunchState {
	case protocol.LaunchNormal:
		_, _, _ = procShowWindow.Call(hwnd, swShowNormal)
		_, _, _ = procShowWindow.Call(hwnd, swShowNormal)
		_, _, _ = procUpdateWindow.Call(hwnd)
		if w.cfg.InitialMode != protocol.ModeWindowed {
			w.applyMode(w.cfg.InitialMode, true)
		}
		// Parent HWND was created hidden before chromium.Embed(hwnd); newer Edge WebView2
		// runtimes leave controller IsVisible=false (black screen) until explicitly synced.
		w.restoreSync.markNeedsSync()
		w.syncWebViewOnRestore()
	case protocol.LaunchBackground:
		// Background means fully hidden: no taskbar button, no focus steal and no
		// stray black window on screen. `aconf mode ... --activate` reveals it later.
		w.suppressRestoreSync = true
		w.restoreSync.markNeedsSync()
		_, _, _ = procShowWindow.Call(hwnd, swHide)
		if w.cfg.InitialMode != protocol.ModeWindowed {
			w.applyMode(w.cfg.InitialMode, false)
		}
		w.restoreSync.markNeedsSync()
		w.suppressRestoreSync = false
	default: // protocol.LaunchMinimized
		w.suppressRestoreSync = true
		w.restoreSync.markNeedsSync()
		_, _, _ = procShowWindow.Call(hwnd, swShowMinNoActive)
		_, _, _ = procShowWindow.Call(hwnd, swShowMinNoActive)
		if w.cfg.InitialMode != protocol.ModeWindowed {
			w.applyMode(w.cfg.InitialMode, false)
		}
		w.restoreSync.markNeedsSync()
		w.suppressRestoreSync = false
	}

	if w.cfg.OnReady != nil {
		w.cfg.OnReady()
	}

	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}
