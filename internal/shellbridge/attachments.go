package shellbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"webllm-local-agent/internal/llm"
)

// ProviderAttachmentType returns an image MIME type or an empty string for inline text.
func ProviderAttachmentType(path string, raw []byte, textBytes int) (string, error) {
	name := filepath.Base(path)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		if len(raw) > llm.MaxImageAttachmentBytes {
			return "", &OpError{Code: "ATTACHMENT_INVALID_SIZE", Message: name + ": provider image exceeds 10 MiB"}
		}
		mimeType, _, _ := strings.Cut(DetectUploadMimeType(path, raw), ";")
		if strings.HasPrefix(mimeType, "image/") {
			return mimeType, nil
		}
	case ".bmp", ".ico", ".pdf", ".docx", ".xlsx", ".zip", ".exe":
	default:
		if len(raw) > (256<<10)-textBytes {
			return "", &OpError{Code: "ATTACHMENT_INVALID_SIZE", Message: name + ": provider text attachments exceed 256 KiB in total"}
		}
		if utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0 {
			return "", nil
		}
	}
	return "", &OpError{Code: "ATTACHMENT_UNSUPPORTED", Message: name + ": provider requires UTF-8 text or PNG, JPEG, WebP or GIF"}
}

// AttachmentInputs is the versioned alternative to the legacy array of paths.
// The optional Markdown bundle follows the path entries in receipt order.
type AttachmentInputs struct {
	Version int      `json:"version"`
	Paths   []string `json:"paths"`
	SHA256  []string `json:"sha256,omitempty"`
	Pack    []byte   `json:"pack,omitempty"`
}

// AttachmentBinding is local to a single execution. Inline data never names a
// file to open or delete, even when a file with the same name exists on disk.
type AttachmentBinding struct {
	SHA256 string
	Inline []byte
}

func (a AttachmentBinding) verified(raw []byte) ([]byte, error) {
	if a.SHA256 != "" {
		if err := a.verifyHash(fmt.Sprintf("%x", sha256.Sum256(raw))); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func (a AttachmentBinding) verifyHash(hash string) error {
	if a.SHA256 != hash {
		return &OpError{Code: "ATTACHMENT_CHANGED", Message: "attachment content differs from the accepted request"}
	}
	return nil
}

// Read verifies the very buffer used for browser upload or provider encoding.
func (a AttachmentBinding) Read(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.Inline != nil {
		return a.verified(a.Inline)
	}
	f, err := openAttachment(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return a.readFile(ctx, f)
}

func openAttachment(path string) (*os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_INVALID_PATH (%s): %w", filepath.Base(path), err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if isProtectedSegment(path) || isProtectedSegment(abs) || isProtectedSegment(resolved) {
		return nil, &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("attachment %q is in a protected path", filepath.Base(path))}
	}
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_READ_FAILED (%s): %w", filepath.Base(path), err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_READ_FAILED (%s): %w", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("ATTACHMENT_IS_DIR (%s): expected a regular file", filepath.Base(path))
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_READ_FAILED (%s): %w", filepath.Base(path), err)
	}
	return f, nil
}

func (a AttachmentBinding) readFile(ctx context.Context, f *os.File) ([]byte, error) {
	name := filepath.Base(f.Name())
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_READ_FAILED (%s): %w", name, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxSandboxUpload {
		return nil, fmt.Errorf("ATTACHMENT_INVALID_SIZE (%s): %d bytes", name, info.Size())
	}
	raw, err := readUpload(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_READ_FAILED (%s): %w", name, err)
	}
	return a.verified(raw)
}

func uploadName(path, mode string) string {
	name := filepath.Base(path)
	if !IsTranscodableAudioExt(filepath.Ext(name), mode) {
		return name
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if stem == "" {
		stem = "audio"
	}
	return stem + "." + strings.ToLower(strings.TrimSpace(mode))
}

// ValidateUploadNames checks the browser-visible namespace before the first upload.
func ValidateUploadNames(paths []string, mode string) error {
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		name := uploadName(strings.TrimSpace(p), mode)
		if seen[name] {
			return &OpError{Code: "UPLOAD_DUPLICATE", Message: fmt.Sprintf("multiple attachments upload as %q; use distinct filenames", name)}
		}
		seen[name] = true
	}
	return nil
}

// UploadBytes returns the verified payload and the name presented to the worker.
func (a AttachmentBinding) UploadBytes(ctx context.Context, path, mode string) (string, []byte, error) {
	name := filepath.Base(path)
	mode, err := NormalizeTranscodeAudioMode(mode)
	if err != nil {
		return "", nil, err
	}
	if a.Inline != nil || !IsTranscodableAudioExt(filepath.Ext(path), mode) {
		raw, err := a.Read(ctx, path)
		return name, raw, err
	}
	raw, err := a.transcode(ctx, path, mode)
	if err != nil {
		return "", nil, fmt.Errorf("ATTACHMENT_TRANSCODE_FAILED (%s): %w", name, err)
	}
	return uploadName(path, mode), raw, nil
}
