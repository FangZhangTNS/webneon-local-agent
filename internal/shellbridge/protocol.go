package shellbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxBatchOpsPerTurn = 10
	MaxResultChars     = 14000
)

// Command is one parsed @@SH / @@UPLOAD / @@DOWNLOAD / @@DONE / @@BRIDGE operation emitted by WebLLM.
type Command struct {
	readOnlyMCP    bool
	Op             string      `json:"op"`
	Script         string      `json:"script,omitempty"` // For op=="sh"
	TimeoutSec     int         `json:"timeoutSec,omitempty"`
	IdleTimeoutSec int         `json:"idleTimeoutSec,omitempty"`
	Path           string      `json:"path,omitempty"`
	From           string      `json:"from,omitempty"`
	To             string      `json:"to,omitempty"`
	DestPath       string      `json:"destPath,omitempty"`
	Content        string      `json:"content,omitempty"`
	Old            string      `json:"old,omitempty"`
	New            string      `json:"new,omitempty"`
	Pattern        string      `json:"pattern,omitempty"`
	StartLine      int         `json:"startLine,omitempty"`
	EndLine        int         `json:"endLine,omitempty"`
	Files          []FileRange `json:"files,omitempty"`
	Context        int         `json:"contextLines,omitempty"`
	Limit          int         `json:"limit,omitempty"`
	Offset         int         `json:"offset,omitempty"`
	URL            string      `json:"url,omitempty"`
	Name           string      `json:"name,omitempty"`
	Overwrite      bool        `json:"overwrite,omitempty"`
	Summary        string      `json:"summary,omitempty"`
	// Room & dispatch fields
	Message     string   `json:"message,omitempty"`
	Mentions    []string `json:"mentions,omitempty"`
	Status      string   `json:"status,omitempty"`
	SinceCursor bool     `json:"sinceCursor,omitempty"`
	MaxTokens   int      `json:"maxTokens,omitempty"`
	Target      string   `json:"target,omitempty"`
	Backend     string   `json:"backend,omitempty"`
	Title       string   `json:"title,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	Wait        *bool    `json:"wait,omitempty"`
	// Subagent & MCP fields
	Role     string `json:"role,omitempty"`
	Task     string `json:"task,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Isolate  string `json:"isolate,omitempty"` // "none" | "worktree"
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	MaxTurns int    `json:"maxTurns,omitempty"`
	Server   string `json:"server,omitempty"`
	Tool     string `json:"tool,omitempty"`
}

// BridgeStepEvent streams live tool execution progress to Direct Chat UI / logs.
type BridgeStepEvent struct {
	Status    string `json:"status,omitempty"`
	Kind      string `json:"kind"` // "shell" | "tool" | "reply" | "notice"
	Op        string `json:"op,omitempty"`
	Command   string `json:"command,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	ExitCode  int    `json:"exitCode,omitempty"`
	ElapsedMs int64  `json:"elapsedMs,omitempty"`
	OK        bool   `json:"ok"`
	Output    string `json:"output,omitempty"`
	Error     string `json:"error,omitempty"`
}

// OpResult is the structured execution result returned to WebLLM in @@RESULT.
type OpResult struct {
	fatal     error
	Status    string         `json:"status,omitempty"`
	OK        bool           `json:"ok"`
	Op        string         `json:"op"`
	Data      map[string]any `json:"data,omitempty"`
	ErrorCode string         `json:"errorCode,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// trimProtocolLine removes standard whitespace plus common invisible characters
// (\u200b ZWSP, \ufeff BOM, \u00a0 NBSP, \u200c, \u200d, \u2060) from line edges.
func trimProtocolLine(line string) string {
	return strings.TrimFunc(line, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\u00a0':
			return true
		default:
			return false
		}
	})
}

func stripTrailingInlineEnd(rest string) string {
	s := trimProtocolLine(rest)
	if !strings.HasSuffix(s, "@@END") {
		return s
	}
	prefix := s[:len(s)-len("@@END")]
	if prefix == "" {
		return ""
	}
	lastRune, _ := utf8.DecodeLastRuneInString(prefix)
	if unicode.IsSpace(lastRune) || lastRune == '\u00a0' || lastRune == '\u200b' || lastRune == ';' {
		return trimProtocolLine(prefix)
	}
	return s
}

func isSHHeaderLine(trimmed string) bool {
	return trimmed == "@@SH" ||
		strings.HasPrefix(trimmed, "@@SH ") ||
		strings.HasPrefix(trimmed, "@@SH\t") ||
		strings.HasPrefix(trimmed, "@@SH\u00a0")
}

func parseFlexibleSeconds(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n, true
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		sec := int(d.Seconds())
		if sec < 1 {
			sec = 1
		}
		return sec, true
	}
	return 0, false
}

// parseSHHeaderOptions extracts optional leading timeout=45s / idle=15s attributes from a @@SH header.
func parseSHHeaderOptions(raw string) (timeoutSec int, idleSec int, remaining string) {
	cur := strings.TrimSpace(raw)
	for cur != "" {
		sp := strings.IndexAny(cur, " \t\u00a0")
		tok := cur
		rest := ""
		if sp >= 0 {
			tok = cur[:sp]
			rest = strings.TrimSpace(cur[sp:])
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			break
		}
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl != "timeout" && kl != "idle" && kl != "idle_timeout" {
			break
		}
		sec, ok := parseFlexibleSeconds(v)
		if !ok {
			break
		}
		if kl == "timeout" {
			timeoutSec = sec
		} else {
			idleSec = sec
		}
		cur = rest
	}
	return timeoutSec, idleSec, cur
}

func isBridgeHeaderLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "@@BRIDGE") {
		return false
	}
	if len(trimmed) == len("@@BRIDGE") {
		return true
	}
	r, _ := utf8.DecodeRuneInString(trimmed[len("@@BRIDGE"):])
	return unicode.IsSpace(r) || r == '\u00a0' || r == '{' || r == '['
}

func isProtocolDirectiveLine(trimmed string) bool {
	return isSHHeaderLine(trimmed) ||
		isBridgeHeaderLine(trimmed) ||
		strings.HasPrefix(trimmed, "@@SKILL ") || strings.HasPrefix(trimmed, "@@SKILL\t") || strings.HasPrefix(trimmed, "@@SKILL\u00a0") ||
		strings.HasPrefix(trimmed, "@@TOOL ") || strings.HasPrefix(trimmed, "@@TOOL\t") || strings.HasPrefix(trimmed, "@@TOOL\u00a0") ||
		strings.HasPrefix(trimmed, "@@MCP ") || strings.HasPrefix(trimmed, "@@MCP\t") || strings.HasPrefix(trimmed, "@@MCP\u00a0") ||
		strings.HasPrefix(trimmed, "@@SUBAGENT ") || strings.HasPrefix(trimmed, "@@SUBAGENT\t") || strings.HasPrefix(trimmed, "@@SUBAGENT\u00a0") ||
		strings.HasPrefix(trimmed, "@@UPLOAD ") || strings.HasPrefix(trimmed, "@@UPLOAD\t") || strings.HasPrefix(trimmed, "@@UPLOAD\u00a0") ||
		strings.HasPrefix(trimmed, "@@DOWNLOAD ") || strings.HasPrefix(trimmed, "@@DOWNLOAD\t") || strings.HasPrefix(trimmed, "@@DOWNLOAD\u00a0") ||
		trimmed == "@@DONE" || strings.HasPrefix(trimmed, "@@DONE ") || strings.HasPrefix(trimmed, "@@DONE\t") || strings.HasPrefix(trimmed, "@@DONE\u00a0")
}

func parseFenceOpen(trimmed string) (fenceChar byte, fenceLen int, info string, ok bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(trimmed[n:])
	// CommonMark: backtick fence info strings cannot contain backticks (rules out inline ```code```).
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return ch, n, rest, true
}

func isFenceClose(trimmed string, fenceChar byte, fenceLen int) bool {
	if len(trimmed) < fenceLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != fenceChar {
			return false
		}
	}
	return true
}

func firstNonEmptyInFence(lines []string, start int, fenceChar byte, fenceLen int) string {
	for k := start; k < len(lines); k++ {
		t := trimProtocolLine(lines[k])
		if t == "" {
			continue
		}
		if isFenceClose(t, fenceChar, fenceLen) {
			return ""
		}
		return t
	}
	return ""
}

func hasUpcomingEndMarker(lines []string, start int) bool {
	for k := start; k < len(lines); k++ {
		t := trimProtocolLine(lines[k])
		if t == "@@END" {
			return true
		}
		// Never cross into a subsequent @@SH block to steal its @@END marker.
		if isSHHeaderLine(t) {
			return false
		}
	}
	return false
}

// splitQuotedArgs splits a command argument string on whitespace while honoring
// single ('...') and double ("...") quotes. Unlike POSIX shlex, backslashes are
// preserved literally inside and outside quotes so Windows paths such as
// "C:\Users\demo\project\demo 1.2\file.docx" are never mangled.
func splitQuotedArgs(raw string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	inQuote := rune(0)
	hasQuote := false
	inToken := false

	for _, r := range raw {
		if inQuote != 0 {
			if r == inQuote {
				inQuote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '"' || r == '\'' {
			hasQuote = true
			inQuote = r
			inToken = true
			continue
		}
		if unicode.IsSpace(r) || r == '\u00a0' || r == '\u200b' {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteRune(r)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, hasQuote
}

// looksLikeFilenameWithExt reports whether token ends with a plausible file extension
// (e.g. ".docx", ".pdf", ".tar.gz", ".py") rather than a numeric version segment like "12.7".
func looksLikeFilenameWithExt(tok string) bool {
	s := strings.TrimSpace(tok)
	dot := strings.LastIndexByte(s, '.')
	if dot <= 0 || dot == len(s)-1 {
		return false
	}
	ext := s[dot+1:]
	if len(ext) < 1 || len(ext) > 8 {
		return false
	}
	hasAlpha := false
	for _, r := range ext {
		if unicode.IsLetter(r) {
			hasAlpha = true
		} else if !unicode.IsDigit(r) {
			return false
		}
	}
	return hasAlpha
}

func trimArgWrappers(s string) string {
	s = trimProtocolLine(s)
	s = strings.Trim(s, "`")
	s = trimProtocolLine(s)
	return s
}

// parseDownloadArgs parses `@@DOWNLOAD <dest> [name]` safely for:
//   - Quoted paths with spaces: `@@DOWNLOAD "C:\Users\demo\project\demo 1.2\a.docx" "a.docx"`
//   - Quoted directory + name:  `@@DOWNLOAD "C:\Users\demo\project\demo 1.2" "a.docx"`
//   - Unquoted paths with spaces:
//     `@@DOWNLOAD C:\Users\demo\project\demo 1.2\a.docx`
//     `@@DOWNLOAD C:\Users\demo\project\demo 1.2\a.docx a.docx`
//     `@@DOWNLOAD C:\Users\demo\project\demo 1.2 a.docx`
//     `@@DOWNLOAD C:\Users\demo\project\demo 1.2`
//   - Standard relative forms: `@@DOWNLOAD out/result.txt report.txt`, `@@DOWNLOAD report.docx`
func parseDownloadArgs(raw string) (destPath, name string) {
	rest := trimArgWrappers(stripTrailingInlineEnd(raw))
	if rest == "" {
		return "", ""
	}
	tokens, hasQuote := splitQuotedArgs(rest)
	if len(tokens) == 0 {
		return "", ""
	}
	if len(tokens) == 1 {
		return strings.Trim(tokens[0], "`\"'"), ""
	}
	if hasQuote {
		dest := strings.Trim(tokens[0], "`\"'")
		if len(tokens) == 2 {
			return dest, strings.Trim(tokens[1], "`\"'")
		}
		return dest, strings.Trim(strings.Join(tokens[1:], " "), "`\"'")
	}

	// Unquoted input with 2+ whitespace-separated fields.
	// If it contains path separators (\ or /), preserve spaces inside parent directories
	// (e.g. `C:\Users\demo\project\demo 1.2\report.docx` or `C:\Users\demo\project\demo 1.2 report.docx`).
	lastSep := strings.LastIndexAny(rest, `\/`)
	if lastSep >= 0 {
		dirPart := rest[:lastSep+1]
		tail := trimProtocolLine(rest[lastSep+1:])
		if tail == "" {
			return strings.Trim(rest, "`\"'"), ""
		}
		tailFields := strings.Fields(tail)
		if len(tailFields) == 1 {
			return strings.Trim(dirPart+tailFields[0], "`\"'"), ""
		}
		// e.g. `out/result.txt report.txt` or `C:\...\demo 1.2\a.docx a.docx`
		if looksLikeFilenameWithExt(tailFields[0]) {
			return strings.Trim(dirPart+tailFields[0], "`\"'"), strings.Trim(strings.Join(tailFields[1:], " "), "`\"'")
		}
		// e.g. `C:\Users\demo\project\demo 1.2 report.docx` (dir with space + trailing filename)
		if looksLikeFilenameWithExt(tailFields[len(tailFields)-1]) {
			destDir := strings.TrimSpace(dirPart + strings.Join(tailFields[:len(tailFields)-1], " "))
			return strings.Trim(destDir, "`\"'"), strings.Trim(tailFields[len(tailFields)-1], "`\"'")
		}
		// e.g. `C:\Users\demo\project\demo 1.2` (unquoted directory containing spaces)
		return strings.Trim(rest, "`\"'"), ""
	}

	// Unquoted relative names without separators: `out.docx report.docx` or `. report.docx`
	if len(tokens) == 2 {
		return strings.Trim(tokens[0], "`\"'"), strings.Trim(tokens[1], "`\"'")
	}
	if looksLikeFilenameWithExt(tokens[0]) || tokens[0] == "." {
		return strings.Trim(tokens[0], "`\"'"), strings.Trim(strings.Join(tokens[1:], " "), "`\"'")
	}
	return strings.Trim(rest, "`\"'"), ""
}

func parseSinglePathArg(raw string) string {
	rest := trimArgWrappers(stripTrailingInlineEnd(raw))
	if rest == "" {
		return ""
	}
	tokens, hasQuote := splitQuotedArgs(rest)
	if hasQuote && len(tokens) > 0 {
		return strings.Trim(tokens[0], "`\"'")
	}
	return strings.Trim(rest, "`\"'")
}

var (
	chineseProseMarkers = []string{
		"\u5df2\u6210\u529f", "\u6267\u884c\u6210\u529f", "\u4e0a\u4f20\u6210\u529f", "\u4e0b\u8f7d\u6210\u529f", "\u8bfb\u53d6\u6210\u529f",
		"\u5931\u8d25\u4e86", "\u6267\u884c\u5931\u8d25", "\u4e0a\u4f20\u5931\u8d25", "\u4e0b\u8f7d\u5931\u8d25", "\u8bfb\u53d6\u5931\u8d25",
		"\u5df2\u5b8c\u6210", "\u5df2\u7ecf\u5b8c\u6210", "\u5b8c\u6210\u4e86", "\u5df2\u7ed3\u675f", "\u5df2\u6267\u884c", "\u5df2\u89e6\u53d1",
		"\u547d\u4ee4", "\u6307\u4ee4", "\u6807\u7b7e", "\u7528\u4e8e", "\u8868\u793a", "\u5c06\u4f1a", "\u53ef\u4ee5", "\u65e0\u6cd5", "\u6ca1\u6709", "\u62a5\u9519", "\u51fa\u9519", "\u8d85\u65f6", "\u672a\u627e\u5230",
	}
	doneProsePrefixes = []string{
		"\u6307\u4ee4", "\u547d\u4ee4", "\u6807\u7b7e", "\u7528\u4e8e", "\u8868\u793a", "\u5df2\u89e6\u53d1", "\u5df2\u6267\u884c", "\u5c06\u4f1a", "\u53ef\u4ee5",
	}
)

// isChineseProseDirectiveArg returns true when a directive argument is Chinese
// natural-language narrative rather than an actual path, filename, or skill ID.
// Legitimate Chinese filenames (quoted, with path separators, or with a valid
// file extension and no narrative markers) are preserved.
func isChineseProseDirectiveArg(raw string, op string) bool {
	rest := trimArgWrappers(stripTrailingInlineEnd(raw))
	if rest == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(rest)
	if !unicode.Is(unicode.Han, firstRune) {
		return false
	}
	if op == "done" {
		for _, prefix := range doneProsePrefixes {
			if strings.HasPrefix(rest, prefix) {
				return true
			}
		}
		return false
	}
	// Explicit quotes always denote a real argument.
	if strings.ContainsAny(rest, `"'`) {
		return false
	}
	// Path separators denote a real path unless combined with Chinese sentence punctuation.
	if strings.ContainsAny(rest, `\/`) && !strings.ContainsAny(rest, "\uff0c\u3002\uff1b\uff01\uff1f") {
		return false
	}
	fields := strings.Fields(rest)
	if len(fields) == 1 && looksLikeFilenameWithExt(fields[0]) {
		return false
	}
	if strings.ContainsAny(rest, "\uff0c\u3002\uff1a\uff1b\uff01\uff1f") {
		return true
	}
	for _, marker := range chineseProseMarkers {
		if strings.Contains(rest, marker) {
			return true
		}
	}
	// Skill IDs are never bare Chinese words without quotes, paths, or extensions.
	if op == "skill.read" {
		return true
	}
	return false
}

// ExtractCommands parses all @@SH / @@UPLOAD / @@DOWNLOAD / @@DONE and legacy
// @@BRIDGE JSON commands from a WebLLM reply.
func ExtractCommands(reply string) ([]Command, error) {
	return extractCommands(reply, false)
}

var errIncomplete = errors.New("incomplete bridge directive")

// Streaming replies must not execute a valid prefix of an incomplete batch.
func extractCommands(reply string, strict bool) ([]Command, error) {
	lines := strings.Split(strings.ReplaceAll(reply, "\r\n", "\n"), "\n")
	var cmds []Command

	const (
		fenceNone = iota
		fenceSkip
		fenceBridgeJSON
		fenceBareWrapper
	)
	fMode := fenceNone
	var fChar byte
	fLen := 0

	for i := 0; i < len(lines); i++ {
		trimmed := trimProtocolLine(lines[i])
		if trimmed == "" {
			continue
		}

		// Outer Markdown fence state machine (when outside a @@SH block).
		if fMode != fenceNone {
			if isFenceClose(trimmed, fChar, fLen) {
				fMode = fenceNone
				fChar = 0
				fLen = 0
				continue
			}
			if fMode == fenceSkip {
				continue
			}
		} else if ch, n, info, ok := parseFenceOpen(trimmed); ok {
			fChar = ch
			fLen = n
			lang := ""
			if fields := strings.Fields(info); len(fields) > 0 {
				lang = strings.ToLower(fields[0])
			}
			switch lang {
			case "":
				first := firstNonEmptyInFence(lines, i+1, fChar, fLen)
				if isProtocolDirectiveLine(first) {
					fMode = fenceBareWrapper
				} else {
					fMode = fenceSkip
				}
			case "json", "jsonc":
				fMode = fenceBridgeJSON
			default:
				fMode = fenceSkip
			}
			continue
		}

		// Inside ```json / ```jsonc fences, only @@BRIDGE JSON directives are active.
		if fMode == fenceBridgeJSON && !isBridgeHeaderLine(trimmed) {
			continue
		}

		// Multi-line or single-line SSH-Bridge shell block: @@SH [timeout=45s] [idle=15s] ... @@END
		if isSHHeaderLine(trimmed) {
			rawRest := stripTrailingInlineEnd(strings.TrimPrefix(trimmed, "@@SH"))
			timeoutSec, idleSec, rest := parseSHHeaderOptions(rawRest)
			if key, _, ok := strings.Cut(strings.ToLower(rest), "="); ok && (key == "timeout" || key == "idle" || key == "idle_timeout") {
				return nil, errors.New("invalid @@SH timeout")
			}
			if rest != "" {
				// Avoid false-triggering when the model writes prose like the localized label
				if firstRune, _ := utf8.DecodeRuneInString(rest); unicode.Is(unicode.Han, firstRune) {
					continue
				}
				cmds = append(cmds, Command{Op: "sh", Script: rest, TimeoutSec: timeoutSec, IdleTimeoutSec: idleSec})
			} else {
				hasExplicitEnd := hasUpcomingEndMarker(lines, i+1)
				closed := false
				var scriptLines []string
				for j := i + 1; j < len(lines); j++ {
					t := trimProtocolLine(lines[j])
					if t == "@@END" {
						closed = true
						i = j
						break
					}
					if !hasExplicitEnd {
						// Only treat a bare closing fence as block end when no explicit @@END follows,
						// so heredocs/scripts containing embedded ``` markdown fences are never truncated.
						if fMode == fenceBareWrapper && isFenceClose(t, fChar, fLen) {
							closed = true
							fMode = fenceNone
							fChar = 0
							fLen = 0
							i = j
							break
						}
						if t == "```" {
							closed = true
							i = j
							break
						}
						if isSHHeaderLine(t) {
							i = j - 1
							break
						}
					}
					scriptLines = append(scriptLines, lines[j])
					if j == len(lines)-1 {
						i = j
					}
				}
				if strict && !closed {
					return nil, fmt.Errorf("%w: @@SH block", errIncomplete)
				}
				script := trimProtocolLine(strings.Join(scriptLines, "\n"))
				if script == "" {
					return nil, errors.New("empty @@SH block")
				}
				cmds = append(cmds, Command{Op: "sh", Script: script, TimeoutSec: timeoutSec, IdleTimeoutSec: idleSec})
			}
		} else if strings.HasPrefix(trimmed, "@@TOOL ") || strings.HasPrefix(trimmed, "@@TOOL\t") || strings.HasPrefix(trimmed, "@@TOOL\u00a0") {
			rawArg := stripTrailingInlineEnd(strings.TrimPrefix(trimmed, "@@TOOL"))
			if rawArg != "" {
				fields := strings.SplitN(strings.ReplaceAll(rawArg, "\t", " "), " ", 2)
				toolName := strings.TrimSpace(fields[0])
				toolArgs := ""
				if len(fields) == 2 {
					toolArgs = strings.TrimSpace(fields[1])
				}
				if toolName != "" {
					cmds = append(cmds, Command{Op: "plugin.tool", Name: toolName, Content: toolArgs})
				}
			}
		} else if strings.HasPrefix(trimmed, "@@MCP ") || strings.HasPrefix(trimmed, "@@MCP\t") || strings.HasPrefix(trimmed, "@@MCP\u00a0") {
			rawArg := stripTrailingInlineEnd(strings.TrimPrefix(trimmed, "@@MCP"))
			if rawArg != "" {
				fields := strings.SplitN(strings.ReplaceAll(rawArg, "\t", " "), " ", 2)
				target := strings.TrimSpace(fields[0])
				toolArgs := ""
				if len(fields) == 2 {
					toolArgs = strings.TrimSpace(fields[1])
				}
				if target != "" {
					cmds = append(cmds, Command{Op: "mcp.call", Name: target, Content: toolArgs})
				}
			}
		} else if strings.HasPrefix(trimmed, "@@SUBAGENT ") || strings.HasPrefix(trimmed, "@@SUBAGENT\t") || strings.HasPrefix(trimmed, "@@SUBAGENT\u00a0") {
			rawArg := stripTrailingInlineEnd(strings.TrimPrefix(trimmed, "@@SUBAGENT"))
			if strings.HasPrefix(rawArg, "{") {
				sub, err := decodeTool("subagent.spawn", []byte(rawArg))
				if err != nil {
					return nil, fmt.Errorf("invalid @@SUBAGENT JSON: %w", err)
				}
				cmds = append(cmds, sub)
			} else if rawArg != "" {
				cmds = append(cmds, Command{Op: "subagent.spawn", Role: "worker", Prompt: rawArg})
			}
		} else if strings.HasPrefix(trimmed, "@@SKILL ") || strings.HasPrefix(trimmed, "@@SKILL\t") || strings.HasPrefix(trimmed, "@@SKILL\u00a0") {
			// File transfer & skill shorthands: @@SKILL <name>, @@UPLOAD <path>, @@DOWNLOAD <dest> [name]
			rawArg := strings.TrimPrefix(trimmed, "@@SKILL")
			if !isChineseProseDirectiveArg(rawArg, "skill.read") {
				arg := parseSinglePathArg(rawArg)
				if arg != "" {
					cmds = append(cmds, Command{Op: "skill.read", Name: arg})
				}
			}
		} else if strings.HasPrefix(trimmed, "@@UPLOAD ") || strings.HasPrefix(trimmed, "@@UPLOAD\t") || strings.HasPrefix(trimmed, "@@UPLOAD\u00a0") {
			rawArg := strings.TrimPrefix(trimmed, "@@UPLOAD")
			if !isChineseProseDirectiveArg(rawArg, "upload_to_sandbox") {
				arg := parseSinglePathArg(rawArg)
				if arg != "" {
					cmds = append(cmds, Command{Op: "upload_to_sandbox", Path: arg})
				}
			}
		} else if strings.HasPrefix(trimmed, "@@DOWNLOAD ") || strings.HasPrefix(trimmed, "@@DOWNLOAD\t") || strings.HasPrefix(trimmed, "@@DOWNLOAD\u00a0") {
			rawArg := strings.TrimPrefix(trimmed, "@@DOWNLOAD")
			if !isChineseProseDirectiveArg(rawArg, "save_from_sandbox") {
				destPath, name := parseDownloadArgs(rawArg)
				if destPath != "" {
					cmds = append(cmds, Command{
						Op:        "save_from_sandbox",
						DestPath:  destPath,
						Name:      name,
						Overwrite: true,
					})
				}
			}
		} else if trimmed == "@@DONE" || strings.HasPrefix(trimmed, "@@DONE ") || strings.HasPrefix(trimmed, "@@DONE\t") || strings.HasPrefix(trimmed, "@@DONE\u00a0") {
			rawArg := strings.TrimPrefix(trimmed, "@@DONE")
			if !isChineseProseDirectiveArg(rawArg, "done") {
				summary := stripTrailingInlineEnd(rawArg)
				cmds = append(cmds, Command{Op: "done", Summary: summary})
			}
		} else if isBridgeHeaderLine(trimmed) {
			rest := stripTrailingInlineEnd(strings.TrimPrefix(trimmed, "@@BRIDGE"))
			startIdx := i
			if rest == "" {
				if i+1 < len(lines) {
					next := trimProtocolLine(lines[i+1])
					if strings.HasPrefix(next, "{") || strings.HasPrefix(next, "[") {
						rest = stripTrailingInlineEnd(next)
						startIdx = i + 1
					} else {
						return nil, fmt.Errorf("%w: missing @@BRIDGE JSON", errIncomplete)
					}
				} else {
					return nil, fmt.Errorf("%w: missing @@BRIDGE JSON", errIncomplete)
				}
			}
			if !strings.HasPrefix(rest, "{") && !strings.HasPrefix(rest, "[") {
				return nil, errors.New("invalid @@BRIDGE JSON")
			}
			rawJSON := rest
			endIdx := startIdx
			if !json.Valid([]byte(rawJSON)) {
				for j := startIdx + 1; j < len(lines); j++ {
					tj := trimProtocolLine(lines[j])
					if tj == "@@END" {
						endIdx = j
						break
					}
					if fMode != fenceNone && isFenceClose(tj, fChar, fLen) {
						break
					}
					if isProtocolDirectiveLine(tj) {
						break
					}
					linePart := lines[j]
					if strings.HasSuffix(tj, "@@END") {
						linePart = stripTrailingInlineEnd(lines[j])
					}
					rawJSON += "\n" + linePart
					endIdx = j
					if json.Valid([]byte(rawJSON)) {
						break
					}
				}
			}
			i = endIdx
			batch, err := decodeBatch([]byte(rawJSON))
			if err != nil {
				return nil, fmt.Errorf("invalid @@BRIDGE: %w", err)
			}
			cmds = append(cmds, batch...)
		} else if strings.HasPrefix(trimmed, "@@") && trimmed != "@@END" {
			return nil, fmt.Errorf("unknown or empty directive %q", truncateUTF8Bytes(strings.Fields(trimmed)[0], 40))
		} else {
			continue
		}

		if len(cmds) > MaxBatchOpsPerTurn {
			return nil, batchSizeError()
		}
	}
	if err := validateCommands(cmds); err != nil {
		return nil, err
	}
	return cmds, nil
}

const shellIndentHint = "[Bridge] Check Python indentation. To preserve leading spaces, wrap the entire @@SH through @@END block in one unlabelled code fence (three backticks on each end)."

func shellIndentFailed(r OpResult) bool {
	if r.Op != "sh" || r.OK || r.ErrorCode != "EXIT_NONZERO" {
		return false
	}
	cmd, _ := r.Data["command"].(string)
	stderr, _ := r.Data["stderr"].(string)
	return strings.Contains(cmd, "\n") && strings.Contains(stderr, "IndentationError: expected an indented block")
}

// FormatShellResults formats SSH-like shell outputs into a compact terminal transcript.
func FormatShellResults(results []OpResult, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MaxResultChars
	}
	allShell := len(results) > 0
	for _, r := range results {
		if r.Op != "sh" {
			allShell = false
			break
		}
	}
	if !allShell {
		for i, r := range results {
			if shellIndentFailed(r) {
				feedback := append([]OpResult(nil), results...)
				feedback[i].Error = strings.TrimSpace(r.Error + " " + shellIndentHint)
				return FormatResults(feedback, maxChars)
			}
		}
		return FormatResults(results, maxChars)
	}
	var b strings.Builder
	for i, r := range results {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		if r.Status == "not_started" || r.Status == "unknown" {
			fmt.Fprintf(&b, "@@RESULT [shell status=%s]\n[error] %s\n", r.Status, r.Error)
			continue
		}
		exitCode, hasExit := r.Data["exitCode"].(int)
		if !r.OK && !hasExit {
			fmt.Fprintf(&b, "@@RESULT [shell status=failed]\n[error] %s: %s\n", r.ErrorCode, r.Error)
			continue
		}
		cwd, _ := r.Data["cwd"].(string)
		elapsed, _ := r.Data["elapsedMs"].(int64)
		shellKind, _ := r.Data["shell"].(string)
		cmdText, _ := r.Data["command"].(string)
		stdout, _ := r.Data["stdout"].(string)
		stderr, _ := r.Data["stderr"].(string)
		fmt.Fprintf(&b, "@@RESULT [shell=%s exit=%d cwd=%s elapsed=%dms]\n", shellKind, exitCode, cwd, elapsed)
		if shellIndentFailed(r) {
			b.WriteString(shellIndentHint + "\n")
		}
		if cmdText != "" {
			b.WriteString("$ " + cmdText + "\n")
		}
		if stdout != "" {
			b.WriteString(stdout + "\n")
		}
		if stderr != "" {
			b.WriteString("[stderr]\n" + stderr + "\n")
		}
		if r.Error != "" && stderr == "" {
			b.WriteString("[error] " + r.Error + "\n")
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > maxChars {
		const suffix = "\n...[truncated]"
		if maxChars > len(suffix) {
			return truncateUTF8Bytes(out, maxChars-len(suffix)) + suffix
		}
		return truncateUTF8Bytes(out, maxChars)
	}
	return out
}

func shrinkAnyUTF8(v any, strCap, sliceCap int) (any, bool) {
	switch val := v.(type) {
	case string:
		if len(val) > strCap {
			if strCap <= 0 {
				return "...[truncated]", true
			}
			suffix := "\n...[truncated]"
			if strCap < 80 {
				suffix = "..."
			}
			return truncateUTF8Bytes(val, strCap) + suffix, true
		}
		return val, false
	case map[string]any:
		out := make(map[string]any, len(val)+1)
		changed := false
		for k, item := range val {
			shrunk, ch := shrinkAnyUTF8(item, strCap, sliceCap)
			out[k] = shrunk
			if ch {
				changed = true
			}
		}
		return out, changed
	case []map[string]any:
		limit := len(val)
		changed := false
		if sliceCap >= 0 && limit > sliceCap {
			limit = sliceCap
			changed = true
		}
		out := make([]map[string]any, limit)
		for i := 0; i < limit; i++ {
			m := make(map[string]any, len(val[i]))
			for k, item := range val[i] {
				shrunk, ch := shrinkAnyUTF8(item, strCap, sliceCap)
				m[k] = shrunk
				if ch {
					changed = true
				}
			}
			out[i] = m
		}
		return out, changed
	case []any:
		limit := len(val)
		changed := false
		if sliceCap >= 0 && limit > sliceCap {
			limit = sliceCap
			changed = true
		}
		out := make([]any, limit)
		for i := 0; i < limit; i++ {
			shrunk, ch := shrinkAnyUTF8(val[i], strCap, sliceCap)
			out[i] = shrunk
			if ch {
				changed = true
			}
		}
		return out, changed
	default:
		return v, false
	}
}

// Keep complete records and calculate the cursor from what will actually be sent.
// A page that cannot fit one record must be retried separately at its original cursor.
func fitPage(data map[string]any, budget int) (map[string]any, bool) {
	if ranges, ok := data["ranges"].([]map[string]any); ok {
		if len(ranges) == 0 {
			return data, true
		}
		out := maps.Clone(data)
		pages := make([]map[string]any, len(ranges))
		for i, item := range ranges {
			page, ok := fitPage(item, (budget-36)/len(ranges)-1)
			if !ok {
				return nil, false
			}
			pages[i] = page
			if page["truncated"] == true {
				out["truncated"] = true
			}
		}
		out["ranges"] = pages
		return out, true
	}
	fits := func(page map[string]any) bool {
		b, err := json.Marshal(page)
		return err == nil && len(b) <= budget
	}
	if fits(data) {
		return data, true
	}
	out := maps.Clone(data)
	out["truncated"] = true
	var n int
	var keep func(int)
	if text, ok := data["content"].(string); ok {
		start, ok := data["startLine"].(int)
		if !ok {
			return nil, false
		}
		var ends []int
		for i := range text {
			if text[i] == '\n' {
				ends = append(ends, i+1)
			}
		}
		n = len(ends)
		delete(out, "partialLine")
		delete(out, "nextOffset")
		keep = func(count int) {
			out["content"] = text[:ends[count-1]]
			out["endLine"] = start + count - 1
			out["nextLine"] = start + count
		}
		// A smaller final batch budget can split even a line that fit the initial read.
		if offset, resumable := data["offset"].(int); resumable && len(text) > 0 {
			if n > 0 {
				keep(1)
			}
			if n == 0 || !fits(out) {
				out["partialLine"], out["endLine"], out["nextLine"] = true, start, start
				setPrefix := func(size int) string {
					part := truncateUTF8Bytes(text, size)
					out["content"], out["nextOffset"] = part, offset+len(part)
					return part
				}
				limit := len(text)
				if n > 0 {
					limit = ends[0] - 1
				}
				cut := sort.Search(limit, func(i int) bool { setPrefix(i + 1); return !fits(out) })
				return out, setPrefix(cut) != ""
			}
		}
	} else if offset, ok := data["offset"].(int); ok {
		for _, key := range []string{"entries", "hits", "matches"} {
			switch items := data[key].(type) {
			case []map[string]any:
				n = len(items)
				keep = func(count int) { out[key], out["nextOffset"] = items[:count], offset+count }
			case []any:
				n = len(items)
				keep = func(count int) { out[key], out["nextOffset"] = items[:count], offset+count }
			}
		}
	}
	count := sort.Search(n, func(i int) bool { keep(i + 1); return !fits(out) })
	if count == 0 {
		return nil, false
	}
	keep(count)
	return out, true
}

func pagedResult(r OpResult) bool {
	return r.OK && (r.Op == "read" || r.Op == "read_many" || r.Op == "list" || r.Op == "search" || r.Op == "glob")
}

// FormatResults serializes one or more tool results into a single @@RESULT payload,
// progressively shrinking oversized fields with UTF-8-safe truncation and re-marshaling
// so the output is always 100% valid JSON and valid UTF-8.
func FormatResults(results []OpResult, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MaxResultChars
	}
	encode := func(items []OpResult) string {
		if len(items) == 1 {
			b, _ := json.Marshal(items[0])
			return "@@RESULT " + string(b)
		}
		b, _ := json.Marshal(items)
		return "@@RESULT " + string(b)
	}
	out := encode(results)
	if len(out) <= maxChars {
		return out
	}

	type shrinkStep struct {
		strCap   int
		sliceCap int
	}
	steps := []shrinkStep{
		{strCap: 1500, sliceCap: 60},
		{strCap: 800, sliceCap: 30},
		{strCap: 300, sliceCap: 12},
		{strCap: 120, sliceCap: 5},
		{strCap: 40, sliceCap: 2},
		{strCap: 0, sliceCap: 0},
	}
	for pass, st := range steps {
		cloned := make([]OpResult, len(results))
		for i, r := range results {
			cloned[i] = r
			if pagedResult(r) {
				// A second pass shares the remaining space between paginated tools.
				cloned[i].Data = nil
				continue
			}
			if len(r.Error) > max(st.strCap, 64) {
				cloned[i].Error = truncateUTF8Bytes(r.Error, max(st.strCap, 64)) + "..."
			}
			if len(r.Data) > 0 {
				m := make(map[string]any, len(r.Data)+1)
				anyChanged := false
				for k, v := range r.Data {
					shrunk, ch := shrinkAnyUTF8(v, st.strCap, st.sliceCap)
					m[k] = shrunk
					if ch {
						anyChanged = true
					}
				}
				if anyChanged {
					m["truncated"] = true
				}
				cloned[i].Data = m
			}
		}
		remaining := maxChars - len(encode(cloned))
		var paged []int
		for i, r := range results {
			if pagedResult(r) {
				paged = append(paged, i)
			}
		}
		missingPage := false
		for j, i := range paged {
			share := remaining/(len(paged)-j) - len(`,"data":`)
			if page, ok := fitPage(results[i].Data, share); ok {
				cloned[i].Data = page
			} else {
				missingPage = true
				cloned[i].OK = false
				cloned[i].Status = "failed"
				cloned[i].ErrorCode = "RESULT_TRUNCATED"
				cloned[i].Error = "Retry this read alone at the original cursor."
			}
			remaining = maxChars - len(encode(cloned))
		}
		out = encode(cloned)
		if len(out) <= maxChars && (!missingPage || pass == len(steps)-1 || len(paged) == len(results)) {
			return out
		}
	}

	// Compact fallback: keep only op status/error summary per result, still valid JSON.
	minimal := make([]OpResult, len(results))
	for i, r := range results {
		minimal[i] = OpResult{
			OK:        r.OK,
			Op:        r.Op,
			ErrorCode: r.ErrorCode,
			Error:     truncateUTF8Bytes(r.Error, 80),
			Data:      map[string]any{"truncated": true},
		}
		if pagedResult(r) {
			minimal[i].OK, minimal[i].ErrorCode = false, "RESULT_TRUNCATED"
		}
	}
	out = encode(minimal)
	if len(out) <= maxChars {
		return out
	}

	// Final guaranteed-valid JSON envelope when maxChars is very small.
	fallback := OpResult{
		OK:        false,
		Op:        "batch",
		ErrorCode: "RESULT_TRUNCATED",
		Data:      map[string]any{"truncated": true, "count": len(results)},
	}
	if len(results) == 1 {
		fallback.Op = results[0].Op
	}
	return encode([]OpResult{fallback})
}

// BuildPrompt prepends the concise SSH-Bridge protocol consistent with the
// default "ssh" runner mode (`@@SH ... @@END`, `@@SKILL`, `@@UPLOAD`, `@@DOWNLOAD`, `@@DONE`).
func BuildPrompt(taskText string, allowDispatch bool) string {
	task := strings.TrimSpace(taskText)
	if strings.Contains(task, "# WebNeon SSH-Bridge") || strings.Contains(task, "# WebLLM SSH-Bridge") ||
		strings.Contains(task, "## WebNeon Bridge Protocol") || strings.Contains(task, "## webLLM-local-agent Bridge Protocol") {
		return task + "\n"
	}
	var b strings.Builder
	b.WriteString("# WebNeon SSH-Bridge\n\n")
	b.WriteString("You are connected to the local host workspace via WebNeon SSH-Bridge.\n")
	b.WriteString("Emit one or more directives below, then stop and wait for `@@RESULT`:\n\n")
	b.WriteString("- Run host shell commands (bash/PowerShell, Recycle-Only delete guard active):\n")
	b.WriteString("  @@SH\n")
	b.WriteString("  <command>\n")
	b.WriteString("  @@END\n")
	b.WriteString("- Load a local skill manual: `@@SKILL <name>`\n")
	b.WriteString("- Upload a host file to your sandbox: `@@UPLOAD <path>`\n")
	b.WriteString("- Save a sandbox artifact to the host: `@@DOWNLOAD <destPath> [name]`\n")
	b.WriteString("- Finish the session: reply naturally with your final answer, or emit `@@DONE <summary>`.\n")
	if allowDispatch {
		b.WriteString("- Optional room collaboration / task dispatch: `@@BRIDGE {\"op\":\"task.dispatch\",\"target\":\"leader\",\"backend\":\"leader\",\"prompt\":\"...\"}`.\n")
	}
	b.WriteString("\n## Task\n\n")
	b.WriteString(task)
	b.WriteString("\n")
	return b.String()
}

// BuildSandboxPrompt prepends the legacy workspace-only sandbox @@BRIDGE JSON protocol
// used strictly when RunConfig.Mode == "sandbox".
func BuildSandboxPrompt(taskText string, allowDispatch bool) string {
	task := strings.TrimSpace(taskText)
	if strings.Contains(task, "## WebNeon Bridge Protocol") || strings.Contains(task, "## webLLM-local-agent Bridge Protocol") {
		return task + "\n"
	}
	return toolPrompt(task, func(d ToolDefinition) bool {
		return d.Name != "sh" && (allowDispatch || d.Name != "task.dispatch")
	})
}

// BuildSteerPrompt builds a compact follow-up prompt for an already-established
// Bridge conversation so subsequent wakes / direct-chat turns do not repeat injected manuals.
func BuildSteerPrompt(taskText string) string {
	return strings.TrimSpace(taskText) + "\n"
}
