package shellbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	DefaultShellTimeout = 120 * time.Second
	MaxShellOutputBytes = 24 * 1024
	MaxShellScriptBytes = 512 * 1024
)

// ShellResult captures the outcome of one SSH-like host shell invocation.
type ShellResult struct {
	Command   string `json:"command"`
	Shell     string `json:"shell"`
	CWD       string `json:"cwd"`
	ExitCode  int    `json:"exitCode"`
	Stdout    string `json:"stdout,omitempty"`
	Stderr    string `json:"stderr,omitempty"`
	ElapsedMs int64  `json:"elapsedMs"`
	Truncated bool   `json:"truncated,omitempty"`
	Blocked   bool   `json:"blocked,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ShellSession executes Linux-style commands on the host while preserving CWD
// across turns. On Windows it prefers Git Bash and falls back to pwsh/powershell.
type ShellSession struct {
	mu           sync.Mutex
	cwd          string
	shellPath    string
	shellKind    string // "git-bash" | "bash" | "sh" | "pwsh" | "powershell"
	timeout      time.Duration
	idleTimeout  time.Duration
	safeDelete   bool
	restrictRoot string
	extraPaths   []string
}

// ShellRunOptions optionally overrides per-command timeouts for a single RunWithOptions call.
type ShellRunOptions struct {
	Timeout     time.Duration
	IdleTimeout time.Duration
}

// NewShellSession creates a host shell session rooted at initialCWD.
func NewShellSession(initialCWD string) (*ShellSession, error) {
	cwd := strings.TrimSpace(initialCWD)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil || cwd == "" {
			cwd, _ = os.UserHomeDir()
		}
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("INVALID_CWD: %q is not an existing directory", cwd)
	}
	shPath, shKind, err := DetectHostShell()
	if err != nil {
		return nil, err
	}
	return &ShellSession{
		cwd:        cwd,
		shellPath:  shPath,
		shellKind:  shKind,
		timeout:    DefaultShellTimeout,
		safeDelete: true,
		extraPaths: discoverToolBinDirs(),
	}, nil
}

// CWD returns the current persisted working directory.
func (s *ShellSession) CWD() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

// SetCWD updates the working directory if dir exists.
func (s *ShellSession) SetCWD(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return errors.New("directory is required")
	}
	if !filepath.IsAbs(dir) {
		s.mu.Lock()
		base := s.cwd
		s.mu.Unlock()
		dir = filepath.Join(base, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("directory does not exist: %s", abs)
	}
	s.mu.Lock()
	s.cwd = abs
	s.mu.Unlock()
	return nil
}

// Kind returns the detected host shell family (e.g. "git-bash", "pwsh").
func (s *ShellSession) Kind() string {
	return s.shellKind
}

// Each turn supplies a complete policy, even when reusing a persistent CWD.
func (s *ShellSession) configureTurn(step, idle time.Duration, restrict bool, root string) {
	if step <= 0 {
		step = DefaultShellTimeout
	}
	if !restrict {
		root = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timeout, s.idleTimeout, s.restrictRoot = step, max(0, idle), root
	if restrict && !isPathWithinRoot(s.cwd, root) {
		s.cwd = root
	}
}

// SetTimeout overrides the per-command timeout.
func (s *ShellSession) SetTimeout(d time.Duration) {
	if d > 0 {
		s.mu.Lock()
		s.timeout = d
		s.mu.Unlock()
	}
}

// SetIdleTimeout configures the silent/no-output early termination watchdog (0 disables).
func (s *ShellSession) SetIdleTimeout(d time.Duration) {
	if d >= 0 {
		s.mu.Lock()
		s.idleTimeout = d
		s.mu.Unlock()
	}
}

// SetSafeDelete toggles the recycle-bin delete guardrail.
func (s *ShellSession) SetSafeDelete(enabled bool) {
	s.mu.Lock()
	s.safeDelete = enabled
	s.mu.Unlock()
}

// SetRestrictRoot locks shell execution to stay within root (blocks CWD escape, external paths, and home-dir leaks).
func (s *ShellSession) SetRestrictRoot(root string) {
	cleaned := strings.TrimSpace(root)
	if cleaned != "" {
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = filepath.Clean(abs)
		}
	}
	s.mu.Lock()
	s.restrictRoot = cleaned
	s.mu.Unlock()
}

// DetectHostShell finds the best POSIX-compatible shell on the host.
// On Windows: Git Bash first (real Linux CLI ergonomics), falling back to pwsh / powershell.
func DetectHostShell() (path string, kind string, err error) {
	if override := strings.TrimSpace(os.Getenv("WLA_BRIDGE_SHELL")); override != "" {
		if info, statErr := os.Stat(override); statErr == nil && info.Mode().IsRegular() {
			low := strings.ToLower(filepath.Base(override))
			switch {
			case strings.Contains(low, "bash"):
				return override, "git-bash", nil
			case strings.Contains(low, "pwsh"):
				return override, "pwsh", nil
			case strings.Contains(low, "powershell"):
				return override, "powershell", nil
			default:
				return override, "sh", nil
			}
		}
	}
	if runtime.GOOS == "windows" {
		home, _ := os.UserHomeDir()
		var candidates []string
		for _, key := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
			if dir := os.Getenv(key); filepath.IsAbs(dir) {
				candidates = append(candidates, filepath.Join(dir, `Git\bin\bash.exe`), filepath.Join(dir, `Git\usr\bin\bash.exe`))
			}
		}
		if home != "" {
			candidates = append(candidates,
				filepath.Join(home, `scoop\apps\git\current\bin\bash.exe`),
				filepath.Join(home, `scoop\shims\bash.exe`),
				filepath.Join(home, `AppData\Local\Programs\Git\bin\bash.exe`),
			)
		}
		for _, c := range candidates {
			if info, statErr := os.Stat(c); statErr == nil && !info.IsDir() {
				return c, "git-bash", nil
			}
		}
		if p, lookErr := exec.LookPath("bash.exe"); lookErr == nil {
			// Avoid System32\bash.exe (WSL launcher) when looking for host Git Bash.
			if !strings.Contains(strings.ToLower(p), `\system32\`) {
				return p, "git-bash", nil
			}
		}
		if p, lookErr := exec.LookPath("pwsh.exe"); lookErr == nil {
			return p, "pwsh", nil
		}
		if p, lookErr := exec.LookPath("powershell.exe"); lookErr == nil {
			return p, "powershell", nil
		}
		return "", "", errors.New("SHELL_UNAVAILABLE: neither Git Bash nor PowerShell was found on host")
	}
	if p, lookErr := exec.LookPath("bash"); lookErr == nil {
		return p, "bash", nil
	}
	if p, lookErr := exec.LookPath("sh"); lookErr == nil {
		return p, "sh", nil
	}
	return "", "", errors.New("SHELL_UNAVAILABLE: no bash/sh found on host")
}

func discoverToolBinDirs() []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			key := strings.ToLower(d)
			if !seen[key] {
				seen[key] = true
				dirs = append(dirs, d)
			}
		}
	}
	if exe, err := os.Executable(); err == nil {
		add(filepath.Dir(exe))
	}
	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		add(filepath.Join(localApp, "WebNeon", "bin"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "bin"))
	}
	return dirs
}

// checkDestructiveCommand enforces the full opencode-recycle-only policy
// (rm/rmdir/del/Remove-Item/Clear-RecycleBin, inline interpreters, encoded PowerShell,
// find -delete, and runtime delete APIs). Intentionally does not hint at workarounds.
func checkDestructiveCommand(script string) string {
	if hit := FindBlockedDelete(script); hit != nil {
		return FormatBlockedDeleteError(hit)
	}
	return ""
}

const pwdMarkerPrefix = "__WLA_PWD_MARKER__:"

// Run executes script inside the host shell, captures stdout/stderr/exit code,
// and updates the session's persisted CWD.
func (s *ShellSession) Run(ctx context.Context, script string) ShellResult {
	return s.RunWithOptions(ctx, script, ShellRunOptions{})
}

// RunWithOptions executes script with optional per-command Timeout / IdleTimeout overrides.
func (s *ShellSession) RunWithOptions(ctx context.Context, script string, opts ShellRunOptions) ShellResult {
	s.mu.Lock()
	cwd := s.cwd
	shPath := s.shellPath
	shKind := s.shellKind
	timeout := s.timeout
	idleTimeout := s.idleTimeout
	safeDelete := s.safeDelete
	restrictRoot := s.restrictRoot
	extraPaths := append([]string(nil), s.extraPaths...)
	s.mu.Unlock()
	if opts.Timeout > 0 {
		timeout = opts.Timeout
	}
	if opts.IdleTimeout > 0 {
		idleTimeout = opts.IdleTimeout
	}

	// Self-heal if the persisted CWD was deleted or moved between commands.
	if info, statErr := os.Stat(cwd); statErr != nil || !info.IsDir() {
		healed := nearestExistingDir(cwd)
		if healed != "" {
			cwd = healed
			s.mu.Lock()
			s.cwd = healed
			s.mu.Unlock()
		}
	}

	trimmed := strings.TrimSpace(script)
	res := ShellResult{
		Command: trimmed,
		Shell:   shKind,
		CWD:     cwd,
	}
	if trimmed == "" {
		res.ExitCode = 1
		res.Error = "empty shell command"
		return res
	}
	if len(trimmed) > MaxShellScriptBytes {
		res.ExitCode = 1
		res.Error = fmt.Sprintf("PAYLOAD_TOO_LARGE (actual=%d, max=%d): shell script exceeds maximum allowed size; split or use @@BRIDGE write_file", len(trimmed), MaxShellScriptBytes)
		res.Stderr = res.Error
		return res
	}
	if safeDelete {
		if reason := checkDestructiveCommand(trimmed); reason != "" {
			res.ExitCode = 126
			res.Blocked = true
			res.Error = reason
			res.Stderr = reason
			return res
		}
	}
	if restrictRoot != "" {
		if reason := checkRestrictedRootEscape(trimmed, cwd, restrictRoot); reason != "" {
			res.ExitCode = 126
			res.Blocked = true
			res.Error = reason
			res.Stderr = reason
			return res
		}
	}
	execScript := trimmed
	if shKind == "git-bash" && runtime.GOOS == "windows" {
		execScript = normalizeUnquotedWindowsPathsForBash(trimmed)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runCtx.Err(); err != nil {
		res.ExitCode, res.Error = 130, err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			res.ExitCode = 124
		}
		return res
	}

	// Persist final CWD via a dedicated temp file so large stdout (>28KiB) never drops `cd` state.
	pwdFile, pwdErr := os.CreateTemp("", "wla-pwd-*")
	pwdPath := ""
	if pwdErr == nil {
		pwdPath = pwdFile.Name()
		_ = pwdFile.Close()
		defer os.Remove(pwdPath)
	}

	// Execute via a temporary script file to bypass Windows CreateProcessW / MSYS2
	// command-line length (~6-32 KB) limits when writing large scripts or heredocs.
	var cmd *exec.Cmd
	switch shKind {
	case "git-bash", "bash", "sh":
		wrapped := buildPOSIXWrappedScript(execScript, shKind == "git-bash")
		if sf, sfErr := os.CreateTemp("", "wla-sh-*.sh"); sfErr == nil {
			sfPath := sf.Name()
			_, wErr := sf.WriteString(wrapped)
			_ = sf.Close()
			defer os.Remove(sfPath)
			if wErr == nil {
				argPath := sfPath
				if shKind == "git-bash" {
					argPath = filepath.ToSlash(sfPath)
				}
				cmd = exec.CommandContext(runCtx, shPath, argPath)
			}
		}
		if cmd == nil {
			cmd = exec.CommandContext(runCtx, shPath, "-c", wrapped)
		}
	case "pwsh", "powershell":
		wrapped := buildPSWrappedScript(trimmed)
		if sf, sfErr := os.CreateTemp("", "wla-sh-*.ps1"); sfErr == nil {
			sfPath := sf.Name()
			// Prepend UTF-8 BOM so Windows PowerShell 5.1 reads non-ASCII characters accurately.
			_, wErr := sf.WriteString("\ufeff" + wrapped)
			_ = sf.Close()
			defer os.Remove(sfPath)
			if wErr == nil {
				cmd = exec.CommandContext(runCtx, shPath, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", sfPath)
			}
		}
		if cmd == nil {
			cmd = exec.CommandContext(runCtx, shPath, "-NoProfile", "-NonInteractive", "-Command", wrapped)
		}
	default:
		res.ExitCode = 1
		res.Error = "unsupported shell kind: " + shKind
		return res
	}

	cmd.Dir = cwd
	cmd.WaitDelay = 3 * time.Second
	env := mergePathEnv(os.Environ(), extraPaths)
	envOverrides := map[string]string{
		"PYTHONUTF8":       "1",
		"PYTHONIOENCODING": "utf-8",
		"LANG":             "C.UTF-8",
		"LC_ALL":           "C.UTF-8",
	}
	if restrictRoot != "" {
		envOverrides["HOME"] = restrictRoot
		envOverrides["USERPROFILE"] = restrictRoot
	}
	env = setEnvDefaults(env, envOverrides)
	if pwdPath != "" {
		env = append(env, "__WLA_PWD_FILE="+pwdPath)
	}
	cmd.Env = env

	var lastOutputAt atomic.Int64
	start := time.Now()
	var stdoutBuf, stderrBuf limitedBuffer
	stdoutBuf.limit = MaxShellOutputBytes + 4096
	stderrBuf.limit = MaxShellOutputBytes + 4096
	stdoutBuf.onWrite = &lastOutputAt
	stderrBuf.onWrite = &lastOutputAt
	stdoutBuf.start, stderrBuf.start = start, start
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	var idleTimedOut atomic.Bool
	var stopWatchdog chan struct{}
	if idleTimeout > 0 {
		stopWatchdog = make(chan struct{})
		go func() {
			poll := 500 * time.Millisecond
			if idleTimeout < 2*time.Second {
				poll = 100 * time.Millisecond
			}
			t := time.NewTicker(poll)
			defer t.Stop()
			for {
				select {
				case <-stopWatchdog:
					return
				case <-runCtx.Done():
					return
				case now := <-t.C:
					last := start.Add(time.Duration(lastOutputAt.Load()))
					if now.Sub(last) >= idleTimeout {
						idleTimedOut.Store(true)
						cancel()
						return
					}
				}
			}
		}()
	}

	err := runShellCmd(runCtx, cmd)
	if stopWatchdog != nil {
		close(stopWatchdog)
	}
	res.ElapsedMs = time.Since(start).Milliseconds()

	rawOut := stdoutBuf.String()
	cleanOut, newCWD := extractMarkerCWD(rawOut)
	if pwdPath != "" {
		if b, rErr := os.ReadFile(pwdPath); rErr == nil {
			if p := strings.TrimSpace(string(b)); p != "" {
				if runtime.GOOS == "windows" && len(p) >= 2 && p[1] == ':' {
					p = filepath.FromSlash(p)
				}
				newCWD = p
			}
		}
	}
	if runCtx.Err() != nil {
		newCWD = ""
	}
	if newCWD != "" {
		if restrictRoot != "" && !isPathWithinRoot(newCWD, restrictRoot) {
			newCWD = ""
		}
	}
	if newCWD != "" {
		if info, statErr := os.Stat(newCWD); statErr == nil && info.IsDir() {
			s.mu.Lock()
			s.cwd = newCWD
			s.mu.Unlock()
			res.CWD = newCWD
		}
	}

	if len(cleanOut) > MaxShellOutputBytes {
		cleanOut = truncateUTF8Bytes(cleanOut, MaxShellOutputBytes) + "\n...[stdout truncated]"
		res.Truncated = true
	}
	errOut := stderrBuf.String()
	if len(errOut) > MaxShellOutputBytes {
		errOut = truncateUTF8Bytes(errOut, MaxShellOutputBytes) + "\n...[stderr truncated]"
		res.Truncated = true
	}
	if stdoutBuf.truncated || stderrBuf.truncated {
		res.Truncated = true
	}

	res.Stdout = strings.TrimRight(cleanOut, "\r\n")
	res.Stderr = strings.TrimRight(errOut, "\r\n")

	if err != nil || runCtx.Err() != nil {
		if idleTimedOut.Load() {
			res.ExitCode = 124
			res.Error = fmt.Sprintf("command killed after %s of silent/no output (adjust with --idle-timeout or @@SH idle=Ns)", idleTimeout)
		} else if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.ExitCode = 124
			if ctx.Err() != nil {
				res.Error = "task deadline exceeded"
			} else {
				res.Error = fmt.Sprintf("command timed out after %s (adjust with --step-timeout or @@SH timeout=Ns)", timeout)
			}
		} else if errors.Is(runCtx.Err(), context.Canceled) {
			res.ExitCode = 130
			res.Error = "command aborted"
		} else {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				res.ExitCode = exitErr.ExitCode()
			} else {
				res.ExitCode = 1
				res.Error = err.Error()
			}
		}
	}
	return res
}

func buildPOSIXWrappedScript(userScript string, isGitBash bool) string {
	var b strings.Builder
	b.WriteString("export PYTHONUTF8=1 PYTHONIOENCODING=utf-8 LANG=C.UTF-8 LC_ALL=C.UTF-8\n")
	// Provide a built-in `trash` helper passing paths safely via env var (zero quote injection).
	if isGitBash {
		b.WriteString(`trash() {
  local rc=0
  for p in "$@"; do
    local wp
    wp="$(cygpath -w "$p" 2>/dev/null || printf '%s' "$p")"
    __WLA_TRASH_PATH="$wp" powershell.exe -NoProfile -NonInteractive -Command 'Add-Type -AssemblyName Microsoft.VisualBasic; $p=$env:__WLA_TRASH_PATH; if (Test-Path -LiteralPath $p -PathType Container) { [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($p,"OnlyErrorDialogs","SendToRecycleBin") } elseif (Test-Path -LiteralPath $p) { [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($p,"OnlyErrorDialogs","SendToRecycleBin") } else { Write-Error ("Not found: " + $p); exit 1 }' || rc=1
  done
  return $rc
}
`)
	}
	if isGitBash {
		b.WriteString(`__wla_save_pwd() {
  __aconf_ec=$?
  if [ -n "$__WLA_PWD_FILE" ]; then
    { pwd -W 2>/dev/null || pwd; } > "$__WLA_PWD_FILE" 2>/dev/null || true
  else
    printf '\n` + pwdMarkerPrefix + `%s\n' "$(pwd -W 2>/dev/null || pwd)"
  fi
  exit $__aconf_ec
}
trap '__wla_save_pwd' EXIT
`)
	} else {
		b.WriteString(`__wla_save_pwd() {
  __aconf_ec=$?
  if [ -n "$__WLA_PWD_FILE" ]; then
    pwd > "$__WLA_PWD_FILE" 2>/dev/null || true
  else
    printf '\n` + pwdMarkerPrefix + `%s\n' "$(pwd)"
  fi
  exit $__aconf_ec
}
trap '__wla_save_pwd' EXIT
`)
	}
	b.WriteString(userScript)
	b.WriteString("\n")
	return b.String()
}

func buildPSWrappedScript(userScript string) string {
	return `$utf8NoBom = [System.Text.UTF8Encoding]::new($false)
try { [Console]::InputEncoding = $utf8NoBom; [Console]::OutputEncoding = $utf8NoBom } catch {}
$OutputEncoding = $utf8NoBom
$env:PYTHONUTF8 = '1'
$env:PYTHONIOENCODING = 'utf-8'
function trash {
  param([Parameter(ValueFromRemainingArguments=$true)][string[]]$Paths)
  Add-Type -AssemblyName Microsoft.VisualBasic
  foreach ($p in $Paths) {
    $full = (Resolve-Path -LiteralPath $p -ErrorAction Stop).Path
    if (Test-Path -LiteralPath $full -PathType Container) {
      [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($full,'OnlyErrorDialogs','SendToRecycleBin')
    } else {
      [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($full,'OnlyErrorDialogs','SendToRecycleBin')
    }
  }
}
$global:LASTEXITCODE = 0
$__ec = 0
try {
` + userScript + `
$__ec = if ($LASTEXITCODE -ne $null -and $LASTEXITCODE -ne 0) { $LASTEXITCODE } elseif (-not $?) { 1 } else { 0 }
} finally {
  if ($env:__WLA_PWD_FILE) { [System.IO.File]::WriteAllText($env:__WLA_PWD_FILE, (Get-Location).Path) } else { Write-Output ("` + pwdMarkerPrefix + `" + (Get-Location).Path) }
}
exit $__ec
`
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func extractMarkerCWD(raw string) (cleaned string, cwd string) {
	idx := strings.LastIndex(raw, pwdMarkerPrefix)
	if idx < 0 {
		return raw, ""
	}
	before := raw[:idx]
	after := raw[idx+len(pwdMarkerPrefix):]
	lineEnd := strings.IndexAny(after, "\r\n")
	if lineEnd >= 0 {
		cwd = strings.TrimSpace(after[:lineEnd])
		rest := strings.TrimPrefix(after[lineEnd:], "\r\n")
		rest = strings.TrimPrefix(rest, "\n")
		cleaned = strings.TrimRight(before, "\r\n")
		if rest != "" {
			if cleaned != "" {
				cleaned += "\n" + rest
			} else {
				cleaned = rest
			}
		}
	} else {
		cwd = strings.TrimSpace(after)
		cleaned = strings.TrimRight(before, "\r\n")
	}
	// Normalize Git Bash forward-slash Windows drive paths (e.g. C:/Users/... -> C:\Users\...)
	if runtime.GOOS == "windows" && len(cwd) >= 2 && cwd[1] == ':' {
		cwd = filepath.FromSlash(cwd)
	}
	return cleaned, cwd
}

func mergePathEnv(base []string, extraDirs []string) []string {
	if len(extraDirs) == 0 {
		return base
	}
	sep := string(os.PathListSeparator)
	prefix := strings.Join(extraDirs, sep)
	out := make([]string, 0, len(base)+1)
	found := false
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 && strings.EqualFold(kv[:eq], "PATH") {
			out = append(out, kv[:eq+1]+prefix+sep+kv[eq+1:])
			found = true
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH="+prefix)
	}
	return out
}

func setEnvDefaults(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 {
			kUpper := strings.ToUpper(kv[:eq])
			if val, ok := overrides[kUpper]; ok {
				out = append(out, kUpper+"="+val)
				seen[kUpper] = true
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
	onWrite   *atomic.Int64
	start     time.Time
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.onWrite != nil && len(p) > 0 {
		b.onWrite.Store(int64(time.Since(b.start)))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func nearestExistingDir(dir string) string {
	cur := filepath.Clean(strings.TrimSpace(dir))
	for cur != "" && cur != "." {
		if info, err := os.Stat(cur); err == nil && info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		if info, statErr := os.Stat(wd); statErr == nil && info.IsDir() {
			return wd
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if info, statErr := os.Stat(home); statErr == nil && info.IsDir() {
			return home
		}
	}
	return os.TempDir()
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var (
	heredocOpenRe     = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)
	winDrivePathTokRe = regexp.MustCompile(`(?i)(?:^|[\s=:(;|&<>,"'])([a-z]:[/\\][^\s"'` + "`" + `;&|<>()]+)`)
	msysDriveTokRe    = regexp.MustCompile(`(?:^|[\s=:(;|&<>,"'])(/[a-zA-Z]/[^\s"'` + "`" + `;&|<>()]+)`)
	uncPathTokRe      = regexp.MustCompile(`(?:^|[\s=:(;|&<>,"'])(\\\\[^\s"'` + "`" + `;&|<>()]+)`)
	homeEscapeRe      = regexp.MustCompile(`(?i)(\$home\b|\$\{home\}|%userprofile%|\$userprofile\b|%appdata%|%localappdata%|(?:^|[\s=:(;|&<>])~(?:/|\\|$|\s)|(?:^|[\s=:(;|&<>])/(?:etc|proc|var)/)`)
	dotDotPathRe      = regexp.MustCompile(`(?:^|[\s=:(;|&<>,"'])([^\s"'` + "`" + `;&|<>()]*\.\.(?:[/\\][^\s"'` + "`" + `;&|<>()]*)?)`)
)

// normalizeUnquotedWindowsPathsForBash converts unquoted Windows drive paths like E:\foo\bar\python.exe
// into Git Bash-safe forward-slash paths (E:/foo/bar/python.exe) while strictly preserving single-quoted
// strings, double-quoted strings, and heredoc bodies untouched.
func normalizeUnquotedWindowsPathsForBash(script string) string {
	lines := strings.Split(script, "\n")
	heredocEnd := ""
	for i, line := range lines {
		if heredocEnd != "" {
			if strings.TrimSpace(line) == heredocEnd {
				heredocEnd = ""
			}
			continue
		}
		lines[i] = normalizeLineUnquotedWinPaths(line)
		if m := heredocOpenRe.FindStringSubmatch(line); len(m) == 2 {
			heredocEnd = m[1]
		}
	}
	return strings.Join(lines, "\n")
}

func normalizeLineUnquotedWinPaths(line string) string {
	if !strings.Contains(line, `:\`) {
		return line
	}
	var out strings.Builder
	out.Grow(len(line))
	inSingle := false
	inDouble := false
	n := len(line)
	for i := 0; i < n; i++ {
		ch := line[i]
		if inSingle {
			out.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < n {
				i++
				out.WriteByte(line[i])
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			out.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = true
			out.WriteByte(ch)
			continue
		}
		if i+2 < n && isASCIIAlpha(ch) && line[i+1] == ':' && line[i+2] == '\\' {
			prevOK := i == 0 || strings.ContainsRune(" \t\r=:(;|&<>", rune(line[i-1]))
			if prevOK {
				j := i
				for j < n {
					c := line[j]
					if c == ' ' || c == '\t' || c == '\r' || c == ';' || c == '|' || c == '&' || c == ')' || c == '>' || c == '<' || c == '\'' || c == '"' {
						break
					}
					if c == '\\' {
						// Keep trailing line-continuation backslash at end of line.
						if j == n-1 || (j == n-2 && line[n-1] == '\r') {
							out.WriteByte('\\')
						} else {
							out.WriteByte('/')
						}
					} else {
						out.WriteByte(c)
					}
					j++
				}
				i = j - 1
				continue
			}
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isPathWithinRoot(candidate, root string) bool {
	cAbs, err1 := filepath.Abs(strings.TrimSpace(candidate))
	rAbs, err2 := filepath.Abs(strings.TrimSpace(root))
	if err1 != nil || err2 != nil {
		return false
	}
	cClean := filepath.Clean(cAbs)
	rClean := filepath.Clean(rAbs)
	if runtime.GOOS == "windows" {
		cLow := strings.ToLower(cClean)
		rLow := strings.ToLower(rClean)
		if cLow == rLow {
			return true
		}
		return strings.HasPrefix(cLow, rLow+string(os.PathSeparator))
	}
	if cClean == rClean {
		return true
	}
	return strings.HasPrefix(cClean, rClean+string(os.PathSeparator))
}

func isAllowedSystemBinaryPath(p string) bool {
	low := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	if !strings.HasSuffix(low, ".exe") && !strings.HasSuffix(low, ".cmd") && !strings.HasSuffix(low, ".bat") {
		return false
	}
	allowedPrefixes := []string{
		"c:/program files/",
		"c:/program files (x86)/",
		"c:/windows/system32/",
		"c:/go/bin/",
	}
	for _, pref := range allowedPrefixes {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	if strings.Contains(low, "/appdata/local/programs/python/") || strings.Contains(low, "/appdata/local/webneon/bin/") {
		return true
	}
	return false
}

// checkRestrictedRootEscape enforces workspace root containment when --restrict-root is enabled.
func checkRestrictedRootEscape(script, cwd, root string) string {
	if m := homeEscapeRe.FindString(script); m != "" {
		return fmt.Sprintf("RESTRICT_ROOT_DENIED: external/home path reference %q is blocked under --restrict-root (%s)", strings.TrimSpace(m), root)
	}
	if m := uncPathTokRe.FindStringSubmatch(script); len(m) == 2 {
		return fmt.Sprintf("RESTRICT_ROOT_DENIED: UNC path %q is blocked under --restrict-root (%s)", m[1], root)
	}
	for _, m := range winDrivePathTokRe.FindAllStringSubmatch(script, -1) {
		if len(m) < 2 {
			continue
		}
		cand := strings.TrimRight(m[1], ".,;:")
		if isPathWithinRoot(cand, root) || isAllowedSystemBinaryPath(cand) {
			continue
		}
		return fmt.Sprintf("RESTRICT_ROOT_DENIED: path %q escapes restricted root %q", cand, root)
	}
	for _, m := range msysDriveTokRe.FindAllStringSubmatch(script, -1) {
		if len(m) < 2 {
			continue
		}
		raw := strings.TrimRight(m[1], ".,;:")
		if len(raw) >= 3 {
			drive := strings.ToUpper(raw[1:2])
			winCand := drive + ":" + filepath.FromSlash(raw[2:])
			if isPathWithinRoot(winCand, root) || isAllowedSystemBinaryPath(winCand) {
				continue
			}
			return fmt.Sprintf("RESTRICT_ROOT_DENIED: path %q escapes restricted root %q", raw, root)
		}
	}
	for _, m := range dotDotPathRe.FindAllStringSubmatch(script, -1) {
		if len(m) < 2 {
			continue
		}
		rel := strings.TrimRight(m[1], ".,;:")
		if strings.HasPrefix(rel, "http://") || strings.HasPrefix(rel, "https://") {
			continue
		}
		joined := filepath.Join(cwd, filepath.FromSlash(rel))
		if !isPathWithinRoot(joined, root) {
			return fmt.Sprintf("RESTRICT_ROOT_DENIED: parent traversal %q escapes restricted root %q", rel, root)
		}
	}
	return ""
}
