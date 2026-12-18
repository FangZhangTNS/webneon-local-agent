//go:build windows

package screenshot

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	MaxImageDim       = 1568
	ExportJPEGQuality = 90
	RegionTimeoutSec  = 60

	smCXScreen        = 0
	smCYScreen        = 1
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	srcCopy     = 0x00CC0020
	captureBlt  = 0x40000000
	biRGB       = 0
	biBitfields = 3
	dibRGBColor = 0
	cfDIB       = 8
	cfDIBV5     = 17
)

var (
	dpiAwareOnce      sync.Once
	errUnsupportedDIB = errors.New("UNSUPPORTED_DIB")
)

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type bitmapInfo struct {
	BmiHeader bitmapInfoHeader
	BmiColors [3]uint32
}

// Engine implements Windows 10/11 desktop & clipboard screenshot capture using
// native Win32 user32/gdi32 BitBlt + Go image/jpeg (preserving ms-screenclip: for region).
type Engine struct {
	mu       sync.Mutex
	dir      string
	maxFiles int
	maxBytes int64
	busy     bool
	user32   *syscall.LazyDLL
	gdi32    *syscall.LazyDLL
	kernel32 *syscall.LazyDLL
	clipSeq  *syscall.LazyProc
}

// NewEngine stores screenshots inside <dataDir>/screenshots.
func NewEngine(dataDir string) *Engine {
	dir := filepath.Join(dataDir, "screenshots")
	_ = os.MkdirAll(dir, 0o755)
	u32 := syscall.NewLazyDLL("user32.dll")
	return &Engine{
		dir:      dir,
		maxFiles: DefaultMaxScreenshots,
		maxBytes: DefaultMaxScreenshotBytes,
		user32:   u32,
		gdi32:    syscall.NewLazyDLL("gdi32.dll"),
		kernel32: syscall.NewLazyDLL("kernel32.dll"),
		clipSeq:  u32.NewProc("GetClipboardSequenceNumber"),
	}
}

func (e *Engine) Dir() string { return e.dir }

func (e *Engine) clipboardSeq() uint32 {
	r, _, _ := e.clipSeq.Call()
	return uint32(r)
}

// Capture grabs a screenshot using mode: "region" | "fullscreen" | "primary" | "clipboard".
func (e *Engine) Capture(ctx context.Context, mode string, delaySec int) (CaptureResult, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "region"
	}
	e.mu.Lock()
	if e.busy {
		e.mu.Unlock()
		return CaptureResult{}, errors.New("CAPTURE_BUSY: another screenshot capture is already in progress")
	}
	e.busy = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.busy = false
		e.mu.Unlock()
	}()

	if delaySec > 0 && delaySec <= 10 {
		select {
		case <-ctx.Done():
			return CaptureResult{}, ctx.Err()
		case <-time.After(time.Duration(delaySec) * time.Second):
		}
	}

	id := fmt.Sprintf("shot-%s-%d", mode, time.Now().UnixMilli())
	dest := filepath.Join(e.dir, id+".jpg")

	switch mode {
	case "fullscreen", "primary":
		if err := e.captureScreenNative(ctx, dest, mode); err != nil {
			return CaptureResult{}, err
		}
	case "clipboard":
		if err := e.captureClipboard(ctx, dest); err != nil {
			return CaptureResult{}, err
		}
	case "region":
		if err := e.captureRegion(ctx, dest); err != nil {
			return CaptureResult{}, err
		}
	default:
		return CaptureResult{}, fmt.Errorf("INVALID_MODE: %q (expected region, fullscreen, primary, or clipboard)", mode)
	}

	info, err := os.Stat(dest)
	if err != nil || info.Size() == 0 {
		return CaptureResult{}, errors.New("CAPTURE_EMPTY: screenshot file was empty")
	}
	_ = pruneScreenshotsDir(e.dir, e.maxFiles, e.maxBytes)
	return CaptureResult{
		ID:       id,
		Mode:     mode,
		Path:     dest,
		URL:      "/api/screenshot/file/" + id + ".jpg",
		MimeType: "image/jpeg",
		Bytes:    info.Size(),
		Message:  "Screenshot captured (" + mode + ")",
	}, nil
}

// SaveDataURL saves a browser-pasted or annotated data:image/* payload to disk.
func (e *Engine) SaveDataURL(dataURL string) (CaptureResult, error) {
	return saveDataURLToDir(e.dir, dataURL, e.maxFiles, e.maxBytes)
}

const psSaveScaledJPEG = `
function Save-ScaledJpeg($img, [string]$destPath, [int]$maxDim, [long]$quality) {
  $w = $img.Width; $h = $img.Height
  if ($w -le 0 -or $h -le 0) { $img.Dispose(); throw 'empty-image' }
  $nw = $w; $nh = $h
  if ($w -gt $maxDim -or $h -gt $maxDim) {
    $ratio = [Math]::Min($maxDim / [double]$w, $maxDim / [double]$h)
    $nw = [Math]::Max(1, [int][Math]::Round($w * $ratio))
    $nh = [Math]::Max(1, [int][Math]::Round($h * $ratio))
  }
  $bmp = New-Object System.Drawing.Bitmap($nw, $nh, [System.Drawing.Imaging.PixelFormat]::Format24bppRgb)
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.Clear([System.Drawing.Color]::White)
  $g.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::HighQualityBicubic
  $g.SmoothingMode = [System.Drawing.Drawing2D.SmoothingMode]::HighQuality
  $g.DrawImage($img, 0, 0, $nw, $nh)
  $g.Dispose()
  $img.Dispose()
  $codec = [System.Drawing.Imaging.ImageCodecInfo]::GetImageEncoders() | Where-Object { $_.MimeType -eq 'image/jpeg' } | Select-Object -First 1
  $ep = New-Object System.Drawing.EncoderParameters(1)
  $ep.Param[0] = New-Object System.Drawing.Imaging.EncoderParameter([System.Drawing.Imaging.Encoder]::Quality, $quality)
  $part = $destPath + '.part'
  $bmp.Save($part, $codec, $ep)
  $ep.Dispose()
  $bmp.Dispose()
  Move-Item -LiteralPath $part -Destination $destPath -Force
}
`

func runPSSTA(ctx context.Context, script string) error {
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

func ensureDPIAwareness(user32 *syscall.LazyDLL) {
	dpiAwareOnce.Do(func() {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
		procCtx := user32.NewProc("SetProcessDpiAwarenessContext")
		if procCtx.Find() == nil {
			if r, _, _ := procCtx.Call(^uintptr(3)); r != 0 {
				return
			}
		}
		procLegacy := user32.NewProc("SetProcessDPIAware")
		if procLegacy.Find() == nil {
			_, _, _ = procLegacy.Call()
		}
	})
}

func (e *Engine) getSystemMetric(index int) int {
	r, _, _ := e.user32.NewProc("GetSystemMetrics").Call(uintptr(index))
	return int(int32(r))
}

// captureScreenNative grabs the primary or virtual multi-monitor desktop using
// a top-down DIB section and encodes with Go image/jpeg.
func (e *Engine) captureScreenNative(ctx context.Context, dest, mode string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ensureDPIAwareness(e.user32)

	var left, top, width, height int
	if mode == "primary" {
		width = e.getSystemMetric(smCXScreen)
		height = e.getSystemMetric(smCYScreen)
	} else {
		left = e.getSystemMetric(smXVirtualScreen)
		top = e.getSystemMetric(smYVirtualScreen)
		width = e.getSystemMetric(smCXVirtualScreen)
		height = e.getSystemMetric(smCYVirtualScreen)
	}
	if width <= 0 || height <= 0 {
		return fmt.Errorf("CAPTURE_BOUNDS_INVALID: %dx%d", width, height)
	}

	getDC := e.user32.NewProc("GetDC")
	releaseDC := e.user32.NewProc("ReleaseDC")
	createCompatDC := e.gdi32.NewProc("CreateCompatibleDC")
	deleteDC := e.gdi32.NewProc("DeleteDC")
	createDIBSection := e.gdi32.NewProc("CreateDIBSection")
	selectObject := e.gdi32.NewProc("SelectObject")
	deleteObject := e.gdi32.NewProc("DeleteObject")
	bitBlt := e.gdi32.NewProc("BitBlt")

	hdcScreen, _, err := getDC.Call(0)
	if hdcScreen == 0 {
		return fmt.Errorf("GetDC failed: %w", err)
	}
	defer releaseDC.Call(0, hdcScreen)

	hdcMem, _, err := createCompatDC.Call(hdcScreen)
	if hdcMem == 0 {
		return fmt.Errorf("CreateCompatibleDC failed: %w", err)
	}
	defer deleteDC.Call(hdcMem)

	// Avoid driver-dependent conversion of device bitmaps on high-depth desktops.
	bmi := topDownBitmapInfo(width, height)
	var bits uintptr
	hBitmap, _, err := createDIBSection.Call(hdcScreen, uintptr(unsafe.Pointer(&bmi)), dibRGBColor, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hBitmap == 0 || bits == 0 {
		return fmt.Errorf("CreateDIBSection failed: %w", err)
	}
	defer deleteObject.Call(hBitmap)

	oldObj, _, err := selectObject.Call(hdcMem, hBitmap)
	if oldObj == 0 || oldObj == ^uintptr(0) {
		return fmt.Errorf("SelectObject failed: %w", err)
	}
	ok, _, bltErr := bitBlt.Call(
		hdcMem, 0, 0, uintptr(width), uintptr(height),
		hdcScreen, uintptr(int32(left)), uintptr(int32(top)),
		srcCopy|captureBlt,
	)
	if ok == 0 {
		ok, _, bltErr = bitBlt.Call(
			hdcMem, 0, 0, uintptr(width), uintptr(height),
			hdcScreen, uintptr(int32(left)), uintptr(int32(top)),
			srcCopy,
		)
	}
	_, _, _ = selectObject.Call(hdcMem, oldObj)
	if ok == 0 {
		return fmt.Errorf("BitBlt failed: %w", bltErr)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// Finish queued writes before reading the section directly. GetDIBits can
	// return zero scan lines on large desktops even when BitBlt succeeded.
	if ok, _, flushErr := e.gdi32.NewProc("GdiFlush").Call(); ok == 0 {
		return fmt.Errorf("GdiFlush failed: %w", flushErr)
	}
	img := e.copyDIBSection(bits, width, height)
	return saveScaledJPEG(img, dest, MaxImageDim, ExportJPEGQuality)
}

func topDownBitmapInfo(width, height int) bitmapInfo {
	return bitmapInfo{
		BmiHeader: bitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			BiWidth:       int32(width),
			BiHeight:      -int32(height), // top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: biRGB,
		},
	}
}

func (e *Engine) copyDIBSection(bits uintptr, width, height int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	raw := img.Pix
	e.kernel32.NewProc("RtlMoveMemory").Call(uintptr(unsafe.Pointer(&raw[0])), bits, uintptr(len(raw)))
	for i := 0; i < len(raw); i += 4 {
		raw[i], raw[i+2] = raw[i+2], raw[i]
		raw[i+3] = 0xFF
	}
	return img
}

func (e *Engine) captureClipboard(ctx context.Context, dest string) error {
	err := e.captureClipboardNative(ctx, dest)
	if err == nil {
		return nil
	}
	if errors.Is(err, errUnsupportedDIB) {
		return e.captureClipboardPS(ctx, dest)
	}
	return err
}

func (e *Engine) captureClipboardNative(ctx context.Context, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	openClipboard := e.user32.NewProc("OpenClipboard")
	closeClipboard := e.user32.NewProc("CloseClipboard")
	getClipboardData := e.user32.NewProc("GetClipboardData")
	isFmtAvail := e.user32.NewProc("IsClipboardFormatAvailable")
	regFmt := e.user32.NewProc("RegisterClipboardFormatW")
	globalLock := e.kernel32.NewProc("GlobalLock")
	globalUnlock := e.kernel32.NewProc("GlobalUnlock")
	globalSize := e.kernel32.NewProc("GlobalSize")
	rtlMoveMemory := e.kernel32.NewProc("RtlMoveMemory")

	pngName, _ := syscall.UTF16PtrFromString("PNG")
	pngFmt, _, _ := regFmt.Call(uintptr(unsafe.Pointer(pngName)))

	opened := false
	for attempt := 0; attempt < 3; attempt++ {
		if r, _, _ := openClipboard.Call(0); r != 0 {
			opened = true
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !opened {
		return errors.New("CLIPBOARD_BUSY: unable to open Windows clipboard")
	}

	readGlobal := func(format uintptr) ([]byte, bool) {
		if format == 0 {
			return nil, false
		}
		if avail, _, _ := isFmtAvail.Call(format); avail == 0 {
			return nil, false
		}
		handle, _, _ := getClipboardData.Call(format)
		if handle == 0 {
			return nil, false
		}
		size, _, _ := globalSize.Call(handle)
		if size == 0 || size > 128<<20 {
			return nil, false
		}
		ptr, _, _ := globalLock.Call(handle)
		if ptr == 0 {
			return nil, false
		}
		defer globalUnlock.Call(handle)
		out := make([]byte, int(size))
		_, _, _ = rtlMoveMemory.Call(uintptr(unsafe.Pointer(&out[0])), ptr, size)
		return out, true
	}

	var (
		pngBytes []byte
		dibBytes []byte
		hasPNG   bool
		hasDIB   bool
	)
	if pngBytes, hasPNG = readGlobal(pngFmt); !hasPNG {
		if dibBytes, hasDIB = readGlobal(cfDIBV5); !hasDIB {
			dibBytes, hasDIB = readGlobal(cfDIB)
		}
	}
	_, _, _ = closeClipboard.Call()

	if !hasPNG && !hasDIB {
		return errors.New("CLIPBOARD_EMPTY")
	}

	var rgba *image.RGBA
	if hasPNG {
		decoded, err := png.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			return errUnsupportedDIB
		}
		rgba = flattenOnWhite(decoded)
	} else {
		var err error
		rgba, err = decodeDIB(dibBytes)
		if err != nil {
			return err
		}
	}
	return saveScaledJPEG(rgba, dest, MaxImageDim, ExportJPEGQuality)
}

func flattenOnWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for i := 0; i < len(dst.Pix); i += 4 {
		dst.Pix[i] = 0xFF
		dst.Pix[i+1] = 0xFF
		dst.Pix[i+2] = 0xFF
		dst.Pix[i+3] = 0xFF
	}
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

// decodeDIB decodes standard uncompressed 24bpp and 32bpp Windows CF_DIB / CF_DIBV5
// payloads (both bottom-up and top-down) into an opaque RGBA image.
func decodeDIB(raw []byte) (*image.RGBA, error) {
	if len(raw) < 40 {
		return nil, errUnsupportedDIB
	}
	headerSize := binary.LittleEndian.Uint32(raw[0:4])
	if headerSize < 40 || int(headerSize) > len(raw) {
		return nil, errUnsupportedDIB
	}
	width := int(int32(binary.LittleEndian.Uint32(raw[4:8])))
	rawHeight := int32(binary.LittleEndian.Uint32(raw[8:12]))
	bitCount := binary.LittleEndian.Uint16(raw[14:16])
	compression := binary.LittleEndian.Uint32(raw[16:20])
	clrUsed := binary.LittleEndian.Uint32(raw[32:36])

	topDown := rawHeight < 0
	height := int(rawHeight)
	if topDown {
		height = -height
	}
	if width <= 0 || height <= 0 || width > 32768 || height > 32768 {
		return nil, errUnsupportedDIB
	}
	if bitCount != 24 && bitCount != 32 {
		return nil, errUnsupportedDIB
	}
	if compression != biRGB && compression != biBitfields {
		return nil, errUnsupportedDIB
	}

	pixelOffset := int(headerSize) + int(clrUsed)*4
	rMask, gMask, bMask := uint32(0x00FF0000), uint32(0x0000FF00), uint32(0x000000FF)
	if compression == biBitfields && bitCount == 32 {
		if headerSize == 40 {
			if len(raw) < int(headerSize)+12 {
				return nil, errUnsupportedDIB
			}
			rMask = binary.LittleEndian.Uint32(raw[40:44])
			gMask = binary.LittleEndian.Uint32(raw[44:48])
			bMask = binary.LittleEndian.Uint32(raw[48:52])
			pixelOffset += 12
		} else if headerSize >= 52 {
			rMask = binary.LittleEndian.Uint32(raw[40:44])
			gMask = binary.LittleEndian.Uint32(raw[44:48])
			bMask = binary.LittleEndian.Uint32(raw[48:52])
		}
	}

	bytesPerPixel := int(bitCount) / 8
	stride := ((width * bytesPerPixel) + 3) &^ 3
	if pixelOffset < 0 || pixelOffset+stride*height > len(raw) {
		return nil, errUnsupportedDIB
	}

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	if bitCount == 24 {
		for y := 0; y < height; y++ {
			srcY := y
			if !topDown {
				srcY = height - 1 - y
			}
			rowOff := pixelOffset + srcY*stride
			dstOff := y * img.Stride
			for x := 0; x < width; x++ {
				s := rowOff + x*3
				d := dstOff + x*4
				img.Pix[d] = raw[s+2]
				img.Pix[d+1] = raw[s+1]
				img.Pix[d+2] = raw[s]
				img.Pix[d+3] = 0xFF
			}
		}
		return img, nil
	}

	// 32bpp: support standard BGRA/BGRX as well as custom BI_BITFIELDS masks.
	rShift, gShift, bShift := maskShift(rMask), maskShift(gMask), maskShift(bMask)
	standardBGRA := rMask == 0x00FF0000 && gMask == 0x0000FF00 && bMask == 0x000000FF
	for y := 0; y < height; y++ {
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		rowOff := pixelOffset + srcY*stride
		dstOff := y * img.Stride
		for x := 0; x < width; x++ {
			s := rowOff + x*4
			d := dstOff + x*4
			if standardBGRA {
				img.Pix[d] = raw[s+2]
				img.Pix[d+1] = raw[s+1]
				img.Pix[d+2] = raw[s]
				img.Pix[d+3] = 0xFF
			} else {
				px := binary.LittleEndian.Uint32(raw[s : s+4])
				img.Pix[d] = uint8((px & rMask) >> rShift)
				img.Pix[d+1] = uint8((px & gMask) >> gShift)
				img.Pix[d+2] = uint8((px & bMask) >> bShift)
				img.Pix[d+3] = 0xFF
			}
		}
	}
	return img, nil
}

func maskShift(mask uint32) uint {
	if mask == 0 {
		return 0
	}
	var shift uint
	for (mask & 1) == 0 {
		mask >>= 1
		shift++
	}
	return shift
}

// scaleRGBA downscales src using area-averaged box filtering so UI text and
// edges stay crisp when shrinking high-DPI screenshots to MaxImageDim.
func scaleRGBA(src *image.RGBA, maxDim int) *image.RGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if maxDim <= 0 || (w <= maxDim && h <= maxDim) {
		return src
	}
	ratio := math.Min(float64(maxDim)/float64(w), float64(maxDim)/float64(h))
	nw := int(math.Round(float64(w) * ratio))
	nh := int(math.Round(float64(h) * ratio))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xScale := float64(w) / float64(nw)
	yScale := float64(h) / float64(nh)

	for dy := 0; dy < nh; dy++ {
		sy0 := float64(dy) * yScale
		sy1 := float64(dy+1) * yScale
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if iy1 > h {
			iy1 = h
		}
		dstRow := dy * dst.Stride
		for dx := 0; dx < nw; dx++ {
			sx0 := float64(dx) * xScale
			sx1 := float64(dx+1) * xScale
			ix0 := int(math.Floor(sx0))
			ix1 := int(math.Ceil(sx1))
			if ix1 > w {
				ix1 = w
			}
			var rSum, gSum, bSum, wSum float64
			for sy := iy0; sy < iy1; sy++ {
				wy := math.Min(float64(sy+1), sy1) - math.Max(float64(sy), sy0)
				if wy <= 0 {
					continue
				}
				srcRow := sy * src.Stride
				for sx := ix0; sx < ix1; sx++ {
					wx := math.Min(float64(sx+1), sx1) - math.Max(float64(sx), sx0)
					if wx <= 0 {
						continue
					}
					weight := wx * wy
					off := srcRow + sx*4
					rSum += float64(src.Pix[off]) * weight
					gSum += float64(src.Pix[off+1]) * weight
					bSum += float64(src.Pix[off+2]) * weight
					wSum += weight
				}
			}
			outOff := dstRow + dx*4
			if wSum > 0 {
				dst.Pix[outOff] = uint8(math.Round(rSum / wSum))
				dst.Pix[outOff+1] = uint8(math.Round(gSum / wSum))
				dst.Pix[outOff+2] = uint8(math.Round(bSum / wSum))
			}
			dst.Pix[outOff+3] = 0xFF
		}
	}
	return dst
}

func saveScaledJPEG(img *image.RGBA, dest string, maxDim, quality int) error {
	if img == nil || img.Bounds().Empty() {
		return errors.New("CAPTURE_EMPTY: empty image")
	}
	outImg := scaleRGBA(img, maxDim)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	part := dest + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	encErr := jpeg.Encode(f, outImg, &jpeg.Options{Quality: quality})
	closeErr := f.Close()
	if encErr != nil {
		return encErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(part, dest)
}

func (e *Engine) captureClipboardPS(ctx context.Context, dest string) error {
	escaped := strings.ReplaceAll(dest, "'", "''")
	script := fmt.Sprintf(`
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
%s
if (-not [System.Windows.Forms.Clipboard]::ContainsImage()) { Write-Error 'CLIPBOARD_EMPTY'; exit 2 }
$img = [System.Windows.Forms.Clipboard]::GetImage()
if (-not $img) { Write-Error 'CLIPBOARD_EMPTY'; exit 2 }
Save-ScaledJpeg $img '%s' %d %d
`, psSaveScaledJPEG, escaped, MaxImageDim, ExportJPEGQuality)
	return runPSSTA(ctx, script)
}

// isProcessRunningByName inspects the native Win32 Toolhelp32 process snapshot
// without spawning any subprocesses.
func isProcessRunningByName(exeName string) bool {
	if strings.TrimSpace(exeName) == "" {
		return false
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return false
	}
	for {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), exeName) {
			return true
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			return false
		}
	}
}

type regionWaitOptions struct {
	timeout        time.Duration
	pollInterval   time.Duration
	hostCheckEvery time.Duration
	hostExitGrace  time.Duration
	retryDelay     time.Duration
	getClipSeq     func() uint32
	isEscPressed   func() bool
	isHostRunning  func() bool
	captureClip    func(context.Context) error
}

func waitForRegionCapture(ctx context.Context, opts regionWaitOptions) error {
	if opts.timeout <= 0 {
		opts.timeout = RegionTimeoutSec * time.Second
	}
	if opts.pollInterval <= 0 {
		opts.pollInterval = 70 * time.Millisecond
	}
	if opts.hostCheckEvery <= 0 {
		opts.hostCheckEvery = 210 * time.Millisecond
	}
	if opts.hostExitGrace <= 0 {
		opts.hostExitGrace = 600 * time.Millisecond
	}
	if opts.retryDelay <= 0 {
		opts.retryDelay = 150 * time.Millisecond
	}

	baseSeq := opts.getClipSeq()
	deadline := time.Now().Add(opts.timeout)
	hostSeen := false
	var hostGoneAt time.Time
	var lastHostCheck time.Time

	tryCaptureClipboard := func() (bool, error) {
		for attempt := 0; attempt < 3; attempt++ {
			if err := opts.captureClip(ctx); err == nil {
				return true, nil
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(opts.retryDelay):
			}
		}
		return false, nil
	}

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(opts.pollInterval):
		}
		if opts.isEscPressed != nil && opts.isEscPressed() {
			return errors.New("CAPTURE_CANCELLED: user pressed Esc")
		}
		nowSeq := opts.getClipSeq()
		if nowSeq != baseSeq {
			ok, err := tryCaptureClipboard()
			if err != nil {
				return err
			}
			if ok {
				return nil
			}
			baseSeq = nowSeq
		}
		if opts.isHostRunning != nil {
			now := time.Now()
			if lastHostCheck.IsZero() || now.Sub(lastHostCheck) >= opts.hostCheckEvery || !hostGoneAt.IsZero() {
				lastHostCheck = now
				if opts.isHostRunning() {
					hostSeen = true
					hostGoneAt = time.Time{}
				} else if hostSeen {
					if hostGoneAt.IsZero() {
						hostGoneAt = now
					} else if now.Sub(hostGoneAt) >= opts.hostExitGrace {
						// One final clipboard check in case the bitmap landed just as the overlay closed.
						if opts.getClipSeq() != baseSeq {
							if err := opts.captureClip(ctx); err == nil {
								return nil
							}
						}
						return errors.New("CAPTURE_CANCELLED: snipping overlay closed")
					}
				}
			}
		}
	}
	return errors.New("CAPTURE_TIMEOUT: timed out waiting for region selection")
}

// captureRegion launches Windows native ms-screenclip: overlay and watches
// GetClipboardSequenceNumber() + ScreenClippingHost.exe lifecycle until an image
// lands, the overlay closes, user cancels with Esc, or timeout expires.
func (e *Engine) captureRegion(ctx context.Context, dest string) error {
	getAsyncKey := e.user32.NewProc("GetAsyncKeyState")
	// Clear prior Escape key press latch
	_, _, _ = getAsyncKey.Call(0x1B)

	tool := exec.Command("explorer.exe", "ms-screenclip:")
	tool.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := tool.Start(); err != nil {
		return fmt.Errorf("SNIP_TOOL_FAILED: %w", err)
	}
	go func() { _ = tool.Wait() }()

	return waitForRegionCapture(ctx, regionWaitOptions{
		timeout:        RegionTimeoutSec * time.Second,
		pollInterval:   70 * time.Millisecond,
		hostCheckEvery: 210 * time.Millisecond,
		hostExitGrace:  600 * time.Millisecond,
		retryDelay:     150 * time.Millisecond,
		getClipSeq:     e.clipboardSeq,
		isEscPressed: func() bool {
			key, _, _ := getAsyncKey.Call(0x1B)
			return (key & 0x8001) != 0
		},
		isHostRunning: func() bool {
			return isProcessRunningByName("ScreenClippingHost.exe")
		},
		captureClip: func(c context.Context) error {
			return e.captureClipboard(c, dest)
		},
	})
}
