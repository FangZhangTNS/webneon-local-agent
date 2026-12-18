package shellbridge

import (
	"fmt"
	"os"
	"strings"
)

const maxDiffPreviewChars = 3600

// UnifiedDiffText computes a compact, readable unified-style line diff between oldText and newText.
func UnifiedDiffText(relPath, oldText, newText string) string {
	oldNorm := strings.ReplaceAll(oldText, "\r\n", "\n")
	newNorm := strings.ReplaceAll(newText, "\r\n", "\n")
	if oldNorm == newNorm {
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n(no content changes)", relPath, relPath)
	}
	oldLines := splitNonEmptyLines(oldNorm)
	newLines := splitNonEmptyLines(newNorm)

	// Find common prefix and suffix to keep diff tight and deterministic.
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	ctxBefore := prefix - 3
	if ctxBefore < 0 {
		ctxBefore = 0
	}
	ctxAfterOld := oldEnd + 3
	if ctxAfterOld > len(oldLines) {
		ctxAfterOld = len(oldLines)
	}
	ctxAfterNew := newEnd + 3
	if ctxAfterNew > len(newLines) {
		ctxAfterNew = len(newLines)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", relPath, relPath)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", ctxBefore+1, ctxAfterOld-ctxBefore, ctxBefore+1, ctxAfterNew-ctxBefore)
	for i := ctxBefore; i < prefix; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	for i := prefix; i < oldEnd; i++ {
		b.WriteString("-" + oldLines[i] + "\n")
	}
	for i := prefix; i < newEnd; i++ {
		b.WriteString("+" + newLines[i] + "\n")
	}
	for i := oldEnd; i < ctxAfterOld; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	out := strings.TrimRight(b.String(), "\n")
	if len(out) > maxDiffPreviewChars {
		out = truncateUTF8Bytes(out, maxDiffPreviewChars-20) + "\n...[diff truncated]"
	}
	return out
}

func splitNonEmptyLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// PreviewWriteDiff builds an approval diff preview before writing relPath.
func PreviewWriteDiff(ws *Workspace, relPath, newContent string) string {
	if ws == nil {
		return relPath
	}
	abs, slash, err := ws.Resolve(relPath, false)
	if err != nil {
		return relPath
	}
	oldRaw, rErr := os.ReadFile(abs)
	if rErr != nil {
		return UnifiedDiffText(slash+" (new file)", "", newContent)
	}
	return UnifiedDiffText(slash, string(oldRaw), newContent)
}

// PreviewEditDiff builds an approval diff preview before applying a unique edit on relPath.
func PreviewEditDiff(ws *Workspace, relPath, oldStr, newStr string) string {
	if ws == nil {
		return relPath
	}
	abs, slash, err := ws.Resolve(relPath, true)
	if err != nil {
		return relPath
	}
	oldRaw, rErr := os.ReadFile(abs)
	if rErr != nil {
		return relPath
	}
	oldText := string(oldRaw)
	newText := strings.Replace(oldText, oldStr, newStr, 1)
	return UnifiedDiffText(slash, oldText, newText)
}

// PreviewAppendDiff builds an approval diff preview before appending to relPath.
func PreviewAppendDiff(ws *Workspace, relPath, appendContent string) string {
	if ws == nil {
		return relPath
	}
	abs, slash, err := ws.Resolve(relPath, false)
	if err != nil {
		return relPath
	}
	oldRaw, _ := os.ReadFile(abs)
	oldText := string(oldRaw)
	return UnifiedDiffText(slash, oldText, oldText+appendContent)
}

// PreviewRecycleDiff summarizes the file targeted for Recycle Bin removal.
func PreviewRecycleDiff(ws *Workspace, relPath string) string {
	if ws == nil {
		return "recycle " + relPath
	}
	abs, slash, err := ws.Resolve(relPath, true)
	if err != nil {
		return "recycle " + relPath
	}
	info, sErr := os.Stat(abs)
	if sErr != nil {
		return "recycle " + slash
	}
	if info.IsDir() {
		return fmt.Sprintf("recycle directory: %s", slash)
	}
	return fmt.Sprintf("recycle file: %s (%d bytes -> OS Recycle Bin)", slash, info.Size())
}
