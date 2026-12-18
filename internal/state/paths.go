package state

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// AppPaths holds the canonical resolved filesystem locations for a
// WebNeon instance so every subsystem (direct chat, WebLLM DB,
// account pool, screenshots, logs) shares one consistent root and isolated
// --state-dir / WLA_STATE_DIR / WLA_DATA_DIR instances never leak into
// ~/.webllm-local-agent or ~/.webllm.
type AppPaths struct {
	ConfigDir         string `json:"configDir"`
	StateDir          string `json:"stateDir"`
	WebLLMHomeDir     string `json:"webLLMHomeDir"`
	WebLLMAgentsPath  string `json:"webLLMAgentsPath"`
	SQLiteDBFile      string `json:"sqliteDbFile,omitempty"`
	DirectDir         string `json:"directDir"`
	DirectArchivesDir string `json:"directArchivesDir"`
	WebLLMDBDir       string `json:"webLLMDbDir"`
	CompactionsDir    string `json:"compactionsDir"`
	AgentsDir         string `json:"agentsDir"`
	AccountsFile      string `json:"accountsFile"`
	UIPrefsPath       string `json:"uiPrefsPath"`
	ScreenshotsDir    string `json:"screenshotsDir"`
	StageLogFile      string `json:"stageLogFile"`
}

func defaultHomeConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "."
	}
	return filepath.Join(home, ".webllm-local-agent")
}

// ResolveConfigDir resolves the WebNeon persistent configuration
// & data directory.
//
// Priority:
//  1. WLA_DATA_DIR
//  2. WLA_STATE_DIR
//  3. ~/.webllm-local-agent
func ResolveConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("WLA_DATA_DIR")); env != "" {
		return filepath.Clean(env)
	}
	if env := strings.TrimSpace(os.Getenv("WLA_STATE_DIR")); env != "" {
		return filepath.Clean(env)
	}
	return defaultHomeConfigDir()
}

// ResolveStateDir resolves the runtime state directory using the same priority
// as ResolveConfigDir.
func ResolveStateDir() string {
	return ResolveConfigDir()
}

func sameCleanPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if absA, err := filepath.Abs(ca); err == nil {
		ca = absA
	}
	if absB, err := filepath.Abs(cb); err == nil {
		cb = absB
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// ResolveWebLLMHome resolves the standard WebLLM Home directory:
//  1. Explicit WLA_HOME (or legacy WLA_HOME) env var.
//  2. Isolated environment: if WLA_DATA_DIR or WLA_STATE_DIR is set (or an
//     explicit non-default dataDir is provided), defaults to <dataDir>/webllm
//     so isolated instances/tests never pollute the user's real ~/.webllm.
//  3. Default production location: ~/.webllm.
func ResolveWebLLMHome(dataDir string) string {
	if env := strings.TrimSpace(os.Getenv("WLA_HOME")); env != "" {
		return filepath.Clean(env)
	}
	if env := strings.TrimSpace(os.Getenv("WLA_HOME")); env != "" {
		return filepath.Clean(env)
	}
	dataDir = strings.TrimSpace(dataDir)
	envIsolated := strings.TrimSpace(os.Getenv("WLA_DATA_DIR")) != "" ||
		strings.TrimSpace(os.Getenv("WLA_STATE_DIR")) != ""
	if envIsolated {
		base := dataDir
		if base == "" {
			base = ResolveConfigDir()
		}
		return filepath.Join(filepath.Clean(base), "webllm")
	}
	defaultCfg := defaultHomeConfigDir()
	if dataDir != "" && !sameCleanPath(dataDir, defaultCfg) {
		return filepath.Join(filepath.Clean(dataDir), "webllm")
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(defaultCfg, "webllm")
	}
	return filepath.Join(home, ".webllm")
}

// WebLLMAgentsPath returns the canonical WebLLM global AGENTS.md path
// (<webLLMHome>/AGENTS.md).
func WebLLMAgentsPath(dataDir string) string {
	return filepath.Join(ResolveWebLLMHome(dataDir), WebLLMHomeAgentsFilename)
}

// WebLLMSkillsDir returns the standard WebLLM skills directory
// (<webLLMHome>/skills).
func WebLLMSkillsDir(dataDir string) string {
	return filepath.Join(ResolveWebLLMHome(dataDir), "skills")
}

// ResolveAppPaths computes all canonical paths for the current environment.
func ResolveAppPaths() AppPaths {
	cfgDir := ResolveConfigDir()
	stateDir := ResolveStateDir()
	wgHome := ResolveWebLLMHome(cfgDir)
	return AppPaths{
		ConfigDir:         cfgDir,
		StateDir:          stateDir,
		WebLLMHomeDir:     wgHome,
		WebLLMAgentsPath:  filepath.Join(wgHome, WebLLMHomeAgentsFilename),
		SQLiteDBFile:      filepath.Join(cfgDir, sqliteDBFilename),
		DirectDir:         filepath.Join(cfgDir, "direct"),
		DirectArchivesDir: filepath.Join(cfgDir, "direct-archives"),
		WebLLMDBDir:       filepath.Join(cfgDir, "webllm-db"),
		CompactionsDir:    filepath.Join(cfgDir, "compactions"),
		AgentsDir:         filepath.Join(cfgDir, "agents"),
		AccountsFile:      filepath.Join(cfgDir, webLLMAccountsFilename),
		UIPrefsPath:       filepath.Join(stateDir, "ui-prefs.json"),
		ScreenshotsDir:    filepath.Join(cfgDir, "screenshots"),
		StageLogFile:      filepath.Join(stateDir, "stage.log"),
	}
}
