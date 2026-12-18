package screenshot

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultMaxScreenshots bounds the number of managed temp screenshots retained on disk.
	DefaultMaxScreenshots = 200
	// DefaultMaxScreenshotBytes bounds the aggregate disk footprint of managed screenshots.
	DefaultMaxScreenshotBytes int64 = 200 << 20 // 200 MiB
	maxDataURLImageBytes            = 25 << 20  // 25 MiB
)

// CaptureResult holds one captured desktop/clipboard/uploaded screenshot saved on disk.
type CaptureResult struct {
	ID       string `json:"id"`
	Mode     string `json:"mode"`
	Path     string `json:"path"`
	URL      string `json:"url"`
	MimeType string `json:"mimeType"`
	Bytes    int64  `json:"bytes"`
	Message  string `json:"message,omitempty"`
}

// detectImageFormat resolves the true file extension and MIME type from magic
// bytes first, falling back to the data URL header MIME only when magic bytes
// are inconclusive (never writing non-PNG bytes with a hardcoded .png suffix).
func detectImageFormat(header string, data []byte) (ext string, mimeType string) {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return ".png", "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return ".jpg", "image/jpeg"
	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		return ".gif", "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return ".webp", "image/webp"
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return ".bmp", "image/bmp"
	case len(data) >= 4 && data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && data[3] == 0x00:
		return ".ico", "image/x-icon"
	case len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) &&
		(bytes.Equal(data[8:12], []byte("avif")) || bytes.Equal(data[8:12], []byte("avis"))):
		return ".avif", "image/avif"
	case len(data) >= 4 && ((data[0] == 'I' && data[1] == 'I' && data[2] == 0x2a && data[3] == 0x00) ||
		(data[0] == 'M' && data[1] == 'M' && data[2] == 0x00 && data[3] == 0x2a)):
		return ".tif", "image/tiff"
	}

	sniffed := strings.ToLower(strings.TrimSpace(strings.Split(http.DetectContentType(data), ";")[0]))
	if ext, ok := imageExtForMime(sniffed); ok {
		return ext, sniffed
	}

	// Fall back to the MIME type declared in the data URL header.
	declared := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(header)), "data:")
	if semi := strings.IndexByte(declared, ';'); semi >= 0 {
		declared = declared[:semi]
	}
	declared = strings.TrimSpace(declared)
	if ext, ok := imageExtForMime(declared); ok {
		return ext, normalizeImageMime(declared)
	}
	if sniffed != "" {
		return ".bin", sniffed
	}
	return ".bin", "application/octet-stream"
}

func normalizeImageMime(m string) string {
	switch m {
	case "image/jpg":
		return "image/jpeg"
	case "image/x-ms-bmp":
		return "image/bmp"
	case "image/vnd.microsoft.icon":
		return "image/x-icon"
	default:
		return m
	}
}

func imageExtForMime(m string) (string, bool) {
	switch m {
	case "image/png":
		return ".png", true
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	case "image/gif":
		return ".gif", true
	case "image/bmp", "image/x-ms-bmp":
		return ".bmp", true
	case "image/svg+xml":
		return ".svg", true
	case "image/x-icon", "image/vnd.microsoft.icon":
		return ".ico", true
	case "image/avif":
		return ".avif", true
	case "image/tiff":
		return ".tif", true
	default:
		return "", false
	}
}

func saveDataURLToDir(dir, dataURL string, maxFiles int, maxBytes int64) (CaptureResult, error) {
	raw := strings.TrimSpace(dataURL)
	comma := strings.IndexByte(raw, ',')
	if !strings.HasPrefix(strings.ToLower(raw), "data:image/") || comma < 0 {
		return CaptureResult{}, errors.New("INVALID_IMAGE: expected data:image/* base64 payload")
	}
	header := strings.ToLower(raw[:comma])
	decoded, err := base64.StdEncoding.DecodeString(raw[comma+1:])
	if err != nil || len(decoded) == 0 {
		return CaptureResult{}, errors.New("INVALID_IMAGE: failed to decode base64 image")
	}
	if len(decoded) > maxDataURLImageBytes {
		return CaptureResult{}, errors.New("IMAGE_TOO_LARGE: exceeds 25 MiB cap")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return CaptureResult{}, err
	}
	ext, mimeType := detectImageFormat(header, decoded)
	id := fmt.Sprintf("shot-paste-%d", time.Now().UnixNano())
	dest := filepath.Join(dir, id+ext)
	if err := os.WriteFile(dest, decoded, 0o644); err != nil {
		return CaptureResult{}, err
	}
	_ = pruneScreenshotsDir(dir, maxFiles, maxBytes)
	return CaptureResult{
		ID:       id,
		Mode:     "upload",
		Path:     dest,
		URL:      "/api/screenshot/file/" + id + ext,
		MimeType: mimeType,
		Bytes:    int64(len(decoded)),
		Message:  "Image attached",
	}, nil
}

type managedShotFile struct {
	name    string
	modTime time.Time
	size    int64
}

// pruneScreenshotsDir evicts the oldest managed temporary screenshots ("shot-*")
// once count exceeds maxFiles or aggregate size exceeds maxTotalBytes.
// Non-managed files and subdirectories are never touched.
func pruneScreenshotsDir(dir string, maxFiles int, maxTotalBytes int64) int {
	if maxFiles <= 0 && maxTotalBytes <= 0 {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var shots []managedShotFile
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "shot-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		shots = append(shots, managedShotFile{
			name:    name,
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}
	if len(shots) <= 1 {
		return 0
	}
	sort.Slice(shots, func(i, j int) bool {
		if !shots[i].modTime.Equal(shots[j].modTime) {
			return shots[i].modTime.After(shots[j].modTime)
		}
		return shots[i].name > shots[j].name
	})

	var keptCount int
	var keptBytes int64
	var removed int
	for i, s := range shots {
		// Always preserve the single newest screenshot so a freshly written file
		// is never immediately deleted by a small byte budget.
		if i == 0 {
			keptCount = 1
			keptBytes = s.size
			continue
		}
		overCount := maxFiles > 0 && keptCount >= maxFiles
		overBytes := maxTotalBytes > 0 && keptBytes+s.size > maxTotalBytes
		if overCount || overBytes {
			if err := os.Remove(filepath.Join(dir, s.name)); err == nil {
				removed++
			}
			continue
		}
		keptCount++
		keptBytes += s.size
	}
	return removed
}
