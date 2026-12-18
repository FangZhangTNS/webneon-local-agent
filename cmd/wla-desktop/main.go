//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/server"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
	"webllm-local-agent/internal/win32"
)

func singleInstanceMutexName(stateDir string) string {
	cleaned := strings.ToLower(filepath.Clean(strings.TrimSpace(stateDir)))
	if cleaned == "" || cleaned == "." {
		cleaned = "default"
	}
	sum := sha256.Sum256([]byte(cleaned))
	return "Local\\WebLLMLocalAgentDesktopSingleInstance_" + hex.EncodeToString(sum[:8])
}

func acquireSingleInstanceMutex(stateDir string) (windows.Handle, bool, error) {
	namePtr, err := windows.UTF16PtrFromString(singleInstanceMutexName(stateDir))
	if err != nil {
		return 0, false, err
	}
	h, err := windows.CreateMutex(nil, false, namePtr)
	if h == 0 {
		return 0, false, err
	}
	if err == windows.ERROR_ALREADY_EXISTS {
		_ = windows.CloseHandle(h)
		return 0, false, nil
	}
	return h, true, nil
}

func resolveTitleBarDark(theme string) bool {
	switch strings.ToLower(strings.TrimSpace(theme)) {
	case "light":
		return false
	case "system":
		return systemPrefersDark()
	default:
		return true
	}
}

func systemPrefersDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return true
	}
	defer k.Close()
	val, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return true
	}
	return val == 0
}

func main() {
	os.Exit(run())
}

func run() int {
	launchFlag := flag.String("launch-state", string(protocol.LaunchNormal), "normal | minimized | background")
	modeFlag := flag.String("mode", string(protocol.ModeWindowed), "windowed | borderless | bordered")
	stateDirFlag := flag.String("state-dir", "", "optional isolated state directory")
	dataDirFlag := flag.String("data-dir", "", "optional data directory alias for --state-dir")
	portFlag := flag.Int("port", 0, "optional HTTP listen port (default 7543)")
	extPortFlag := flag.Int("ext-port", 0, "optional Chrome extension WS port (default 17325)")
	widthFlag := flag.Int("width", 1320, "initial window width")
	heightFlag := flag.Int("height", 820, "initial window height")
	titleFlag := flag.String("title", version.Name+" "+version.Release(), "window title")
	debugFlag := flag.Bool("debug", false, "enable WebView2 DevTools")
	flag.Parse()

	explicitDir := strings.TrimSpace(*dataDirFlag)
	if explicitDir == "" {
		explicitDir = strings.TrimSpace(*stateDirFlag)
	}
	if explicitDir != "" {
		_ = os.Setenv("WLA_DATA_DIR", explicitDir)
		_ = os.Setenv("WLA_STATE_DIR", explicitDir)
	}

	launchState, err := protocol.ParseLaunchState(*launchFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	initialMode, err := protocol.ParseWindowMode(*modeFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	stateDir, err := ipc.StateDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "state dir:", err)
		return 1
	}

	// Single-instance guard: if already running in this state directory, optionally activate it and exit cleanly.
	instMutex, acquired, mutexErr := acquireSingleInstanceMutex(stateDir)
	if mutexErr == nil && !acquired {
		if launchState == protocol.LaunchNormal {
			if cli, ok := ipc.TryConnectRunning(); ok {
				_ = cli.DoJSON("POST", "/api/window/mode", protocol.ModeRequest{
					Mode:     initialMode,
					Activate: true,
				}, nil)
			}
		}
		return 0
	}
	if instMutex != 0 {
		defer windows.CloseHandle(instMutex)
	}

	paths := state.ResolveAppPaths()
	if rotLog, logErr := server.NewRotatingFileWriter(paths.StageLogFile, server.DefaultStageLogMaxBytes, server.DefaultStageLogMaxBackups); logErr == nil {
		defer rotLog.Close()
		slog.SetDefault(slog.New(slog.NewTextHandler(rotLog, &slog.HandlerOptions{Level: slog.LevelInfo})))
	}
	slog.Info("wla-desktop starting",
		"pid", os.Getpid(),
		"version", version.NormalizedVersion(),
		"commit", version.NormalizedCommit(),
		"launchState", launchState,
		"mode", initialMode,
		"stateDir", stateDir,
	)

	wvDir, err := ipc.WebViewDataDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "webview data dir:", err)
		return 1
	}
	prefs, err := state.OpenPrefs(paths.UIPrefsPath)
	if err != nil {
		slog.Warn("open prefs failed, using defaults", "error", err)
		prefs = nil
	}

	token := ipc.NewToken()
	var win *win32.StageWindow
	var winMu sync.RWMutex
	getWin := func() *win32.StageWindow {
		winMu.RLock()
		defer winMu.RUnlock()
		return win
	}

	listenAddr := ""
	if *portFlag > 0 {
		listenAddr = fmt.Sprintf("127.0.0.1:%d", *portFlag)
	}

	hooks := server.Hooks{
		OnSetMode: func(mode protocol.WindowMode, activate bool) error {
			if w := getWin(); w != nil {
				w.SetModeAsync(mode, activate)
			}
			return nil
		},
		OnSetTopmost: func(enabled bool) error {
			if w := getWin(); w != nil {
				w.SetAlwaysOnTopAsync(enabled)
			}
			return nil
		},
		OnSetTheme: func(theme string) {
			if w := getWin(); w != nil {
				w.SetDarkTitleBar(resolveTitleBarDark(theme))
			}
		},
		OnNotify: func() {
			if w := getWin(); w != nil {
				w.NotifyTaskbarAsync()
			}
		},
		OnCapture: func(clip *server.CaptureClip, fullPage bool) ([]byte, error) {
			w := getWin()
			if w == nil {
				return nil, fmt.Errorf("window not initialized")
			}
			var winClip *win32.CaptureClip
			if clip != nil {
				winClip = &win32.CaptureClip{X: clip.X, Y: clip.Y, Width: clip.Width, Height: clip.Height}
			}
			return w.CapturePNG(winClip, fullPage)
		},
		OnWindowStatus: func() (uintptr, bool, bool, bool) {
			if w := getWin(); w != nil {
				return w.WindowStatus()
			}
			return 0, false, false, false
		},
		OnQuit: func() {
			if w := getWin(); w != nil {
				w.QuitAsync()
			}
		},
	}

	srv, err := server.New(prefs, token, hooks, server.Options{
		ListenAddr: listenAddr,
		DataDir:    stateDir,
		ExtPort:    *extPortFlag,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "start server:", err)
		return 1
	}
	srv.Start()
	defer func() {
		ipc.ClearRuntimeIfPID(os.Getpid())
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	selfExe, _ := os.Executable()
	rtInfo := protocol.RuntimeInfo{
		PID:         os.Getpid(),
		Addr:        srv.Addr(),
		ExtPort:     srv.ExtPort(),
		Token:       token,
		DesktopExe:  selfExe,
		StageExe:    selfExe,
		Version:     version.NormalizedVersion(),
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		LaunchState: launchState,
	}

	var initDark = true
	var initTopmost = false
	if prefs != nil {
		p := prefs.Get()
		initDark = resolveTitleBarDark(p.Theme)
		initTopmost = p.AlwaysOnTop
	}

	w := win32.NewStageWindow(win32.StageWindowConfig{
		Language:    func() string { return prefs.Get().Language },
		Title:       *titleFlag,
		URL:         srv.StageURL(),
		DataPath:    wvDir,
		Width:       int32(*widthFlag),
		Height:      int32(*heightFlag),
		InitialMode: initialMode,
		LaunchState: launchState,
		Debug:       *debugFlag,
		OnReady: func() {
			if sw := getWin(); sw != nil {
				if initTopmost {
					sw.SetAlwaysOnTopAsync(true)
				}
				sw.SetDarkTitleBar(initDark)
			}
			if err := ipc.WriteRuntime(rtInfo); err != nil {
				slog.Error("write runtime.json failed", "error", err)
			}
		},
	})
	winMu.Lock()
	win = w
	winMu.Unlock()

	// Write runtime.json immediately too so headless callers don't wait for slow WebView2 init.
	_ = ipc.WriteRuntime(rtInfo)

	if err := w.Run(); err != nil {
		slog.Error("wla-desktop exited with error", "error", err)
		return 1
	}
	return 0
}
