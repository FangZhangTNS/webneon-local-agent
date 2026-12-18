//go:build windows && wla_setup

package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"

	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

//go:embed payload.zip
var payloadFS embed.FS

func main() {
	defaultDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "WebNeon")
	installDir := flag.String("dir", defaultDir, "installation directory")
	silent := flag.Bool("silent", false, "run without interactive pause")
	noPath := flag.Bool("no-path", false, "do not update user PATH")
	launch := flag.Bool("launch", false, "launch wla-desktop.exe after install")
	flag.Parse()

	target := filepath.Clean(strings.TrimSpace(*installDir))
	if target == "" || target == "." {
		fmt.Fprintln(os.Stderr, "invalid install directory")
		os.Exit(2)
	}

	fmt.Printf("Installing WebNeon %s -> %s\n", version.Release(), target)

	rawZip, err := payloadFS.ReadFile("payload.zip")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read embedded payload:", err)
		os.Exit(1)
	}
	if err := extractZip(rawZip, target); err != nil {
		fmt.Fprintln(os.Stderr, "extract payload:", err)
		os.Exit(1)
	}

	// Ensure ~/.webllm/AGENTS.md and skills directory exist.
	_, wgPath := state.EnsureAgentRuleFiles(state.ResolveConfigDir())
	fmt.Println("  Rules initialized:", wgPath)

	binDir := filepath.Join(target, "bin")
	if !*noPath {
		if err := ensureUserPath(binDir); err != nil {
			fmt.Fprintln(os.Stderr, "  warning: failed to update PATH:", err)
		} else {
			fmt.Println("  PATH updated:", binDir)
		}
	}

	fmt.Println("  Chrome Extension:", filepath.Join(target, "extension"))
	fmt.Println("Run `wla ensure` and `wla init`, then let your local agent delegate through the wla CLI.")

	if *launch {
		desktopExe := filepath.Join(binDir, "wla-desktop.exe")
		cmd := exec.Command(desktopExe, "--launch-state", "normal", "--mode", "windowed")
		cmd.Dir = binDir
		_ = cmd.Start()
	}

	if !*silent {
		fmt.Print("Press Enter to exit...")
		_, _ = fmt.Scanln()
	}
}

func extractZip(data []byte, destDir string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		rel := filepath.FromSlash(f.Name)
		outPath := filepath.Join(absDest, rel)
		if !strings.HasPrefix(strings.ToLower(filepath.Clean(outPath)), strings.ToLower(absDest)) {
			return fmt.Errorf("zip slip blocked: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(outPath, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		_ = rc.Close()
		_ = out.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func ensureUserPath(dir string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	cur, _, err := k.GetStringValue("Path")
	if err != nil && err != registry.ErrNotExist {
		return err
	}
	parts := strings.Split(cur, ";")
	for _, p := range parts {
		if strings.EqualFold(strings.TrimSpace(p), dir) {
			return nil
		}
	}
	next := dir
	if strings.TrimSpace(cur) != "" {
		next = strings.TrimRight(cur, ";") + ";" + dir
	}
	return k.SetExpandStringValue("Path", next)
}
