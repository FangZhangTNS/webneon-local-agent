package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"webllm-local-agent/internal/shellbridge"
)

const (
	maxPackTotalBytes   = 512 << 10 // 512 KiB total packed source bundle
	maxPackSingleBytes  = 128 << 10 // 128 KiB per file before truncation
	maxPackFileCount    = 80
	defaultTreeMaxLines = 250
	defaultTreeMaxDepth = 4
)

var packIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"bin":          true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	".idea":        true,
	".vscode":      true,
	"target":       true,
}

func isIgnoredPackDir(name string) bool {
	return packIgnoredDirs[strings.ToLower(strings.TrimSpace(name))]
}

// buildWorkspaceTree renders a compact, deterministic directory tree for wsRoot
// so WebNeon can skip opening `find`/`ls` turns.
func buildWorkspaceTree(wsRoot string, maxLines int) string {
	if maxLines <= 0 {
		maxLines = defaultTreeMaxLines
	}
	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		absRoot = wsRoot
	}
	var lines []string
	truncated := false
	_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == absRoot {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		depth := strings.Count(relSlash, "/") + 1
		if d.IsDir() {
			if isIgnoredPackDir(d.Name()) {
				return filepath.SkipDir
			}
			if depth > defaultTreeMaxDepth {
				return filepath.SkipDir
			}
		}
		if len(lines) >= maxLines {
			truncated = true
			return fs.SkipAll
		}
		if d.IsDir() {
			lines = append(lines, relSlash+"/")
		} else {
			sizeSuffix := ""
			if info, statErr := d.Info(); statErr == nil {
				sizeSuffix = fmt.Sprintf(" (%dB)", info.Size())
			}
			lines = append(lines, relSlash+sizeSuffix)
		}
		return nil
	})
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## [Pre-Attached] Workspace Tree\n\n```text\n")
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	if truncated {
		fmt.Fprintf(&b, "... (truncated at %d entries)\n", maxLines)
	}
	b.WriteString("```\n")
	return b.String()
}

type contextPack struct {
	data  []byte
	paths []string
}

// Preview and upload must hash the same Markdown, independent of its temporary name.
func buildContextPack(wsRoot string, specs []string, restrict bool) (contextPack, error) {
	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return contextPack{}, err
	}
	var ws *shellbridge.Workspace
	if restrict {
		ws, err = shellbridge.NewWorkspace(absRoot)
		if err != nil {
			return contextPack{}, fmt.Errorf("--pack: %w", err)
		}
		absRoot = ws.Root
	}
	seen := map[string]bool{}
	var files []string

	addFile := func(p string) {
		if len(files) >= maxPackFileCount {
			return
		}
		abs, aErr := filepath.Abs(p)
		if aErr != nil {
			return
		}
		if restrict && strings.Contains(abs, "~") {
			abs = expandPackPath(abs)
		}
		key := strings.ToLower(filepath.Clean(abs))
		if seen[key] {
			return
		}
		info, sErr := os.Stat(abs)
		if sErr != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return
		}
		seen[key] = true
		files = append(files, abs)
	}

	addDir := func(dir string) {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if p != dir && isIgnoredPackDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if len(files) >= maxPackFileCount {
				return fs.SkipAll
			}
			addFile(p)
			return nil
		})
	}

	expandedSpecs := make([]string, 0, len(specs))
	for _, rawSpec := range specs {
		if strings.Contains(rawSpec, ",") {
			for _, part := range strings.Split(rawSpec, ",") {
				if p := strings.TrimSpace(part); p != "" {
					expandedSpecs = append(expandedSpecs, p)
				}
			}
			continue
		}
		if p := strings.TrimSpace(rawSpec); p != "" {
			expandedSpecs = append(expandedSpecs, p)
		}
	}
	for _, rawSpec := range expandedSpecs {
		spec := strings.TrimSpace(rawSpec)
		if spec == "" {
			continue
		}
		pattern := spec
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(absRoot, pattern)
		}
		hasGlob := strings.ContainsAny(spec, "*?[")
		if hasGlob {
			matches, gErr := filepath.Glob(pattern)
			if gErr != nil {
				return contextPack{}, fmt.Errorf("invalid --pack glob %q: %w", rawSpec, gErr)
			}
			sort.Strings(matches)
			for _, m := range matches {
				if info, sErr := os.Stat(m); sErr == nil {
					if info.IsDir() {
						addDir(m)
					} else {
						addFile(m)
					}
				}
			}
			continue
		}
		info, sErr := os.Stat(pattern)
		if sErr != nil {
			return contextPack{}, fmt.Errorf("--pack path not found: %s", rawSpec)
		}
		if info.IsDir() {
			addDir(pattern)
		} else {
			addFile(pattern)
		}
	}

	if len(files) == 0 {
		return contextPack{}, fmt.Errorf("--pack matched no readable files")
	}

	var buf bytes.Buffer
	buf.WriteString("# Pre-Packed Source Context Bundle\n\n")
	buf.WriteString("Use the files below directly before issuing `@@SH` read commands.\n\n")

	var paths []string
	totalBytes := 0
	for _, f := range files {
		if totalBytes >= maxPackTotalBytes {
			break
		}
		path := f
		if restrict {
			rel, err := filepath.Rel(absRoot, f)
			if err != nil {
				return contextPack{}, fmt.Errorf("--pack: %w", err)
			}
			if path, _, err = ws.Resolve(rel, true); err != nil {
				return contextPack{}, fmt.Errorf("--pack: %w", err)
			}
		}
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(file, maxPackSingleBytes+1))
		_ = file.Close()
		if rErr != nil || len(raw) == 0 {
			continue
		}
		limit := min(maxPackSingleBytes, maxPackTotalBytes-totalBytes)
		truncated := len(raw) > limit
		if truncated {
			if limit < 256 {
				break
			}
			for limit > 0 && !utf8.RuneStart(raw[limit]) {
				limit--
			}
			raw = raw[:limit]
		}
		if len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			continue
		}
		displayPath := f
		if rel, rErr := filepath.Rel(absRoot, f); rErr == nil && !strings.HasPrefix(rel, "..") {
			displayPath = filepath.ToSlash(rel)
		}
		lang := strings.TrimPrefix(strings.ToLower(filepath.Ext(f)), ".")
		fmt.Fprintf(&buf, "## FILE: %s\n\n```%s\n", displayPath, lang)
		buf.Write(raw)
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			buf.WriteByte('\n')
		}
		if truncated {
			buf.WriteString("... [truncated by --pack size budget]\n")
		}
		buf.WriteString("```\n\n")
		paths = append(paths, f)
		totalBytes += len(raw)
	}

	if len(paths) == 0 {
		return contextPack{}, fmt.Errorf("--pack matched no UTF-8 text files")
	}
	return contextPack{data: buf.Bytes(), paths: paths}, nil
}

func isFragileWebGeminiAudioExt(ext string) bool {
	return shellbridge.IsFragileWebGeminiAudioExt(ext)
}

// Only the worker knows when a queued attachment has finished being read.
func prepareAudioAttachments(paths []string, transcodeMode string) ([]string, error) {
	mode, err := shellbridge.NormalizeTranscodeAudioMode(transcodeMode)
	if err != nil {
		return nil, err
	}
	if mode == "mp3" || mode == "wav" {
		return paths, nil
	}
	for _, p := range paths {
		_, _, warn, _ := shellbridge.PrepareAudioFile(p, "none")
		if warn != "" {
			fmt.Fprintf(os.Stderr, "[wla] warning: %s\n", warn)
		}
	}
	return paths, nil
}
