package shellbridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDetectGitBashUnderCustomProgramFiles(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows shell discovery")
	}
	dir := filepath.Join(t.TempDir(), "Custom Programs")
	want := filepath.Join(dir, "Git", "bin", "bash.exe")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WLA_BRIDGE_SHELL", "")
	t.Setenv("ProgramFiles", dir)
	if got, kind, err := DetectHostShell(); err != nil || got != want || kind != "git-bash" {
		t.Fatalf("shell: %q %q %v", got, kind, err)
	}
}

func TestShellSessionPersistsCWDAndExecutesLinuxCommands(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "alpha")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "hello.txt"), []byte("hello-ssh-bridge\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sh, err := NewShellSession(root)
	if err != nil {
		t.Fatalf("NewShellSession: %v", err)
	}

	res1 := sh.Run(context.Background(), "cd alpha && ls")
	if res1.ExitCode != 0 {
		t.Fatalf("turn 1 failed: exit=%d err=%q stderr=%q", res1.ExitCode, res1.Error, res1.Stderr)
	}
	if !strings.Contains(res1.Stdout, "hello.txt") {
		t.Fatalf("expected hello.txt in stdout, got %q", res1.Stdout)
	}
	if !strings.EqualFold(filepath.Clean(sh.CWD()), filepath.Clean(sub)) {
		t.Fatalf("expected persisted CWD %q, got %q", sub, sh.CWD())
	}

	// Second turn should already be inside alpha/
	res2 := sh.Run(context.Background(), "cat hello.txt")
	if res2.ExitCode != 0 || !strings.Contains(res2.Stdout, "hello-ssh-bridge") {
		t.Fatalf("turn 2 failed: exit=%d stdout=%q stderr=%q", res2.ExitCode, res2.Stdout, res2.Stderr)
	}
}

func TestShellSessionSafeDeleteGuard(t *testing.T) {
	sh, err := NewShellSession(t.TempDir())
	if err != nil {
		t.Fatalf("NewShellSession: %v", err)
	}
	res := sh.Run(context.Background(), "rm -rf foo.txt")
	if !res.Blocked || res.ExitCode == 0 {
		t.Fatalf("expected rm -rf to be blocked, got %+v", res)
	}
	if !strings.Contains(res.Error, "trash") {
		t.Fatalf("expected trash guidance in error, got %q", res.Error)
	}
}

func TestExtractCommandsSupportsSSHBlocksAndShorthands(t *testing.T) {
	reply := strings.Join([]string{
		"Let me inspect the repo first:",
		"@@SH",
		"pwd",
		"ls -la",
		"@@END",
		"@@SH git status -s",
		"@@UPLOAD README.md",
		"@@DOWNLOAD out/result.txt report.txt",
		"@@DONE all checked",
	}, "\n")

	cmds, err := ExtractCommands(reply)
	if err != nil {
		t.Fatalf("ExtractCommands: %v", err)
	}
	if len(cmds) != 5 {
		t.Fatalf("expected 5 commands, got %d: %+v", len(cmds), cmds)
	}
	if cmds[0].Op != "sh" || !strings.Contains(cmds[0].Script, "ls -la") {
		t.Fatalf("unexpected cmd[0]: %+v", cmds[0])
	}
	if cmds[1].Op != "sh" || cmds[1].Script != "git status -s" {
		t.Fatalf("unexpected cmd[1]: %+v", cmds[1])
	}
	if cmds[2].Op != "upload_to_sandbox" || cmds[2].Path != "README.md" {
		t.Fatalf("unexpected cmd[2]: %+v", cmds[2])
	}
	if cmds[3].Op != "save_from_sandbox" || cmds[3].DestPath != "out/result.txt" || cmds[3].Name != "report.txt" {
		t.Fatalf("unexpected cmd[3]: %+v", cmds[3])
	}
	if cmds[4].Op != "done" || cmds[4].Summary != "all checked" {
		t.Fatalf("unexpected cmd[4]: %+v", cmds[4])
	}
}

func TestShellSessionStderrTruncationTrapCWDAndTimeoutCleanup(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub_exit")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	sh, err := NewShellSession(root)
	if err != nil {
		t.Fatalf("NewShellSession: %v", err)
	}

	// 1. POSIX EXIT trap persists CWD even when `set -e` fails or script calls `exit 7`.
	if sh.Kind() == "git-bash" || sh.Kind() == "bash" || sh.Kind() == "sh" {
		resSetE := sh.Run(context.Background(), "set -e\ncd sub_exit\nfalse")
		if resSetE.ExitCode == 0 {
			t.Fatalf("expected non-zero exit under set -e, got %+v", resSetE)
		}
		if !strings.EqualFold(filepath.Clean(sh.CWD()), filepath.Clean(sub)) {
			t.Fatalf("expected CWD %q persisted after set -e failure, got %q", sub, sh.CWD())
		}

		resExit := sh.Run(context.Background(), "cd ..\nexit 7")
		if resExit.ExitCode != 7 {
			t.Fatalf("expected exit code 7, got %d", resExit.ExitCode)
		}
		if !strings.EqualFold(filepath.Clean(sh.CWD()), filepath.Clean(root)) {
			t.Fatalf("expected CWD %q persisted after explicit exit 7, got %q", root, sh.CWD())
		}

		// 2. stderr exceeding MaxShellOutputBytes must truncate safely with marker.
		resErr := sh.Run(context.Background(), "awk 'BEGIN { for (i=0; i<4000; i++) printf \"\u9519\u8bef\u65e5\u5fd7%04d\\n\", i }' >&2")
		if !resErr.Truncated {
			t.Fatalf("expected Truncated=true for large stderr, got %+v", resErr)
		}
		if !strings.Contains(resErr.Stderr, "[stderr truncated]") {
			t.Fatalf("expected [stderr truncated] marker, got tail=%q", resErr.Stderr[max(0, len(resErr.Stderr)-80):])
		}
		if !utf8.ValidString(resErr.Stderr) {
			t.Fatalf("truncated stderr is not valid UTF-8")
		}

		// 3. Timeout kills process tree promptly with ExitCode 124.
		sh.SetTimeout(600 * time.Millisecond)
		start := time.Now()
		resTO := sh.Run(context.Background(), "sleep 30 & wait")
		elapsed := time.Since(start)
		if resTO.ExitCode != 124 {
			t.Fatalf("expected timeout ExitCode 124, got %d err=%q", resTO.ExitCode, resTO.Error)
		}
		if elapsed > 15*time.Second {
			t.Fatalf("process tree kill took too long: %s", elapsed)
		}
	}
}

func TestPowerShellWrappedScriptPersistsCWDOnExitAndThrow(t *testing.T) {
	wrapped := buildPSWrappedScript("Set-Location sub\nexit 7")
	if !strings.Contains(wrapped, "try {") || !strings.Contains(wrapped, "} finally {") {
		t.Fatalf("buildPSWrappedScript missing try/finally wrapper:\n%s", wrapped)
	}
	if runtime.GOOS != "windows" {
		return
	}
	pwshPath, err := exec.LookPath("pwsh.exe")
	kind := "pwsh"
	if err != nil {
		pwshPath, err = exec.LookPath("powershell.exe")
		kind = "powershell"
		if err != nil {
			t.Skip("no pwsh/powershell available")
		}
	}

	root := t.TempDir()
	sub := filepath.Join(root, "ps_sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	sh := &ShellSession{
		cwd:        root,
		shellPath:  pwshPath,
		shellKind:  kind,
		timeout:    DefaultShellTimeout,
		safeDelete: true,
	}

	// 1. Mid-script `exit 7` must still persist CWD via finally block and preserve exit code 7.
	resExit := sh.Run(context.Background(), "Set-Location ps_sub; exit 7")
	if resExit.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %d stderr=%q err=%q", resExit.ExitCode, resExit.Stderr, resExit.Error)
	}
	if !strings.EqualFold(filepath.Clean(sh.CWD()), filepath.Clean(sub)) {
		t.Fatalf("expected CWD %q persisted after ps exit 7, got %q", sub, sh.CWD())
	}

	// 2. Terminating error `throw` must still persist CWD via finally block and exit non-zero.
	resThrow := sh.Run(context.Background(), "Set-Location ..; throw 'boom'")
	if resThrow.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on throw, got %+v", resThrow)
	}
	if !strings.EqualFold(filepath.Clean(sh.CWD()), filepath.Clean(root)) {
		t.Fatalf("expected CWD %q persisted after ps throw, got %q", root, sh.CWD())
	}
}

func TestShellUTF8AndIdleTimeoutWatchdogAndHeaderParsing(t *testing.T) {
	// 1. @@SH header timeout= / idle= parsing (both multiline and inline, preserving normal inline cmds).
	cmds, err := ExtractCommands("@@SH timeout=45s idle=15s\necho hi\n@@END\n@@SH ls -la")
	if err != nil {
		t.Fatalf("ExtractCommands: %v", err)
	}
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands, got %d: %+v", len(cmds), cmds)
	}
	if cmds[0].TimeoutSec != 45 || cmds[0].IdleTimeoutSec != 15 || cmds[0].Script != "echo hi" {
		t.Fatalf("unexpected parsed @@SH options: %+v", cmds[0])
	}
	if cmds[1].TimeoutSec != 0 || cmds[1].IdleTimeoutSec != 0 || cmds[1].Script != "ls -la" {
		t.Fatalf("unexpected plain inline @@SH: %+v", cmds[1])
	}

	sh, err := NewShellSession(t.TempDir())
	if err != nil {
		t.Fatalf("NewShellSession: %v", err)
	}

	// 2. UTF-8 env + Chinese characters round-trip without mojibake.
	resUTF8 := sh.Run(context.Background(), "printf '%s|%s|%s\\n' \"$PYTHONUTF8\" \"$PYTHONIOENCODING\" \"\u4e2d\u6587\u8def\u5f84_\u94a2\u7434\u6d4b\u8bd5.wav\"")
	if resUTF8.ExitCode != 0 {
		t.Fatalf("UTF-8 check failed: exit=%d err=%q stderr=%q", resUTF8.ExitCode, resUTF8.Error, resUTF8.Stderr)
	}
	if !strings.Contains(resUTF8.Stdout, "1|utf-8|\u4e2d\u6587\u8def\u5f84_\u94a2\u7434\u6d4b\u8bd5.wav") {
		t.Fatalf("expected clean UTF-8 output with PYTHONUTF8=1, got %q", resUTF8.Stdout)
	}

	// 3. Silent/no-output watchdog kills stuck silent command early with ExitCode 124.
	start := time.Now()
	resIdle := sh.RunWithOptions(context.Background(), "sleep 20", ShellRunOptions{
		Timeout:     15 * time.Second,
		IdleTimeout: 600 * time.Millisecond,
	})
	if resIdle.ExitCode != 124 || !strings.Contains(strings.ToLower(resIdle.Error), "silent/no output") {
		t.Fatalf("expected idle timeout exit=124 with silent/no output message, got exit=%d err=%q", resIdle.ExitCode, resIdle.Error)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("idle watchdog took too long to terminate: %s", elapsed)
	}
}

func TestGitBashWindowsPathNormalizerAndRestrictRootAndAudioWavTranscode(t *testing.T) {
	// 1. Unquoted Windows drive paths normalize to forward slashes, while quotes & heredocs stay untouched.
	in := "E:\\TOOLS\\venv\\python.exe C:\\Users\\demo\\run.py 'E:\\keep\\raw'\npython - <<'EOF'\nprint(\"C:\\\\keep\\\\in\\\\heredoc\")\nEOF"
	got := normalizeUnquotedWindowsPathsForBash(in)
	if !strings.Contains(got, "E:/TOOLS/venv/python.exe C:/Users/demo/run.py 'E:\\keep\\raw'") {
		t.Fatalf("unexpected normalized bash line: %q", got)
	}
	if !strings.Contains(got, `print("C:\\keep\\in\\heredoc")`) {
		t.Fatalf("heredoc body must remain untouched, got: %q", got)
	}

	// 2. --restrict-root blocks external drive paths, .. escapes, and $HOME leaks, while allowing paths inside root.
	root := t.TempDir()
	if reason := checkRestrictedRootEscape("cat "+filepath.Join(root, "a.txt"), root, root); reason != "" {
		t.Fatalf("expected path inside root allowed, got %q", reason)
	}
	if reason := checkRestrictedRootEscape("cat E:/secret/answer.txt", root, root); !strings.Contains(reason, "RESTRICT_ROOT_DENIED") {
		t.Fatalf("expected external drive path blocked, got %q", reason)
	}
	if reason := checkRestrictedRootEscape("cat ../../etc/passwd", root, root); !strings.Contains(reason, "RESTRICT_ROOT_DENIED") {
		t.Fatalf("expected .. escape blocked, got %q", reason)
	}
	if reason := checkRestrictedRootEscape("ls $HOME", root, root); !strings.Contains(reason, "RESTRICT_ROOT_DENIED") {
		t.Fatalf("expected $HOME escape blocked, got %q", reason)
	}

	// 3. --transcode-audio mp3 now includes .wav in addition to .flac/.ogg/.m4a.
	if !IsTranscodableAudioExt(".wav", "mp3") || !IsTranscodableAudioExt(".flac", "mp3") {
		t.Fatalf("expected .wav and .flac transcodable under mp3 mode")
	}
	if IsTranscodableAudioExt(".mp3", "mp3") {
		t.Fatalf(".mp3 should not be redundantly re-encoded under mp3 mode")
	}
}
