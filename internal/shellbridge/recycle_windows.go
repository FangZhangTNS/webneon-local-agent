//go:build windows

package shellbridge

import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	foDelete          = 0x0003
	fofSilent         = 0x0004
	fofNoConfirmation = 0x0010
	fofAllowUndo      = 0x0040
	fofNoErrorUI      = 0x0400
)

type shFileOpStructW struct {
	hwnd                  uintptr
	wFunc                 uint32
	pFrom                 *uint16
	pTo                   *uint16
	fFlags                uint16
	fAnyOperationsAborted int32
	hNameMappings         uintptr
	lpszProgressTitle     *uint16
}

var (
	shell32DLL          = syscall.NewLazyDLL("shell32.dll")
	procSHFileOperation = shell32DLL.NewProc("SHFileOperationW")
)

// moveToRecycleBin sends a file or directory to the Windows Recycle Bin using
// native SHFileOperationW (zero subprocesses, zero permanent deletion).
func moveToRecycleBin(absPath string) error {
	// SHFileOperationW requires a double-NUL terminated UTF-16 string.
	u16, err := syscall.UTF16FromString(absPath)
	if err != nil {
		return err
	}
	u16 = append(u16, 0)
	op := shFileOpStructW{
		wFunc:  foDelete,
		pFrom:  &u16[0],
		fFlags: fofAllowUndo | fofNoConfirmation | fofNoErrorUI | fofSilent,
	}
	ret, _, _ := procSHFileOperation.Call(uintptr(unsafe.Pointer(&op)))
	if ret != 0 {
		return fmt.Errorf("SHFileOperationW recycle failed (code=%d)", ret)
	}
	if op.fAnyOperationsAborted != 0 {
		return fmt.Errorf("recycle operation was aborted")
	}
	return nil
}
