package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) handleScreenshotCapture(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode     string `json:"mode"` // region | fullscreen | primary | clipboard
		DelaySec int    `json:"delaySec,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	if s.shots == nil {
		writeErr(w, http.StatusNotImplemented, "SCREENSHOT_UNAVAILABLE", "screenshot engine not initialized")
		return
	}
	res, err := s.shots.Capture(r.Context(), req.Mode, req.DelaySec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "SCREENSHOT_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleScreenshotUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DataURL string `json:"dataUrl"`
	}
	if !readPost(w, r, &req, 32<<20) {
		return
	}
	if s.shots == nil {
		writeErr(w, http.StatusNotImplemented, "SCREENSHOT_UNAVAILABLE", "screenshot engine not initialized")
		return
	}
	res, err := s.shots.SaveDataURL(req.DataURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "SCREENSHOT_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleScreenshotFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	if s.shots == nil {
		http.NotFound(w, r)
		return
	}
	rawName := strings.TrimPrefix(r.URL.Path, "/api/screenshot/file/")
	if rawName == "" || rawName == "." || strings.Contains(rawName, "/") || strings.Contains(rawName, `\`) || strings.Contains(rawName, "..") {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(filepath.Ext(rawName))
	var contentType string
	switch ext {
	case ".png":
		contentType = "image/png"
	case ".jpg", ".jpeg":
		contentType = "image/jpeg"
	case ".webp":
		contentType = "image/webp"
	case ".gif":
		contentType = "image/gif"
	case ".bmp":
		contentType = "image/bmp"
	case ".ico":
		contentType = "image/x-icon"
	case ".avif":
		contentType = "image/avif"
	case ".tif", ".tiff":
		contentType = "image/tiff"
	case ".svg":
		contentType = "image/svg+xml"
	default:
		http.Error(w, "unsupported file type", http.StatusForbidden)
		return
	}
	realDir, err := filepath.EvalSymlinks(s.shots.Dir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(realDir, rawName)
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !isPathWithinRoot(realDir, resolved) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(resolved)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	if ext == ".svg" {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}
