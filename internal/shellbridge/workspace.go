package shellbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	MaxReadBytes    = 512 * 1024 // 512 KiB
	MaxWriteBytes   = 1024 * 1024
	MaxListEntries  = 250
	MaxSearchHits   = 80
	MaxSearchFileSz = 512 * 1024
	MaxBackupFiles  = 100
)

var backupFileSeq atomic.Uint64

var searchSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"dist":         true,
	"build":        true,
	".next":        true,
	".cache":       true,
	"coverage":     true,
	"bin":          true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	".ruff_cache":  true,
}

var searchSkipExts = map[string]bool{
	".wav": true, ".flac": true, ".mp3": true, ".ogg": true, ".m4a": true, ".aac": true,
	".mp4": true, ".mov": true, ".mkv": true, ".avi": true, ".webm": true,
	".mid": true, ".midi": true, ".riff": true, ".briff": true, ".cpr": true,
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true, ".bmp": true, ".ico": true,
	".pdf": true, ".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".xz": true, ".7z": true, ".rar": true,
	".sqlite": true, ".sqlite3": true, ".db": true, ".db-wal": true, ".db-shm": true,
	".pyc": true, ".pyo": true, ".exe": true, ".dll": true, ".so": true, ".dylib": true, ".pyd": true, ".wasm": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true,
	".bin": true, ".dat": true, ".npy": true, ".npz": true, ".pt": true, ".pth": true, ".onnx": true, ".safetensors": true, ".ckpt": true,
}

// Workspace enforces a strict workspace root jail for WebLLM bridge file operations.
// It intentionally exposes simple workspace file operations only — never a local shell.
type Workspace struct {
	Root       string
	BackupDir  string
	MaxBackups int
	Checkpoint *TurnCheckpoint
}

// NewWorkspace resolves and validates a workspace root directory.
func NewWorkspace(root string) (*Workspace, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("invalid workspace root: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return nil, errors.New("workspace root must be an existing directory")
	}
	backupDir := filepath.Join(os.TempDir(), "webllm-local-agent-backups")
	return &Workspace{Root: realRoot, BackupDir: backupDir, MaxBackups: MaxBackupFiles}, nil
}

// Resolve validates a workspace-relative path against root-jail and secret denylist rules.
func (w *Workspace) Resolve(relRaw string, mustExist bool) (absPath string, relSlash string, err error) {
	relRaw = strings.TrimSpace(relRaw)
	if relRaw == "" {
		relRaw = "."
	}
	if !filepath.IsLocal(relRaw) || strings.ContainsAny(relRaw, ":\x00") || strings.HasPrefix(relRaw, "\\") {
		return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "absolute paths are forbidden"}
	}
	cleaned := filepath.Clean(relRaw)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "path escapes workspace root"}
	}
	if cleaned != "." && isProtectedSegment(cleaned) {
		return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: fmt.Sprintf("protected path %q is forbidden", cleaned)}
	}

	candidate := filepath.Join(w.Root, cleaned)
	if mustExist {
		resolved, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr != nil {
			if errors.Is(evalErr, os.ErrNotExist) {
				return "", "", &OpError{Code: "NOT_FOUND", Message: fmt.Sprintf("path %q does not exist", relRaw)}
			}
			return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: evalErr.Error()}
		}
		if !withinRoot(w.Root, resolved) {
			return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "symlink escapes workspace root"}
		}
		candidate = resolved
	} else {
		parent := filepath.Dir(candidate)
		resolvedParent, evalErr := filepath.EvalSymlinks(parent)
		if evalErr != nil {
			return "", "", &OpError{Code: "NOT_FOUND", Message: fmt.Sprintf("parent directory missing: %v", evalErr)}
		}
		if !withinRoot(w.Root, resolvedParent) {
			return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "parent directory escapes workspace root"}
		}
		candidate = filepath.Join(resolvedParent, filepath.Base(candidate))
		if linfo, lerr := os.Lstat(candidate); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "refused to write through symlink"}
		}
	}
	rel, err := filepath.Rel(w.Root, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "resolved path escapes workspace root"}
	}
	if rel != "." && isProtectedSegment(rel) {
		return "", "", &OpError{Code: "PATH_OUTSIDE_ROOT", Message: fmt.Sprintf("resolved protected path %q is forbidden", filepath.ToSlash(rel))}
	}
	return candidate, filepath.ToSlash(rel), nil
}

func withinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func isProtectedSegment(cleaned string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(cleaned), "/") {
		lower := strings.ToLower(strings.TrimRight(seg, " ."))
		if lower == ".git" || lower == "credentials" || lower == ".env" || strings.HasPrefix(lower, ".env.") {
			return true
		}
		if lower == "id_ed25519" || lower == "id_dsa" || lower == "id_ecdsa" || strings.HasPrefix(lower, "id_rsa") {
			return true
		}
		if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") ||
			strings.HasSuffix(lower, ".pfx") || strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".kdbx") {
			return true
		}
	}
	return false
}

// OpError carries a stable machine-readable bridge error code.
type OpError struct {
	Code    string
	Message string
}

func (e *OpError) Error() string {
	return e.Code + ": " + e.Message
}

func (w *Workspace) backupBeforeWrite(absPath, relSlash string) string {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return ""
	}
	if err := os.MkdirAll(w.BackupDir, 0o755); err != nil {
		return ""
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(relSlash)
	seq := backupFileSeq.Add(1)
	dest := filepath.Join(w.BackupDir, fmt.Sprintf("%s_%06d_%s.bak", time.Now().Format("20060102-150405.000"), seq, safe))
	if err := os.WriteFile(dest, raw, 0o600); err != nil {
		return ""
	}
	w.pruneBackups()
	return dest
}

// pruneBackups bounds w.BackupDir to at most MaxBackups (default MaxBackupFiles=100)
// recent .bak files, removing the oldest ones to prevent unbounded temp-dir growth.
func (w *Workspace) pruneBackups() {
	if w == nil || strings.TrimSpace(w.BackupDir) == "" {
		return
	}
	limit := w.MaxBackups
	if limit <= 0 {
		limit = MaxBackupFiles
	}
	entries, err := os.ReadDir(w.BackupDir)
	if err != nil {
		return
	}
	type backupItem struct {
		name    string
		modTime int64
	}
	items := make([]backupItem, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".bak") {
			continue
		}
		var modNs int64
		if info, infoErr := entry.Info(); infoErr == nil {
			modNs = info.ModTime().UnixNano()
		}
		items = append(items, backupItem{name: entry.Name(), modTime: modNs})
	}
	if len(items) <= limit {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].modTime != items[j].modTime {
			return items[i].modTime < items[j].modTime
		}
		return items[i].name < items[j].name
	})
	excess := len(items) - limit
	for i := 0; i < excess; i++ {
		_ = os.Remove(filepath.Join(w.BackupDir, items[i].name))
	}
}

func writeAtomic(dest string, data []byte) error {
	return writeAtomicContext(context.Background(), dest, data)
}

func writeAtomicContext(ctx context.Context, dest string, data []byte) error {
	if err := budgetErr(ctx); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".ac-bridge-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := budgetErr(ctx); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	ok = true
	return nil
}

// RecyclePath moves an absolute file or directory path into the OS Recycle Bin (never permanent delete).
func RecyclePath(absPath string) error {
	clean := filepath.Clean(strings.TrimSpace(absPath))
	if clean == "" || clean == "." {
		return fmt.Errorf("INVALID_PATH: empty path")
	}
	return moveToRecycleBin(clean)
}

func (w *Workspace) List(rel string) (map[string]any, error) {
	return w.list(rel, 0, MaxListEntries)
}

func (w *Workspace) list(rel string, offset, limit int) (map[string]any, error) {
	if limit == 0 {
		limit = MaxListEntries
	}
	abs, relSlash, err := w.Resolve(rel, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, &OpError{Code: "NOT_FOUND", Message: err.Error()}
	}
	if !info.IsDir() {
		return nil, &OpError{Code: "INVALID_CMD", Message: "path is not a directory"}
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	items := make([]map[string]any, 0, min(len(entries), MaxListEntries))
	truncated := false
	skip := offset
	for _, entry := range entries {
		name := entry.Name()
		if isProtectedSegment(name) {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		if len(items) >= limit {
			truncated = true
			break
		}
		typ := "other"
		var size int64
		if entry.Type()&os.ModeSymlink != 0 {
			typ = "symlink"
		} else if entry.IsDir() {
			typ = "dir"
		} else if entry.Type().IsRegular() {
			typ = "file"
			if fi, fiErr := entry.Info(); fiErr == nil {
				size = fi.Size()
			}
		}
		items = append(items, map[string]any{"name": name, "type": typ, "size": size})
	}
	return pageResult(relSlash, "entries", items, offset, truncated), nil
}

func (w *Workspace) Stat(rel string) (map[string]any, error) {
	abs, relSlash, err := w.Resolve(rel, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, &OpError{Code: "NOT_FOUND", Message: err.Error()}
	}
	typ := "file"
	if info.IsDir() {
		typ = "dir"
	}
	return map[string]any{
		"path":  relSlash,
		"type":  typ,
		"size":  info.Size(),
		"mtime": info.ModTime().UTC().Format(time.RFC3339),
	}, nil
}

func (w *Workspace) Read(rel string, startLine, endLine int) (map[string]any, error) {
	if startLine < 0 || endLine < 0 || endLine > 0 && endLine < startLine {
		return nil, &OpError{Code: "INVALID_CMD", Message: "invalid line range"}
	}
	abs, relSlash, err := w.Resolve(rel, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, &OpError{Code: "NOT_FOUND", Message: err.Error()}
	}
	if info.IsDir() {
		return nil, &OpError{Code: "IS_DIR", Message: "cannot read a directory"}
	}
	if !info.Mode().IsRegular() {
		return nil, &OpError{Code: "INVALID_PATH", Message: "expected a regular file"}
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, MaxReadBytes+1)
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	truncated := n > MaxReadBytes
	if truncated {
		n = MaxReadBytes
	}
	data := buf[:n]
	if truncated {
		data = trimIncompleteUTF8Tail(data)
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, &OpError{Code: "BINARY", Message: "file is binary; use upload_to_sandbox to inspect it in sandbox"}
	}
	text := string(data)
	if startLine > 0 || endLine > 0 {
		lines := strings.Split(text, "\n")
		s := max(1, startLine)
		e := endLine
		if e <= 0 || e > len(lines) {
			e = len(lines)
		}
		if s > len(lines) {
			text = ""
		} else {
			text = strings.Join(lines[s-1:e], "\n")
		}
	}
	return map[string]any{
		"path":      relSlash,
		"size":      info.Size(),
		"truncated": truncated,
		"content":   text,
	}, nil
}

func (w *Workspace) Search(pattern, relDir string) (map[string]any, error) {
	return w.search(context.Background(), pattern, relDir)
}

func (w *Workspace) search(ctx context.Context, pattern, relDir string) (map[string]any, error) {
	return w.searchPage(ctx, Command{Pattern: pattern, Path: relDir})
}

func (w *Workspace) searchPage(ctx context.Context, c Command) (map[string]any, error) {
	pattern, relDir := c.Pattern, c.Path
	limit, skip := c.Limit, c.Offset
	if limit == 0 {
		limit = MaxSearchHits
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, &OpError{Code: "INVALID_CMD", Message: "search pattern is required"}
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, &OpError{Code: "INVALID_CMD", Message: "invalid regex: " + err.Error()}
	}
	absDir, relSlash, err := w.Resolve(relDir, true)
	if err != nil {
		return nil, err
	}
	hits := make([]map[string]any, 0, 16)
	truncated := false
	err = filepath.WalkDir(absDir, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != absDir && (searchSkipDirs[d.Name()] || isProtectedSegment(d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || isProtectedSegment(d.Name()) {
			return nil
		}
		if searchSkipExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > MaxSearchFileSz {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			return nil
		}
		relFile, err := filepath.Rel(w.Root, p)
		if err != nil {
			return nil
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for idx, line := range lines {
			if idx%1024 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			if re.MatchString(line) {
				if skip > 0 {
					skip--
					continue
				}
				if len(hits) >= limit {
					truncated = true
					return fs.SkipAll
				}
				hit := map[string]any{
					"path": filepath.ToSlash(relFile),
					"line": idx + 1,
					"text": snippet(line),
				}
				if c.Context > 0 {
					first, last := max(0, idx-c.Context), min(len(lines), idx+c.Context+1)
					text := make([]any, 0, last-first)
					for _, l := range lines[first:last] {
						text = append(text, snippet(l))
					}
					hit["startLine"], hit["endLine"], hit["context"] = first+1, last, text
				}
				hits = append(hits, hit)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := pageResult(relSlash, "hits", hits, c.Offset, truncated)
	result["pattern"] = pattern
	return result, nil
}

func snippet(s string) string {
	s = strings.TrimRight(s, "\r")
	if len(s) > 180 {
		return truncateUTF8Bytes(s, 180) + "..."
	}
	return s
}

func pageResult[T any](rel, key string, items []T, offset int, truncated bool) map[string]any {
	used := 0
	for i, item := range items {
		b, _ := json.Marshal(item)
		used += len(b) + 1
		if i > 0 && used > MaxResultChars-1024 {
			truncated = true
			items = items[:i]
			break
		}
	}
	result := map[string]any{"path": rel, key: items, "truncated": truncated, "offset": offset}
	if truncated {
		result["nextOffset"] = offset + len(items)
	}
	return result
}

func (w *Workspace) Write(rel, content string) (map[string]any, error) {
	return w.write(context.Background(), rel, content)
}

func (w *Workspace) write(ctx context.Context, rel, content string) (map[string]any, error) {
	if len(content) > MaxWriteBytes {
		return nil, &OpError{Code: "TOO_LARGE", Message: "content exceeds 1 MiB limit"}
	}
	abs, relSlash, err := w.Resolve(rel, false)
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(abs); statErr == nil && info.IsDir() {
		return nil, &OpError{Code: "IS_DIR", Message: "cannot overwrite a directory"}
	}
	if w.Checkpoint != nil {
		w.Checkpoint.RecordBeforeWrite(abs, relSlash)
	}
	bak := w.backupBeforeWrite(abs, relSlash)
	if err := writeAtomicContext(ctx, abs, []byte(content)); err != nil {
		return nil, err
	}
	return map[string]any{"path": relSlash, "bytes": len(content), "backup": bak}, nil
}

func (w *Workspace) Append(rel, content string) (map[string]any, error) {
	return w.appendFile(context.Background(), rel, content)
}

func (w *Workspace) appendFile(ctx context.Context, rel, content string) (map[string]any, error) {
	abs, relSlash, err := w.Resolve(rel, false)
	if err != nil {
		return nil, err
	}
	existing, readErr := os.ReadFile(abs)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, readErr
	}
	if len(existing)+len(content) > MaxWriteBytes {
		return nil, &OpError{Code: "TOO_LARGE", Message: "resulting file exceeds 1 MiB limit"}
	}
	if w.Checkpoint != nil {
		w.Checkpoint.RecordBeforeWrite(abs, relSlash)
	}
	bak := w.backupBeforeWrite(abs, relSlash)
	combined := append(existing, []byte(content)...)
	if err := writeAtomicContext(ctx, abs, combined); err != nil {
		return nil, err
	}
	return map[string]any{"path": relSlash, "bytes": len(combined), "appended": len(content), "backup": bak}, nil
}

func (w *Workspace) Edit(rel, oldText, newText string) (map[string]any, error) {
	return w.edit(context.Background(), rel, oldText, newText)
}

func (w *Workspace) edit(ctx context.Context, rel, oldText, newText string) (map[string]any, error) {
	change, err := w.prepareEdit(rel, oldText, newText)
	if err != nil {
		return nil, err
	}
	if w.Checkpoint != nil {
		w.Checkpoint.RecordBeforeWrite(change.abs, change.path)
	}
	bak := w.backupBeforeWrite(change.abs, change.path)
	if err := writeAtomicContext(ctx, change.abs, []byte(change.updated)); err != nil {
		return nil, err
	}
	return map[string]any{"path": change.path, "bytes": len(change.updated), "backup": bak}, nil
}

type textEdit struct{ abs, path, original, updated string }

func (w *Workspace) prepareEdit(rel, oldText, newText string) (*textEdit, error) {
	if oldText == "" {
		return nil, &OpError{Code: "INVALID_CMD", Message: "old text is required"}
	}
	abs, relSlash, err := w.Resolve(rel, true)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, &OpError{Code: "BINARY", Message: "cannot edit binary file"}
	}
	text := string(raw)
	count := strings.Count(text, oldText)
	if count == 0 {
		return nil, &OpError{Code: "OLD_NOT_FOUND", Message: "target snippet not found"}
	}
	if count > 1 {
		return nil, &OpError{Code: "AMBIGUOUS_OLD", Message: fmt.Sprintf("target snippet matched %d times; provide more context", count)}
	}
	updated := strings.Replace(text, oldText, newText, 1)
	if len(updated) > MaxWriteBytes {
		return nil, &OpError{Code: "TOO_LARGE", Message: "resulting file exceeds 1 MiB limit"}
	}
	return &textEdit{abs, relSlash, text, updated}, nil
}

func (w *Workspace) Move(fromRel, toRel string) (map[string]any, error) {
	return w.move(context.Background(), fromRel, toRel)
}

func (w *Workspace) move(ctx context.Context, fromRel, toRel string) (map[string]any, error) {
	srcAbs, srcSlash, err := w.Resolve(fromRel, true)
	if err != nil {
		return nil, err
	}
	dstAbs, dstSlash, err := w.Resolve(toRel, false)
	if err != nil {
		return nil, err
	}
	if _, statErr := os.Stat(dstAbs); statErr == nil {
		return nil, &OpError{Code: "TARGET_EXISTS", Message: fmt.Sprintf("destination %q already exists", dstSlash)}
	}
	if w.Checkpoint != nil {
		w.Checkpoint.RecordBeforeWrite(srcAbs, srcSlash)
		w.Checkpoint.RecordBeforeWrite(dstAbs, dstSlash)
	}
	if err := budgetErr(ctx); err != nil {
		return nil, err
	}
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		return nil, err
	}
	return map[string]any{"from": srcSlash, "to": dstSlash}, nil
}

// trimIncompleteUTF8Tail strips at most 3 trailing bytes of a multi-byte UTF-8
// rune that was split by a fixed-size read cap, while preserving complete runes
// and leaving genuinely invalid binary bytes intact.
func trimIncompleteUTF8Tail(data []byte) []byte {
	n := len(data)
	if n == 0 {
		return data
	}
	limit := max(0, n-3)
	for i := n - 1; i >= limit; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return data[:i]
			}
			return data
		}
	}
	return data
}

func (w *Workspace) Recycle(rel string) (map[string]any, error) {
	return w.recycle(context.Background(), rel)
}

func (w *Workspace) recycle(ctx context.Context, rel string) (map[string]any, error) {
	abs, relSlash, err := w.Resolve(rel, true)
	if err != nil {
		return nil, err
	}
	if abs == w.Root {
		return nil, &OpError{Code: "PATH_OUTSIDE_ROOT", Message: "refused to recycle workspace root"}
	}
	if w.Checkpoint != nil {
		w.Checkpoint.RecordBeforeWrite(abs, relSlash)
	}
	if err := budgetErr(ctx); err != nil {
		return nil, err
	}
	if err := moveToRecycleBin(abs); err != nil {
		return nil, err
	}
	return map[string]any{"path": relSlash, "recycled": true}, nil
}
