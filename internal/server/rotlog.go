package server

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// DefaultStageLogMaxBytes is 10 MiB per log file before rotating.
	DefaultStageLogMaxBytes = 10 << 20
	// DefaultStageLogMaxBackups retains up to 3 rotated historical files (.1, .2, .3).
	DefaultStageLogMaxBackups = 3
)

// RotatingFileWriter is a concurrency-safe io.WriteCloser that rotates the
// active log file once its size would exceed maxBytes, keeping up to maxBackups
// historical copies (<path>.1 .. <path>.<maxBackups>).
type RotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
}

// NewRotatingFileWriter opens or creates path with automatic size-based rotation.
func NewRotatingFileWriter(path string, maxBytes int64, maxBackups int) (*RotatingFileWriter, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("rotating log path is required")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultStageLogMaxBytes
	}
	if maxBackups <= 0 {
		maxBackups = DefaultStageLogMaxBackups
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	w := &RotatingFileWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = info.Size()
	return nil
}

// Write appends p to the active log file, rotating beforehand if adding p would
// exceed maxBytes (and the current file already has bytes).
func (w *RotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *RotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Sync()
		_ = w.file.Close()
		w.file = nil
	}
	// Remove oldest backup if it exists, then shift .N-1 -> .N downwards.
	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)
	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Remove(dst)
			_ = os.Rename(src, dst)
		}
	}
	if _, err := os.Stat(w.path); err == nil {
		firstBak := fmt.Sprintf("%s.1", w.path)
		_ = os.Remove(firstBak)
		if err := os.Rename(w.path, firstBak); err != nil {
			// If rename fails (e.g. transiently locked on Windows), fall back to reopening.
			_ = err
		}
	}
	w.size = 0
	return w.openLocked()
}

// Close flushes and closes the underlying file handle.
func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// Path returns the active log file path.
func (w *RotatingFileWriter) Path() string {
	return w.path
}

// InitRotatingLogger opens a RotatingFileWriter at path and configures both the
// standard log package and log/slog default logger to emit into it.
func InitRotatingLogger(path string, maxBytes int64, maxBackups int) (*RotatingFileWriter, error) {
	w, err := NewRotatingFileWriter(path, maxBytes, maxBackups)
	if err != nil {
		return nil, err
	}
	log.SetOutput(w)
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	return w, nil
}

// TailFileLines returns up to the last maxLines lines from path (bounded read so
// huge logs never exhaust memory). Returns an empty slice if the file does not exist.
func TailFileLines(path string, maxLines int) []string {
	path = strings.TrimSpace(path)
	if path == "" || maxLines <= 0 {
		return []string{}
	}
	f, err := os.Open(path)
	if err != nil {
		return []string{}
	}
	defer f.Close()

	// Read at most the last 256 KiB so tailing a 10 MiB log stays instantaneous.
	const maxReadBytes int64 = 256 << 10
	if info, err := f.Stat(); err == nil && info.Size() > maxReadBytes {
		_, _ = f.Seek(info.Size()-maxReadBytes, io.SeekStart)
	}

	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	if lines == nil {
		return []string{}
	}
	return lines
}
