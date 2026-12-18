package approval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const PolicyFilename = "security-policy.json"

type PolicyMode string

const (
	ModeAuto     PolicyMode = "auto"      // Keep non-blocking default; recycle-only & path guards remain active
	ModeAsk      PolicyMode = "ask"       // Prompt user for medium/high risk ops (allow_once / allow_session / deny)
	ModeReadOnly PolicyMode = "read-only" // Allow low-risk read-only ops; block mutations and shell writes
)

type RiskLevel string

const (
	RiskLow    RiskLevel = "low"
	RiskMedium RiskLevel = "medium"
	RiskHigh   RiskLevel = "high"
)

// SecurityPolicy controls tool & shell authorization behavior.
type SecurityPolicy struct {
	Mode               PolicyMode `json:"mode"`
	ApprovalTimeoutSec int        `json:"approvalTimeoutSec"`
	AllowShellPrefixes []string   `json:"allowShellPrefixes,omitempty"`
	DenyPatterns       []string   `json:"denyPatterns,omitempty"`
}

func DefaultPolicy() SecurityPolicy {
	return SecurityPolicy{
		Mode:               ModeAuto,
		ApprovalTimeoutSec: 180,
	}
}

func NormalizeMode(raw string) (PolicyMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ModeAuto, nil
	case "ask", "prompt", "interactive":
		return ModeAsk, nil
	case "read-only", "readonly", "ro":
		return ModeReadOnly, nil
	default:
		return "", fmt.Errorf("INVALID_SECURITY_MODE: %q (expected auto, ask, or read-only)", raw)
	}
}

// PolicyStore persists SecurityPolicy to <dataDir>/security-policy.json.
type PolicyStore struct {
	mu     sync.RWMutex
	path   string
	policy SecurityPolicy
}

func OpenPolicyStore(dataDir string) *PolicyStore {
	ps := &PolicyStore{
		path:   filepath.Join(dataDir, PolicyFilename),
		policy: DefaultPolicy(),
	}
	ps.load()
	return ps
}

func (s *PolicyStore) load() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var p SecurityPolicy
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	if m, err := NormalizeMode(string(p.Mode)); err == nil {
		p.Mode = m
	} else {
		p.Mode = ModeAuto
	}
	if p.ApprovalTimeoutSec <= 0 || p.ApprovalTimeoutSec > 600 {
		p.ApprovalTimeoutSec = 180
	}
	s.policy = p
}

func (s *PolicyStore) Get() SecurityPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.policy
	cp.AllowShellPrefixes = append([]string(nil), s.policy.AllowShellPrefixes...)
	cp.DenyPatterns = append([]string(nil), s.policy.DenyPatterns...)
	return cp
}

func (s *PolicyStore) Update(next SecurityPolicy) (SecurityPolicy, error) {
	m, err := NormalizeMode(string(next.Mode))
	if err != nil {
		return SecurityPolicy{}, err
	}
	next.Mode = m
	if next.ApprovalTimeoutSec <= 0 {
		next.ApprovalTimeoutSec = 180
	}
	if next.ApprovalTimeoutSec > 600 {
		next.ApprovalTimeoutSec = 600
	}
	next.AllowShellPrefixes = trimNonEmptyList(next.AllowShellPrefixes)
	next.DenyPatterns = trimNonEmptyList(next.DenyPatterns)

	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(s.path) != "" {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
			return SecurityPolicy{}, err
		}
		raw, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			return SecurityPolicy{}, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(s.path), ".security-policy-*.tmp")
		if err != nil {
			return SecurityPolicy{}, err
		}
		tmpName := tmp.Name()
		ok := false
		defer func() {
			if !ok {
				_ = os.Remove(tmpName)
			}
		}()
		if _, err := tmp.Write(append(raw, '\n')); err != nil {
			_ = tmp.Close()
			return SecurityPolicy{}, err
		}
		if err := tmp.Close(); err != nil {
			return SecurityPolicy{}, err
		}
		if err := os.Rename(tmpName, s.path); err != nil {
			return SecurityPolicy{}, err
		}
		ok = true
	}
	s.policy = next
	return next, nil
}

func trimNonEmptyList(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

var (
	highRiskShellPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(curl|wget|irm|invoke-webrequest|iwr)\b[^|\n]*\|\s*(sh|bash|zsh|pwsh|powershell|iex|invoke-expression)\b`),
		regexp.MustCompile(`(?i)\b(sudo|runas|su\s+-|schtasks|sc\s+(create|config|delete)|reg\s+(add|delete)|netsh|bcdedit|diskpart|format\s+[a-z]:)\b`),
		regexp.MustCompile(`(?i)\b(git\s+push\s+.*--force|git\s+reset\s+--hard|git\s+clean\s+-[a-z]*f)\b`),
		regexp.MustCompile(`(?i)\b(npm\s+publish|twine\s+upload|gh\s+repo\s+delete|docker\s+system\s+prune)\b`),
		regexp.MustCompile(`(?i)(>|>>)\s*(/etc/|/usr/|c:\\windows\\|~/.ssh/)`),
	}
	shellWriteTokens = []string{"tee ", "sed -i", "perl -i", "chmod ", "chown ", "mv ", "cp ", "mkdir ", "touch ", "git commit", "git push", "git checkout", "git merge", "git rebase", "npm install", "pip install", "go install"}
	safeRedirectRe   = regexp.MustCompile(`(?i)(?:[12&]?>\s*/dev/null|2>&1|1>&2)`)
	fileRedirectRe   = regexp.MustCompile(`(^|[\s\w])>>?\s*[^\s&]`)
	pythonMutateRe   = regexp.MustCompile(`(?i)(\bopen\s*\([^)]*['"][^'"]*[wax+][^'"]*['"]|\.write(?:_text|_bytes|lines)?\s*\(|\bos\.(?:remove|unlink|rename|replace|mkdir|makedirs|rmdir|system|popen|chmod|chown|putenv)\b|\bshutil\.|\bsubprocess\.|\.(?:unlink|rmdir|rename|replace|touch|mkdir)\s*\(|\bctypes\b|\bexec\s*\(|\beval\s*\(|\b__import__\s*\(|\b(?:insert\s+into|update\s+\w+\s+set|delete\s+from|drop\s+table)\b)`)
	readOnlyCommands = map[string]bool{
		"ls": true, "dir": true, "pwd": true, "echo": true, "printf": true, "cat": true, "head": true, "tail": true,
		"nl": true, "wc": true, "which": true, "where": true, "whoami": true, "uname": true, "env": true, "printenv": true,
		"rg": true, "grep": true, "egrep": true, "fgrep": true, "find": true, "fd": true, "tree": true, "stat": true, "file": true,
		"sort": true, "uniq": true, "cut": true, "tr": true, "diff": true, "basename": true, "dirname": true, "realpath": true, "readlink": true,
		"du": true, "df": true, "md5sum": true, "sha256sum": true, "jq": true, "cd": true, "column": true, "true": true, "test": true, "[": true,
		"get-childitem": true, "get-content": true, "get-location": true, "select-string": true,
	}
	readOnlyGitSubcmds = map[string]bool{
		"status": true, "diff": true, "log": true, "show": true, "branch": true, "rev-parse": true, "ls-files": true, "blame": true, "grep": true, "describe": true,
	}
)

// isSafeReadOnlyPythonInline inspects python -c / python - <<'EOF' snippets and returns true
// only when no file-writing, deletion, process-spawning, or dynamic-exec calls appear.
func isSafeReadOnlyPythonInline(stmt string) bool {
	trimmed := strings.TrimSpace(stmt)
	low := strings.ToLower(trimmed)
	if !strings.HasPrefix(low, "python ") && !strings.HasPrefix(low, "python3 ") && !strings.HasPrefix(low, "python.exe ") {
		return false
	}
	if !strings.Contains(low, " -c ") && !strings.Contains(low, " - <<") && !strings.Contains(low, " -<<") {
		return false
	}
	if pythonMutateRe.MatchString(trimmed) {
		return false
	}
	return true
}

// splitShellStatements splits a script on unquoted newlines, `;`, `&&`, and `||`
// while preserving heredocs and quoted strings intact.
func splitShellStatements(s string) ([]string, bool) {
	var stmts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if ch == '`' {
			return nil, false
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			return nil, false
		}
		if ch == '\'' {
			inSingle = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '\n' || ch == ';' {
			if part := strings.TrimSpace(cur.String()); part != "" && !strings.HasPrefix(part, "#") {
				stmts = append(stmts, part)
			}
			cur.Reset()
			continue
		}
		if (ch == '&' && i+1 < len(s) && s[i+1] == '&') || (ch == '|' && i+1 < len(s) && s[i+1] == '|') {
			if part := strings.TrimSpace(cur.String()); part != "" && !strings.HasPrefix(part, "#") {
				stmts = append(stmts, part)
			}
			cur.Reset()
			i++
			continue
		}
		cur.WriteByte(ch)
	}
	if part := strings.TrimSpace(cur.String()); part != "" && !strings.HasPrefix(part, "#") {
		stmts = append(stmts, part)
	}
	return stmts, true
}

func splitUnquotedPipe(stmt string) []string {
	var segs []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(stmt); i++ {
		ch := stmt[i]
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(stmt) {
				i++
				cur.WriteByte(stmt[i])
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '|' {
			segs = append(segs, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	segs = append(segs, strings.TrimSpace(cur.String()))
	return segs
}

func stripQuotedLiterals(s string) string {
	var out strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			out.WriteByte(' ')
			continue
		}
		if ch == '"' {
			inDouble = true
			out.WriteByte(' ')
			continue
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func isReadOnlyShellStatement(stmt string) bool {
	if isSafeReadOnlyPythonInline(stmt) {
		return true
	}
	unquoted := stripQuotedLiterals(stmt)
	unquotedNoSafeRedir := safeRedirectRe.ReplaceAllString(unquoted, " ")
	if fileRedirectRe.MatchString(unquotedNoSafeRedir) {
		return false
	}
	lowUnquoted := strings.ToLower(unquotedNoSafeRedir)
	for _, tok := range shellWriteTokens {
		if strings.Contains(lowUnquoted, tok) {
			return false
		}
	}
	segments := splitUnquotedPipe(stmt)
	if len(segments) == 0 {
		return false
	}
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		if isSafeReadOnlyPythonInline(seg) {
			continue
		}
		cleanSeg := safeRedirectRe.ReplaceAllString(seg, " ")
		fields := strings.Fields(strings.TrimSpace(cleanSeg))
		if len(fields) == 0 {
			continue
		}
		// Skip leading VAR=val env assignments.
		idx := 0
		for idx < len(fields) && strings.Contains(fields[idx], "=") && !strings.HasPrefix(fields[idx], "-") {
			idx++
		}
		if idx >= len(fields) {
			continue
		}
		cmd := strings.ToLower(filepath.Base(fields[idx]))
		args := fields[idx+1:]
		if cmd == "find" {
			for _, arg := range args {
				switch strings.ToLower(arg) {
				case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fls", "-fprint", "-fprint0", "-fprintf":
					return false
				}
			}
			continue
		}
		if cmd == "sed" {
			for _, arg := range args {
				al := strings.ToLower(arg)
				if al == "-i" || strings.HasPrefix(al, "-i") || strings.HasPrefix(al, "--in-place") {
					return false
				}
			}
			continue
		}
		if cmd == "awk" {
			lowSeg := strings.ToLower(seg)
			if strings.Contains(lowSeg, "system(") {
				return false
			}
			continue
		}
		if readOnlyCommands[cmd] {
			continue
		}
		if cmd == "git" && len(args) >= 1 && readOnlyGitSubcmds[strings.ToLower(args[0])] {
			continue
		}
		if (cmd == "go" || cmd == "node" || cmd == "python" || cmd == "python3" || cmd == "python.exe") &&
			len(args) >= 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-v") {
			continue
		}
		return false
	}
	return true
}

// ClassifyShell estimates risk level for a shell script.
func ClassifyShell(script string) (RiskLevel, string) {
	s := strings.TrimSpace(script)
	if s == "" {
		return RiskLow, "empty command"
	}
	for _, re := range highRiskShellPatterns {
		if re.MatchString(s) {
			return RiskHigh, "matches high-risk shell pattern"
		}
	}
	// Handle standalone read-only python heredoc scripts (`python - <<'EOF'\n...\nEOF`).
	if isSafeReadOnlyPythonInline(s) {
		return RiskLow, "read-only python inspection script"
	}
	stmts, ok := splitShellStatements(s)
	if !ok || len(stmts) == 0 {
		return RiskMedium, "multi-step or command-substitution shell command"
	}
	for _, stmt := range stmts {
		if !isReadOnlyShellStatement(stmt) {
			low := strings.ToLower(stripQuotedLiterals(stmt))
			noSafe := safeRedirectRe.ReplaceAllString(low, " ")
			if fileRedirectRe.MatchString(noSafe) {
				return RiskMedium, "shell command writes to file"
			}
			for _, tok := range shellWriteTokens {
				if strings.Contains(noSafe, tok) {
					return RiskMedium, "shell command modifies state or installs dependencies"
				}
			}
			if len(stmts) > 1 {
				return RiskMedium, "multi-step or compound shell command"
			}
			return RiskMedium, "host shell execution"
		}
	}
	return RiskLow, "read-only inspection command"
}

// ClassifyOp classifies any agent tool or bridge operation.
func ClassifyOp(op, detail string, readOnlyHint bool) (RiskLevel, string) {
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "read", "read_file", "list", "list_files", "stat", "search", "search_files", "skill.read", "read_skill", "room.context":
		return RiskLow, "read-only workspace/context lookup"
	case "sh", "shell":
		return ClassifyShell(detail)
	case "write", "write_file", "append", "edit", "edit_file", "move", "recycle", "recycle_file", "save_from_sandbox":
		return RiskMedium, "workspace file mutation"
	case "upload_to_sandbox":
		return RiskMedium, "uploads local file to browser sandbox"
	case "plugin.tool", "run_tool":
		if readOnlyHint {
			return RiskLow, "read-only plugin tool"
		}
		return RiskHigh, "external plugin tool execution"
	case "mcp.call", "mcp_call":
		if readOnlyHint {
			return RiskLow, "read-only MCP tool"
		}
		return RiskHigh, "external MCP tool invocation"
	case "subagent.spawn", "spawn_subagent":
		if readOnlyHint {
			return RiskLow, "read-only subagent delegation"
		}
		return RiskMedium, "subagent delegation with write access"
	case "task.dispatch":
		return RiskMedium, "cross-agent task dispatch"
	default:
		if readOnlyHint {
			return RiskLow, "read-only operation"
		}
		return RiskMedium, "agent tool execution"
	}
}
