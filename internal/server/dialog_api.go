package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"webllm-local-agent/internal/state"
)

var (
	resolveExtensionDirFunc = resolveRealExtensionDir
	openDirInExplorerFunc   = openDirInExplorer
	dialogPickInFlight      atomic.Bool
)

func openDirInExplorer(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer.exe", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	return cmd.Start()
}

// handleOpenExtensionDir opens the server-resolved bundled Chrome extension
// directory in the OS file explorer. Client-supplied paths are intentionally
// ignored so arbitrary directories can never be opened.
func (s *Server) handleOpenExtensionDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	extDir := strings.TrimSpace(resolveExtensionDirFunc())
	if extDir == "" {
		writeErr(w, http.StatusNotFound, "EXTENSION_DIR_NOT_FOUND", "extension directory not found")
		return
	}
	info, err := os.Stat(extDir)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusNotFound, "EXTENSION_DIR_NOT_FOUND", fmt.Sprintf("extension directory does not exist: %s", extDir))
		return
	}
	manifestInfo, err := os.Stat(filepath.Join(extDir, "manifest.json"))
	if err != nil || manifestInfo.IsDir() {
		writeErr(w, http.StatusNotFound, "EXTENSION_DIR_NOT_FOUND", fmt.Sprintf("manifest.json missing in %s", extDir))
		return
	}
	if err := openDirInExplorerFunc(extDir); err != nil {
		writeErr(w, http.StatusInternalServerError, "OPEN_DIR_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"ok":  true,
		"dir": extDir,
	})
}

// handleOpenManagedDir opens a whitelisted server-managed directory (skills, rules, state, extension,
// or a registered projectId) in the OS file explorer without accepting arbitrary client paths.
func (s *Server) handleOpenManagedDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	var req struct {
		Target    string `json:"target"` // "skills" | "rules" | "state" | "extension" | "project"
		ProjectID string `json:"projectId,omitempty"`
	}
	if !decodeJSONBody(w, r, &req, 32<<10) {
		return
	}
	dataDir := s.resolveActiveDataDir()
	var dir string
	switch strings.ToLower(strings.TrimSpace(req.Target)) {
	case "host-skill":
		_, dir = hostPackagePaths()
	case "skills":
		dir = state.WebLLMSkillsDir(dataDir)
		_ = os.MkdirAll(dir, 0o755)
	case "rules":
		dir = filepath.Dir(state.WebLLMAgentsPath(dataDir))
		_ = os.MkdirAll(dir, 0o755)
	case "state":
		dir = dataDir
		_ = os.MkdirAll(dir, 0o755)
	case "extension":
		dir = strings.TrimSpace(resolveExtensionDirFunc())
	case "project":
		if s.projects != nil && strings.TrimSpace(req.ProjectID) != "" {
			if proj, ok := s.projects.Find(strings.TrimSpace(req.ProjectID)); ok {
				dir = proj.Path
			}
		}
	default:
		writeErr(w, http.StatusBadRequest, "INVALID_TARGET", `target must be "host-skill", "skills", "rules", "state", "extension", or "project"`)
		return
	}
	if strings.TrimSpace(dir) == "" {
		writeErr(w, http.StatusNotFound, "DIR_NOT_FOUND", "target directory not found")
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusNotFound, "DIR_NOT_FOUND", fmt.Sprintf("directory does not exist: %s", dir))
		return
	}
	if err := openDirInExplorerFunc(dir); err != nil {
		writeErr(w, http.StatusInternalServerError, "OPEN_DIR_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"ok":  true,
		"dir": dir,
	})
}

type dialogPickRequest struct {
	Mode  string `json:"mode,omitempty"` // file | dir
	Title string `json:"title,omitempty"`
}

// sanitizeDialogTitle removes control characters, quotes, and script meta-characters
// and caps length so the title is safe for Windows Forms dialogs.
func sanitizeDialogTitle(raw, fallback string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		switch r {
		case '`', '$', ';', '|', '&', '<', '>', '"', '\'':
			continue
		}
		b.WriteRune(r)
		count++
		if count >= 120 {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return fallback
	}
	return out
}

// handleDialogPick opens the native Windows file/folder picker on behalf of the
// stage. It runs in a short-lived PowerShell process so the HTTP server never
// links any extra GUI dependency; a cancelled dialog returns an empty path.
func (s *Server) handleDialogPick(w http.ResponseWriter, r *http.Request) {
	var req dialogPickRequest
	if !readPost(w, r, &req, 1<<16) {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "file"
	}
	var body string
	var title string
	switch mode {
	case "file":
		title = sanitizeDialogTitle(req.Title, "Select a file to open")
		body = `
Add-Type -AssemblyName System.Windows.Forms | Out-Null
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$d = New-Object System.Windows.Forms.OpenFileDialog
$d.Title = $env:WLA_DIALOG_TITLE
$d.Filter = 'All Files (*.*)|*.*'
$d.CheckFileExists = $true
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.FileName) }
`
	case "dir":
		title = sanitizeDialogTitle(req.Title, "Select a project directory")
		body = `
Add-Type -AssemblyName System.Windows.Forms | Out-Null
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$d = New-Object System.Windows.Forms.FolderBrowserDialog
$d.Description = $env:WLA_DIALOG_TITLE
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }
`
	default:
		writeErr(w, http.StatusBadRequest, "INVALID_MODE", "mode must be file or dir")
		return
	}

	// Single-flight guard prevents concurrent callers from spawning a storm of OS dialogs.
	if !dialogPickInFlight.CompareAndSwap(false, true) {
		writeErr(w, http.StatusConflict, "DIALOG_IN_PROGRESS", "a file/folder picker dialog is already open")
		return
	}
	defer dialogPickInFlight.Store(false)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", body)
	cmd.Env = append(os.Environ(), "WLA_DIALOG_TITLE="+title)
	hideConsoleWindow(cmd)
	out, err := cmd.Output()
	path := strings.TrimSpace(string(out))
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && path == "" {
			writeOK(w, map[string]any{"path": "", "canceled": true, "mode": mode})
			return
		}
		writeErr(w, http.StatusInternalServerError, "DIALOG_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"path":     path,
		"canceled": path == "",
		"mode":     mode,
	})
}
