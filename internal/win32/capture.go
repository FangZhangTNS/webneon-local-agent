//go:build windows

package win32

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type CaptureClip struct {
	X      float64
	Y      float64
	Width  float64
	Height float64
}

const (
	controllerClose   = 24
	controllerGetView = 25
	viewDevTools      = 36
)

var iidDevToolsCompleted = mustGUID("{5c4889f0-5ef6-4c5a-952c-d8f1b92d0574}")

type cdpResult struct {
	json string
	err  error
}

func callDevTools(view *webViewCOM, method string, params []byte, done func(cdpResult)) {
	methodPtr, err := windows.UTF16PtrFromString(method)
	if err != nil {
		done(cdpResult{err: err})
		return
	}
	paramsPtr, err := windows.UTF16PtrFromString(string(params))
	if err != nil {
		done(cdpResult{err: err})
		return
	}
	handler := newWebViewHandler(iidDevToolsCompleted, true, func(code uintptr, value unsafe.Pointer) {
		result := cdpResult{err: checkHRESULT(method, code)}
		if result.err == nil && value != nil {
			result.json = windows.UTF16PtrToString((*uint16)(value))
		}
		done(result)
	})
	result := view.call(viewDevTools, uintptr(unsafe.Pointer(methodPtr)), uintptr(unsafe.Pointer(paramsPtr)), uintptr(unsafe.Pointer(handler)))
	if err := checkHRESULT(method, result); err != nil {
		if !handler.done.Load() {
			handler.complete()
			done(cdpResult{err: err})
		}
	}
}

func (w *StageWindow) stageView() (*webViewCOM, error) {
	if w.chromium == nil || w.chromium.GetController() == nil {
		return nil, errors.New("stage WebView2 controller is unavailable")
	}
	controller := (*webViewCOM)(unsafe.Pointer(w.chromium.GetController()))
	return controller.getObject(controllerGetView, "GetCoreWebView2")
}

func waitCDP(ctx context.Context, w *StageWindow, start func(func(cdpResult))) (string, error) {
	ch := make(chan cdpResult, 1)
	w.Dispatch(func() {
		if ctx.Err() == nil {
			start(func(result cdpResult) { ch <- result })
		}
	})
	select {
	case result := <-ch:
		return result.json, result.err
	case <-w.closed:
		return "", errors.New("stage window closed")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func screenshotParams(clip *CaptureClip, fullPage bool) ([]byte, error) {
	params := map[string]any{"format": "png", "fromSurface": true}
	if fullPage {
		params["captureBeyondViewport"] = true
	}
	if clip != nil && clip.Width > 0 && clip.Height > 0 {
		params["clip"] = map[string]float64{
			"x": clip.X, "y": clip.Y, "width": clip.Width, "height": clip.Height, "scale": 1,
		}
	}
	return json.Marshal(params)
}

func decodeScreenshot(result string) ([]byte, error) {
	var payload struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		return nil, fmt.Errorf("parse CDP screenshot payload: %w", err)
	}
	if payload.Data == "" {
		return nil, errors.New("empty screenshot data from WebView2")
	}
	return base64.StdEncoding.DecodeString(payload.Data)
}

// CapturePNG captures the stage surface without activating the window.
func (w *StageWindow) CapturePNG(clip *CaptureClip, fullPage bool) ([]byte, error) {
	params, err := screenshotParams(clip, fullPage)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := waitCDP(ctx, w, func(done func(cdpResult)) {
		view, err := w.stageView()
		if err != nil {
			done(cdpResult{err: err})
			return
		}
		defer view.call(2)
		_ = w.chromium.GetController().PutIsVisible(true)
		w.chromium.Eval("void document.body.offsetHeight;")
		callDevTools(view, "Page.captureScreenshot", params, done)
	})
	if err != nil {
		return nil, fmt.Errorf("stage screenshot: %w", err)
	}
	return decodeScreenshot(result)
}
