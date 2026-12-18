package shellbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

func validateGlob(pattern string) error {
	if len(pattern) > 1024 || strings.HasPrefix(pattern, "/") || strings.ContainsAny(pattern, ":\\\x00") {
		return errors.New("expected a relative slash-separated glob")
	}
	for _, part := range strings.Split(pattern, "/") {
		if part == "" || part == ".." || part == "." || isProtectedSegment(part) {
			return errors.New("invalid glob path segment")
		}
		if _, err := path.Match(part, ""); err != nil {
			return err
		}
	}
	return nil
}

// Match ** by carrying the reachable prefix lengths across path segments.
// Repeated ** segments must not cause exponential backtracking.
func matchGlob(parts []string, name string) bool {
	segments := strings.Split(name, "/")
	ok := make([]bool, len(segments)+1)
	ok[0] = true
	for _, pat := range parts {
		if pat == "**" {
			for i := range segments {
				ok[i+1] = ok[i+1] || ok[i]
			}
			continue
		}
		for i := len(segments) - 1; i >= 0; i-- {
			match, _ := path.Match(pat, segments[i])
			ok[i+1] = ok[i] && match
		}
		ok[0] = false
	}
	return ok[len(segments)]
}

func (w *Workspace) glob(ctx context.Context, c Command) (map[string]any, error) {
	dir, rel, err := w.Resolve(c.Path, true)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, errors.New("glob path must be a directory")
	}
	limit, skip := c.Limit, c.Offset
	if limit == 0 {
		limit = MaxListEntries
	}
	parts := strings.Split(c.Pattern, "/")
	matches := []any{}
	truncated := false
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && (searchSkipDirs[d.Name()] || isProtectedSegment(d.Name())) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || isProtectedSegment(d.Name()) {
			return nil
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if !matchGlob(parts, filepath.ToSlash(name)) {
			return nil
		}
		if skip > 0 {
			skip--
			return nil
		}
		if len(matches) == limit {
			truncated = true
			return fs.SkipAll
		}
		matches = append(matches, path.Join(rel, filepath.ToSlash(name)))
		return nil
	})
	if err != nil {
		return nil, err
	}
	data := pageResult(rel, "matches", matches, c.Offset, truncated)
	data["pattern"] = c.Pattern
	return data, nil
}

// Skip lines incrementally so a continuation can start beyond the first 512 KiB.
// Cap the encoded content, not only the raw bytes (quotes and escapes expand).
func (w *Workspace) readRange(ctx context.Context, f FileRange, budget int) (map[string]any, error) {
	abs, rel, err := w.Resolve(f.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &OpError{Code: "INVALID_PATH", Message: "expected a regular file"}
	}
	file, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, MaxResultChars+1)
	start := max(1, f.StartLine)
	skip := f.Offset
	badOffset := &OpError{Code: "INVALID_CMD", Message: "offset must point inside startLine at a UTF-8 boundary"}
	line := 1
	end := 0
	truncated := false
	var b strings.Builder
	for f.EndLine == 0 || line <= f.EndLine {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if line == start && skip > 0 {
			chunk, err := reader.Peek(min(skip, reader.Size()))
			if err != nil || bytes.IndexByte(chunk, '\n') >= 0 {
				return nil, badOffset
			}
			_, _ = reader.Discard(len(chunk))
			skip -= len(chunk)
			if skip == 0 {
				next, err := reader.Peek(1)
				if err != nil || !utf8.RuneStart(next[0]) {
					return nil, badOffset
				}
			}
			continue
		}
		part, readErr := reader.ReadSlice('\n')
		if readErr != nil && readErr != bufio.ErrBufferFull && readErr != io.EOF {
			return nil, readErr
		}
		if len(part) == 0 {
			break
		}
		if line < start {
			if readErr != bufio.ErrBufferFull {
				line++
			}
			continue
		}
		if readErr == bufio.ErrBufferFull {
			part = trimIncompleteUTF8Tail(part)
		}
		if bytes.IndexByte(part, 0) >= 0 || !utf8.Valid(part) {
			return nil, &OpError{Code: "BINARY", Message: "expected UTF-8 text"}
		}
		if f.EndLine == line {
			part = bytes.TrimSuffix(part, []byte("\n"))
		}
		encoded, _ := json.Marshal(string(part))
		if len(encoded)-2 > budget || readErr == bufio.ErrBufferFull {
			if b.Len() == 0 {
				lo, hi := 0, len(part)
				for lo < hi {
					mid := (lo + hi + 1) / 2
					enc, _ := json.Marshal(string(trimIncompleteUTF8Tail(part[:mid])))
					if len(enc)-2 > budget {
						hi = mid - 1
					} else {
						lo = mid
					}
				}
				b.Write(trimIncompleteUTF8Tail(part[:lo]))
				end = line
			}
			truncated = true
			break
		}
		b.Write(part)
		budget -= len(encoded) - 2
		end = line
		line++
	}
	if skip != 0 {
		return nil, badOffset
	}
	data := map[string]any{"path": rel, "size": info.Size(), "content": b.String(), "startLine": start, "endLine": end, "offset": f.Offset, "truncated": truncated}
	if truncated {
		data["nextLine"] = line
		if line == end {
			data["partialLine"] = true
			data["nextOffset"] = f.Offset + b.Len()
		}
	}
	return data, nil
}

func (w *Workspace) readMany(ctx context.Context, files []FileRange) (map[string]any, error) {
	ranges := make([]map[string]any, 0, len(files))
	truncated := false
	budget := (MaxResultChars-512)/len(files) - 256
	for _, f := range files {
		data, err := w.readRange(ctx, f, budget)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, data)
		truncated = truncated || data["truncated"] == true
	}
	return map[string]any{"ranges": ranges, "truncated": truncated}, nil
}

func (w *Workspace) preview(c Command) (map[string]any, error) {
	change, err := w.prepareEdit(c.Path, c.Old, c.New)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"path": change.path, "valid": true, "bytes": len(change.updated)}
	if c.Op == "patch.preview" {
		diff := UnifiedDiffText(change.path, change.original, change.updated)
		data["diff"], data["truncated"] = diff, strings.HasSuffix(diff, "...[diff truncated]")
	}
	return data, nil
}
