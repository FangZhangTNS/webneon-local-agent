//go:build !windows

package screenshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

type Engine struct {
	dir      string
	maxFiles int
	maxBytes int64
}

func NewEngine(dataDir string) *Engine {
	dir := filepath.Join(dataDir, "screenshots")
	_ = os.MkdirAll(dir, 0o755)
	return &Engine{
		dir:      dir,
		maxFiles: DefaultMaxScreenshots,
		maxBytes: DefaultMaxScreenshotBytes,
	}
}

func (e *Engine) Dir() string { return e.dir }

func (e *Engine) Capture(ctx context.Context, mode string, delaySec int) (CaptureResult, error) {
	return CaptureResult{}, errors.New("UNSUPPORTED: desktop screenshot requires Windows")
}

// SaveDataURL saves a browser-pasted or annotated data:image/* payload to disk
// using pure Go so non-Windows hosts support image uploads identically.
func (e *Engine) SaveDataURL(dataURL string) (CaptureResult, error) {
	return saveDataURLToDir(e.dir, dataURL, e.maxFiles, e.maxBytes)
}
