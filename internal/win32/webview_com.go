//go:build windows

package win32

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type webViewCOM struct {
	vtbl *[128]uintptr
}

//go:uintptrescapes
func (obj *webViewCOM) call(index int, args ...uintptr) uintptr {
	params := make([]uintptr, 1, len(args)+1)
	params[0] = uintptr(unsafe.Pointer(obj))
	params = append(params, args...)
	result, _, _ := syscall.SyscallN(obj.vtbl[index], params...)
	runtime.KeepAlive(obj)
	return result
}

func checkHRESULT(method string, result uintptr) error {
	if int32(result) < 0 {
		return fmt.Errorf("%s failed: HRESULT 0x%08x", method, uint32(result))
	}
	return nil
}

func (obj *webViewCOM) getObject(index int, method string) (*webViewCOM, error) {
	var out *webViewCOM
	result := obj.call(index, uintptr(unsafe.Pointer(&out)))
	if err := checkHRESULT(method, result); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, fmt.Errorf("%s returned a null COM pointer", method)
	}
	return out, nil
}

func (obj *webViewCOM) getString(index int) string {
	var out *uint16
	result := obj.call(index, uintptr(unsafe.Pointer(&out)))
	if int32(result) < 0 || out == nil {
		return ""
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(out))
	return windows.UTF16PtrToString(out)
}

func (obj *webViewCOM) getBool(index int) bool {
	var value uint32
	return int32(obj.call(index, uintptr(unsafe.Pointer(&value)))) >= 0 && value != 0
}

func boolArg(value bool) uintptr {
	if value {
		return 1
	}
	return 0
}

type webViewHandler struct {
	vtbl    *[4]uintptr
	iid     windows.GUID
	refs    atomic.Uint32
	done    atomic.Bool
	oneShot bool
	invoke  func(uintptr, unsafe.Pointer)
	pin     runtime.Pinner
}

var (
	iidIUnknown   = mustGUID("{00000000-0000-0000-C000-000000000046}")
	comHandlers   sync.Map
	callbackOnce  sync.Once
	callbackTable [4]uintptr
)

func mustGUID(value string) windows.GUID {
	iid, err := windows.GUIDFromString(value)
	if err != nil {
		panic(err)
	}
	return iid
}

func newWebViewHandler(iid windows.GUID, oneShot bool, invoke func(uintptr, unsafe.Pointer)) *webViewHandler {
	callbackOnce.Do(func() {
		callbackTable = [4]uintptr{
			windows.NewCallback(func(handler *webViewHandler, iid *windows.GUID, out *unsafe.Pointer) uintptr {
				if out == nil {
					return 0x80004003 // E_POINTER
				}
				*out = nil
				if iid == nil || (*iid != handler.iid && *iid != iidIUnknown) {
					return 0x80004002 // E_NOINTERFACE
				}
				handler.refs.Add(1)
				*out = unsafe.Pointer(handler)
				return 0
			}),
			windows.NewCallback(func(handler *webViewHandler) uintptr {
				return uintptr(handler.refs.Add(1))
			}),
			windows.NewCallback(func(handler *webViewHandler) uintptr {
				return handler.release()
			}),
			windows.NewCallback(func(handler *webViewHandler, code uintptr, value unsafe.Pointer) uintptr {
				if handler.oneShot {
					defer handler.complete()
				}
				handler.invoke(code, value)
				return 0
			}),
		}
	})
	handler := &webViewHandler{vtbl: &callbackTable, iid: iid, oneShot: oneShot, invoke: invoke}
	handler.refs.Store(1)
	handler.pin.Pin(handler)
	// COM may invoke the callback after its Go caller returns or times out.
	comHandlers.Store(handler, struct{}{})
	return handler
}

func (handler *webViewHandler) release() uintptr {
	remaining := handler.refs.Add(^uint32(0))
	if remaining == 0 {
		handler.pin.Unpin()
		comHandlers.Delete(handler)
	}
	return uintptr(remaining)
}

func (handler *webViewHandler) complete() {
	if handler.done.CompareAndSwap(false, true) {
		handler.release()
	}
}
