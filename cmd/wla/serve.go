package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/server"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

func cmdServe(opts globalOpts, args []string) error {
	fs := newFlagSet("serve")
	port := fs.Int("port", protocol.DefaultHTTPPort, "HTTP listen port (default 7543)")
	extPort := fs.Int("ext-port", protocol.DefaultExtPort, "Chrome extension WS port (default 17325)")
	stateDir := fs.String("state-dir", "", "optional isolated state directory")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if *stateDir != "" {
		_ = os.Setenv("WLA_DATA_DIR", *stateDir)
		_ = os.Setenv("WLA_STATE_DIR", *stateDir)
	}

	dir, err := ipc.StateDir()
	if err != nil {
		return err
	}
	paths := state.ResolveAppPaths()
	prefs, _ := state.OpenPrefs(paths.UIPrefsPath)
	token := ipc.NewToken()

	quitCh := make(chan struct{}, 1)
	srv, err := server.New(prefs, token, server.Hooks{
		OnQuit: func() {
			select {
			case quitCh <- struct{}{}:
			default:
			}
		},
	}, server.Options{
		ListenAddr: fmt.Sprintf("127.0.0.1:%d", *port),
		DataDir:    dir,
		ExtPort:    *extPort,
	})
	if err != nil {
		return err
	}
	srv.Start()

	selfExe, _ := os.Executable()
	rt := protocol.RuntimeInfo{
		PID:         os.Getpid(),
		Addr:        srv.Addr(),
		ExtPort:     srv.ExtPort(),
		Token:       token,
		DesktopExe:  selfExe,
		StageExe:    selfExe,
		Version:     version.NormalizedVersion(),
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		LaunchState: protocol.LaunchBackground,
	}
	if err := ipc.WriteRuntime(rt); err != nil {
		slog.Warn("write runtime.json failed", "error", err)
	}
	defer func() {
		ipc.ClearRuntimeIfPID(os.Getpid())
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	printResult(opts, rt, func() {
		fmt.Printf("WebNeon daemon listening:\n  HTTP API : http://%s\n  Ext WS   : ws://127.0.0.1:%d/ws\n  Data Dir : %s\n",
			srv.Addr(), srv.ExtPort(), dir)
	})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sigCh:
	case <-quitCh:
	}
	return nil
}
