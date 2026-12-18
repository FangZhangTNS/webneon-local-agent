//go:build windows

package ipc

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"
)

var (
	k32                = windows.NewLazySystemDLL("kernel32.dll")
	procIsProcessInJob = k32.NewProc("IsProcessInJob")
)

const (
	createBreakawayFromJob = 0x01000000
	swcDesktop             = 8
	swfoNeedDispatch       = 1
)

func isCurrentProcessInJob() bool {
	var inJob int32
	r, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob)))
	return r != 0 && inJob != 0
}

func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n\v\"") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			backslashes++
		case '"':
			for j := 0; j < backslashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
		default:
			for j := 0; j < backslashes; j++ {
				b.WriteByte('\\')
			}
			backslashes = 0
			b.WriteByte(s[i])
		}
	}
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func joinWindowsArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quoteArg(a)
	}
	return strings.Join(quoted, " ")
}

// launchViaExplorerDesktop delegates process creation to explorer.exe's desktop
// IShellDispatch2::ShellExecute (out-of-proc COM), cleanly escaping any non-breakaway
// Windows Job Object (e.g. AI agent run_command runners) while honoring showCmd.
func launchViaExplorerDesktop(exePath string, args []string, workDir string, showCmd int) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := ole.CoInitializeEx(0, ole.COINIT_APARTMENTTHREADED); err != nil {
		oleErr, ok := err.(*ole.OleError)
		if !ok || (oleErr.Code() != 1 && oleErr.Code() != 0x80010106) {
			return fmt.Errorf("CoInitializeEx: %w", err)
		}
	} else {
		defer ole.CoUninitialize()
	}

	clsidShellWindows := ole.NewGUID("{9BA05972-F6A8-11CF-A442-00A0C90A8F39}")
	iidShellWindows := ole.NewGUID("{85CB6900-4D95-11CF-960C-0080C7F4EE85}")
	unk, err := ole.CreateInstance(clsidShellWindows, iidShellWindows)
	if err != nil {
		return fmt.Errorf("CreateInstance IShellWindows: %w", err)
	}
	defer unk.Release()

	// IShellWindows::FindWindowSW is vtable index 15.
	swPtr := uintptr(unsafe.Pointer(unk))
	vtbl := *(**[32]uintptr)(unsafe.Pointer(unk))
	findWindowSW := vtbl[15]

	var empty1, empty2 ole.VARIANT
	ole.VariantInit(&empty1)
	ole.VariantInit(&empty2)
	var hwnd int32
	var desktopDisp *ole.IDispatch
	hr, _, _ := syscall.SyscallN(
		findWindowSW,
		swPtr,
		uintptr(unsafe.Pointer(&empty1)),
		uintptr(unsafe.Pointer(&empty2)),
		swcDesktop,
		uintptr(unsafe.Pointer(&hwnd)),
		swfoNeedDispatch,
		uintptr(unsafe.Pointer(&desktopDisp)),
	)
	if int32(hr) < 0 || desktopDisp == nil {
		return fmt.Errorf("IShellWindows::FindWindowSW failed: 0x%08x", uint32(hr))
	}
	defer desktopDisp.Release()

	docVar, err := oleutil.GetProperty(desktopDisp, "Document")
	if err != nil {
		return fmt.Errorf("desktop.Document: %w", err)
	}
	defer docVar.Clear()

	appVar, err := oleutil.GetProperty(docVar.ToIDispatch(), "Application")
	if err != nil {
		return fmt.Errorf("desktop.Document.Application: %w", err)
	}
	defer appVar.Clear()

	argLine := joinWindowsArgs(args)
	res, err := oleutil.CallMethod(appVar.ToIDispatch(), "ShellExecute", exePath, argLine, workDir, "open", showCmd)
	if err != nil {
		return fmt.Errorf("explorer ShellExecute: %w", err)
	}
	if res != nil {
		res.Clear()
	}
	return nil
}
