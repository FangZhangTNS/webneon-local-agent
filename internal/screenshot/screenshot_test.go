//go:build windows

package screenshot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestEngineNewAndSaveDataURL(t *testing.T) {
	dataDir := t.TempDir()
	eng := NewEngine(dataDir)
	wantDir := filepath.Join(dataDir, "screenshots")
	if eng.Dir() != wantDir {
		t.Fatalf("Dir() = %q, want %q", eng.Dir(), wantDir)
	}
	if info, err := os.Stat(wantDir); err != nil || !info.IsDir() {
		t.Fatalf("screenshots dir not created: err=%v", err)
	}

	// Minimal valid payloads for PNG, JPEG, and WebP data URLs.
	for _, tc := range []struct {
		name     string
		prefix   string
		payload  []byte
		wantExt  string
		wantMime string
	}{
		{"png", "data:image/png;base64,", []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, ".png", "image/png"},
		{"jpeg", "data:image/jpeg;base64,", []byte{0xff, 0xd8, 0xff, 0xd9}, ".jpg", "image/jpeg"},
		{"webp", "data:image/webp;base64,", []byte("RIFF\x00\x00\x00\x00WEBP"), ".webp", "image/webp"},
		{"gif", "data:image/gif;base64,", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), ".gif", "image/gif"},
		{"bmp", "data:image/bmp;base64,", []byte{'B', 'M', 0x1e, 0x00, 0x00, 0x00, 0x00, 0x00}, ".bmp", "image/bmp"},
		{"gif_mislabeled_as_png", "data:image/png;base64,", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), ".gif", "image/gif"},
		{"svg", "data:image/svg+xml;base64,", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), ".svg", "image/svg+xml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := tc.prefix + base64.StdEncoding.EncodeToString(tc.payload)
			res, err := eng.SaveDataURL(url)
			if err != nil {
				t.Fatalf("SaveDataURL(%s): %v", tc.name, err)
			}
			if res.MimeType != tc.wantMime {
				t.Fatalf("MimeType = %q, want %q", res.MimeType, tc.wantMime)
			}
			if !strings.HasSuffix(res.Path, tc.wantExt) || !strings.HasPrefix(res.URL, "/api/screenshot/file/") {
				t.Fatalf("unexpected path/url: %+v", res)
			}
			if res.Bytes != int64(len(tc.payload)) {
				t.Fatalf("Bytes = %d, want %d", res.Bytes, len(tc.payload))
			}
			saved, err := os.ReadFile(res.Path)
			if err != nil || string(saved) != string(tc.payload) {
				t.Fatalf("saved file mismatch: err=%v len=%d", err, len(saved))
			}
		})
	}

	// Invalid inputs must fail cleanly.
	for _, bad := range []string{
		"",
		"not-a-data-url",
		"data:text/plain;base64,aGVsbG8=",
		"data:image/png;base64",
		"data:image/png;base64,",
		"data:image/png;base64,!!!not-base64!!!",
	} {
		if _, err := eng.SaveDataURL(bad); err == nil {
			t.Fatalf("SaveDataURL(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestEngineCaptureValidationBusyAndCancel(t *testing.T) {
	eng := NewEngine(t.TempDir())

	// Read-only clipboard sequence number call must not panic.
	_ = eng.clipboardSeq()

	// Invalid capture mode must return INVALID_MODE without spawning PowerShell.
	if _, err := eng.Capture(context.Background(), "invalid-mode", 0); err == nil || !strings.Contains(err.Error(), "INVALID_MODE") {
		t.Fatalf("expected INVALID_MODE, got %v", err)
	}

	// Pre-canceled context during delay must return context.Canceled immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.Capture(canceledCtx, "fullscreen", 1); err != context.Canceled {
		t.Fatalf("expected context.Canceled during delay, got %v", err)
	}

	// Busy lock rejects concurrent capture attempts with CAPTURE_BUSY.
	eng.mu.Lock()
	eng.busy = true
	eng.mu.Unlock()
	if _, err := eng.Capture(context.Background(), "fullscreen", 0); err == nil || !strings.Contains(err.Error(), "CAPTURE_BUSY") {
		t.Fatalf("expected CAPTURE_BUSY, got %v", err)
	}
	eng.mu.Lock()
	eng.busy = false
	eng.mu.Unlock()

	// runPSSTA with an already canceled context fails fast without running the script.
	if err := runPSSTA(canceledCtx, "Write-Output 'never'"); err == nil {
		t.Fatal("expected runPSSTA with canceled context to return error")
	}
}

func TestNativeCapturePrimaryAndFullscreen(t *testing.T) {
	eng := NewEngine(t.TempDir())
	for _, mode := range []string{"primary", "fullscreen"} {
		t.Run(mode, func(t *testing.T) {
			res, err := eng.Capture(context.Background(), mode, 0)
			if err != nil {
				if strings.Contains(err.Error(), "The handle is invalid") {
					t.Skipf("interactive desktop unavailable for screen BitBlt in this session: %v", err)
				}
				t.Fatalf("Capture(%s): %v", mode, err)
			}
			if res.MimeType != "image/jpeg" || res.Bytes <= 0 {
				t.Fatalf("unexpected capture result: %+v", res)
			}
			raw, err := os.ReadFile(res.Path)
			if err != nil {
				t.Fatalf("read captured file: %v", err)
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("jpeg.DecodeConfig(%s): %v", mode, err)
			}
			if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxImageDim || cfg.Height > MaxImageDim {
				t.Fatalf("captured JPEG bounds = %dx%d, want 1..%d", cfg.Width, cfg.Height, MaxImageDim)
			}
		})
	}
}

func TestNativeGDIReadHBitmapAndSaveJPEG(t *testing.T) {
	eng := NewEngine(t.TempDir())
	createCompatDC := eng.gdi32.NewProc("CreateCompatibleDC")
	deleteDC := eng.gdi32.NewProc("DeleteDC")
	createDIBSection := eng.gdi32.NewProc("CreateDIBSection")
	deleteObject := eng.gdi32.NewProc("DeleteObject")
	rtlMoveMemory := eng.kernel32.NewProc("RtlMoveMemory")

	const w, h = 64, 32
	hdc, _, err := createCompatDC.Call(0)
	if hdc == 0 {
		t.Fatalf("CreateCompatibleDC(0): %v", err)
	}
	defer deleteDC.Call(hdc)

	bmi := bitmapInfo{
		BmiHeader: bitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			BiWidth:       w,
			BiHeight:      -h,
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: biRGB,
		},
	}
	var bitsPtr uintptr
	hBitmap, _, err := createDIBSection.Call(
		hdc,
		uintptr(unsafe.Pointer(&bmi)),
		dibRGBColor,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0,
		0,
	)
	if hBitmap == 0 || bitsPtr == 0 {
		t.Fatalf("CreateDIBSection: %v", err)
	}
	defer deleteObject.Call(hBitmap)

	// Fill BGRA pattern: B=10, G=90, R=210, A=0 -> RGBA should read (210, 90, 10, 255).
	srcBuf := make([]byte, w*h*4)
	for i := 0; i < len(srcBuf); i += 4 {
		srcBuf[i] = 10
		srcBuf[i+1] = 90
		srcBuf[i+2] = 210
		srcBuf[i+3] = 0
	}
	_, _, _ = rtlMoveMemory.Call(bitsPtr, uintptr(unsafe.Pointer(&srcBuf[0])), uintptr(len(srcBuf)))

	rgba := eng.copyDIBSection(bitsPtr, w, h)
	if got := rgba.RGBAAt(5, 5); got != (color.RGBA{R: 210, G: 90, B: 10, A: 255}) {
		t.Fatalf("pixel (5,5) = %+v, want {210,90,10,255}", got)
	}

	dest := filepath.Join(eng.Dir(), "gdi-roundtrip.jpg")
	if err := saveScaledJPEG(rgba, dest, MaxImageDim, ExportJPEGQuality); err != nil {
		t.Fatalf("saveScaledJPEG: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read saved jpeg: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig: %v", err)
	}
	if cfg.Width != w || cfg.Height != h {
		t.Fatalf("saved JPEG bounds = %dx%d, want %dx%d", cfg.Width, cfg.Height, w, h)
	}
}

func TestScaleRGBAAspectRatioAndBounds(t *testing.T) {
	small := image.NewRGBA(image.Rect(0, 0, 800, 600))
	if got := scaleRGBA(small, MaxImageDim); got != small {
		t.Fatal("expected image already within MaxImageDim to be returned unchanged")
	}

	large := image.NewRGBA(image.Rect(0, 0, 3200, 1600))
	fill := color.RGBA{R: 40, G: 120, B: 200, A: 255}
	for y := 0; y < 1600; y++ {
		for x := 0; x < 3200; x++ {
			large.SetRGBA(x, y, fill)
		}
	}
	scaled := scaleRGBA(large, MaxImageDim)
	if scaled.Bounds().Dx() != MaxImageDim || scaled.Bounds().Dy() != MaxImageDim/2 {
		t.Fatalf("scaled bounds = %v, want %dx%d", scaled.Bounds(), MaxImageDim, MaxImageDim/2)
	}
	px := scaled.RGBAAt(10, 10)
	if px != fill {
		t.Fatalf("scaled uniform color = %+v, want %+v", px, fill)
	}
}

func TestDecodeDIB24And32Bit(t *testing.T) {
	// 2x2 24bpp bottom-up DIB: stride = ((2*3)+3)&^3 = 8 bytes/row
	dib24 := make([]byte, 40+16)
	binary.LittleEndian.PutUint32(dib24[0:4], 40)
	binary.LittleEndian.PutUint32(dib24[4:8], 2)
	binary.LittleEndian.PutUint32(dib24[8:12], 2) // positive = bottom-up
	binary.LittleEndian.PutUint16(dib24[12:14], 1)
	binary.LittleEndian.PutUint16(dib24[14:16], 24)
	// Bottom row (y=1): pixel (0,1) BGR=(10,20,30)
	dib24[40], dib24[41], dib24[42] = 10, 20, 30
	// Top row (y=0): pixel (0,0) BGR=(40,50,60)
	dib24[48], dib24[49], dib24[50] = 40, 50, 60

	img24, err := decodeDIB(dib24)
	if err != nil {
		t.Fatalf("decodeDIB 24bpp: %v", err)
	}
	if got := img24.RGBAAt(0, 0); got != (color.RGBA{R: 60, G: 50, B: 40, A: 255}) {
		t.Fatalf("24bpp (0,0) = %+v, want {60,50,40,255}", got)
	}
	if got := img24.RGBAAt(0, 1); got != (color.RGBA{R: 30, G: 20, B: 10, A: 255}) {
		t.Fatalf("24bpp (0,1) = %+v, want {30,20,10,255}", got)
	}

	// 2x1 32bpp top-down DIB
	dib32 := make([]byte, 40+8)
	binary.LittleEndian.PutUint32(dib32[0:4], 40)
	binary.LittleEndian.PutUint32(dib32[4:8], 2)
	negH := int32(-1)
	binary.LittleEndian.PutUint32(dib32[8:12], uint32(negH)) // negative = top-down
	binary.LittleEndian.PutUint16(dib32[12:14], 1)
	binary.LittleEndian.PutUint16(dib32[14:16], 32)
	// pixel (0,0) BGRA=(1,2,3,0), pixel (1,0) BGRA=(4,5,6,255)
	copy(dib32[40:], []byte{1, 2, 3, 0, 4, 5, 6, 255})

	img32, err := decodeDIB(dib32)
	if err != nil {
		t.Fatalf("decodeDIB 32bpp: %v", err)
	}
	if got := img32.RGBAAt(0, 0); got != (color.RGBA{R: 3, G: 2, B: 1, A: 255}) {
		t.Fatalf("32bpp (0,0) = %+v, want {3,2,1,255}", got)
	}
	if got := img32.RGBAAt(1, 0); got != (color.RGBA{R: 6, G: 5, B: 4, A: 255}) {
		t.Fatalf("32bpp (1,0) = %+v, want {6,5,4,255}", got)
	}
}

func TestWaitForRegionCaptureEarlyExitWhenHostCloses(t *testing.T) {
	var hostRunning atomic.Bool
	hostRunning.Store(true)

	// Simulate user clicking the X button after 40ms without copying an image.
	go func() {
		time.Sleep(40 * time.Millisecond)
		hostRunning.Store(false)
	}()

	start := time.Now()
	err := waitForRegionCapture(context.Background(), regionWaitOptions{
		timeout:        5 * time.Second,
		pollInterval:   10 * time.Millisecond,
		hostCheckEvery: 15 * time.Millisecond,
		hostExitGrace:  50 * time.Millisecond,
		retryDelay:     10 * time.Millisecond,
		getClipSeq:     func() uint32 { return 7 },
		isEscPressed:   func() bool { return false },
		isHostRunning:  hostRunning.Load,
		captureClip:    func(context.Context) error { return errors.New("CLIPBOARD_EMPTY") },
	})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "CAPTURE_CANCELLED") {
		t.Fatalf("expected CAPTURE_CANCELLED on ScreenClippingHost exit, got %v", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("waitForRegionCapture took too long (%v) after host exited", elapsed)
	}
}

func TestWaitForRegionCaptureClipboardArrivesDuringExitGrace(t *testing.T) {
	var hostRunning atomic.Bool
	hostRunning.Store(true)
	var clipSeq atomic.Uint32
	clipSeq.Store(10)

	// Host exits at 30ms, then clipboard bitmap lands 35ms later (within 120ms grace).
	go func() {
		time.Sleep(30 * time.Millisecond)
		hostRunning.Store(false)
		time.Sleep(35 * time.Millisecond)
		clipSeq.Store(11)
	}()

	captured := false
	err := waitForRegionCapture(context.Background(), regionWaitOptions{
		timeout:        2 * time.Second,
		pollInterval:   10 * time.Millisecond,
		hostCheckEvery: 15 * time.Millisecond,
		hostExitGrace:  120 * time.Millisecond,
		retryDelay:     10 * time.Millisecond,
		getClipSeq:     clipSeq.Load,
		isEscPressed:   func() bool { return false },
		isHostRunning:  hostRunning.Load,
		captureClip: func(context.Context) error {
			captured = true
			return nil
		},
	})
	if err != nil || !captured {
		t.Fatalf("expected capture to succeed during host exit grace, err=%v captured=%v", err, captured)
	}
}

func TestWaitForRegionCaptureEscAndTimeoutAndProcessProbe(t *testing.T) {
	// Esc cancels immediately.
	err := waitForRegionCapture(context.Background(), regionWaitOptions{
		timeout:       2 * time.Second,
		pollInterval:  10 * time.Millisecond,
		getClipSeq:    func() uint32 { return 1 },
		isEscPressed:  func() bool { return true },
		isHostRunning: func() bool { return false },
		captureClip:   func(context.Context) error { return errors.New("empty") },
	})
	if err == nil || !strings.Contains(err.Error(), "CAPTURE_CANCELLED") {
		t.Fatalf("expected CAPTURE_CANCELLED on Esc, got %v", err)
	}

	// Host never appears and no clipboard update -> times out cleanly.
	err = waitForRegionCapture(context.Background(), regionWaitOptions{
		timeout:       60 * time.Millisecond,
		pollInterval:  10 * time.Millisecond,
		getClipSeq:    func() uint32 { return 1 },
		isEscPressed:  func() bool { return false },
		isHostRunning: func() bool { return false },
		captureClip:   func(context.Context) error { return errors.New("empty") },
	})
	if err == nil || !strings.Contains(err.Error(), "CAPTURE_TIMEOUT") {
		t.Fatalf("expected CAPTURE_TIMEOUT, got %v", err)
	}

	// Real Toolhelp32 probe: current test executable must be found; bogus name must not.
	selfExe := filepath.Base(os.Args[0])
	if !isProcessRunningByName(selfExe) {
		t.Fatalf("expected isProcessRunningByName(%q) to find current test process", selfExe)
	}
	if isProcessRunningByName("__definitely_not_running_wla_probe__.exe") {
		t.Fatal("unexpected true for non-existent process name")
	}
}
