package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"webllm-local-agent/internal/shellbridge"
)

const maxRunBytes = 4 << 20 // Must fit handleWGRun's encoded POST body.

func checkRunSize(body map[string]any) error {
	b, err := json.Marshal(body)
	if err != nil || len(b) > maxRunBytes {
		return fmt.Errorf("INVALID_INPUT: encoded run request exceeds %d bytes", maxRunBytes)
	}
	return nil
}

// Integer durations are seconds for compatibility. Millisecond fields must round-trip exactly.
func runDuration(name, raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	if _, err := strconv.ParseUint(s, 10, 64); err == nil {
		s += "s"
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 || d%time.Millisecond != 0 {
		return 0, fmt.Errorf("INVALID_DURATION: --%s requires a positive duration in whole milliseconds (e.g. 30s, 2m) or integer seconds", name)
	}
	if (name == "step-timeout" || name == "idle-timeout" || name == "wait-slot") && d%time.Second != 0 {
		return 0, fmt.Errorf("INVALID_DURATION: --%s requires whole seconds", name)
	}
	return d, nil
}

func checkRunInputs(fs *flag.FlagSet, timeoutSec int) error {
	if timeoutSec <= 0 || int64(timeoutSec) > int64(time.Duration(1<<63-1)/time.Second) {
		return fmt.Errorf("INVALID_DURATION: --timeout requires positive integer seconds within range")
	}
	var err error
	fs.Visit(func(f *flag.Flag) {
		if err != nil {
			return
		}
		s := strings.TrimSpace(f.Value.String())
		switch f.Name {
		case "step-timeout", "idle-timeout", "wait-slot", "budget", "wait-timeout", "deadline-unix-ms":
			if s == "" {
				err = fmt.Errorf("INVALID_DURATION: --%s cannot be empty", f.Name)
				return
			}
			if f.Name == "step-timeout" || f.Name == "idle-timeout" || f.Name == "wait-slot" {
				if s == "0" && f.Name != "step-timeout" {
					return
				}
				_, err = runDuration(f.Name, s)
			}
		case "request-id", "prompt-file", "root", "out-report", "result-schema", "mode", "preset":
			if s == "" {
				err = fmt.Errorf("INVALID_INPUT: --%s cannot be empty", f.Name)
			}
		}
	})
	return err
}

func applyRunPreset(fs *flag.FlagSet, preset string, mode *string, ephemeral, clean, restrict, readOnly *bool, steer bool) error {
	if !shellbridge.ValidPreset(preset) {
		return fmt.Errorf("INVALID_PRESET: --preset must be review, edit, ask or shell")
	}
	if *mode != "ssh" && *mode != "sandbox" {
		return fmt.Errorf("INVALID_ARGS: --mode must be ssh or sandbox")
	}
	if preset == "" {
		return nil
	}
	isolate := preset != "shell"
	wantMode := "ssh"
	if isolate {
		wantMode = "sandbox"
	}
	read := preset == "review" || preset == "ask"
	var conflict string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			if *mode != wantMode {
				conflict = f.Name
			}
		case "steer":
			if steer {
				conflict = f.Name
			}
		case "ephemeral":
			if !*ephemeral {
				conflict = f.Name
			}
		case "clean", "no-bootstrap", "restrict-root", "jail":
			if isolate && f.Value.String() == "false" {
				conflict = f.Name
			}
		case "read-only":
			if read && !*readOnly {
				conflict = f.Name
			}
		}
	})
	if conflict != "" {
		return fmt.Errorf("INVALID_PRESET: --%s conflicts with --preset %s", conflict, preset)
	}
	*mode = wantMode
	*ephemeral = true
	if isolate {
		*clean, *restrict = true, true
	}
	if read {
		*readOnly = true
	}
	return nil
}

func readRunText(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxRunBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxRunBytes {
		return "", fmt.Errorf("input exceeds %d bytes", maxRunBytes)
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return "", fmt.Errorf("expected UTF-8 without NUL bytes")
	}
	return strings.TrimPrefix(string(b), "\uFEFF"), nil
}

func readRunTextFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readRunText(f)
}

func readRunPrompt(fs *flag.FlagSet, stdin bool, file string, nonInteractive, strict bool) (string, string, error) {
	if file != "" && (stdin || fs.NArg() != 0) || strict && stdin && fs.NArg() != 0 {
		return "", "", fmt.Errorf("INVALID_INPUT: positional prompt, --stdin and --prompt-file are mutually exclusive")
	}
	prompt, source := strings.Join(fs.Args(), " "), "args"
	if !strict {
		prompt = strings.TrimSpace(prompt)
	}
	if file != "" {
		path, err := filepath.Abs(file)
		if err != nil {
			return "", "", fmt.Errorf("INVALID_INPUT: --prompt-file: %w", err)
		}
		source = path
		prompt, err = readRunTextFile(path)
		if err != nil {
			return "", "", fmt.Errorf("INVALID_INPUT: --prompt-file: %w", err)
		}
	} else if stdin {
		if nonInteractive {
			if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice != 0 {
				return "", "", fmt.Errorf("INVALID_INPUT: --non-interactive requires piped or redirected --stdin")
			}
		}
		text, err := readRunText(os.Stdin)
		if err != nil {
			return "", "", fmt.Errorf("INVALID_INPUT: --stdin: %w", err)
		}
		source = "stdin"
		if !strict {
			text = strings.TrimSpace(text)
		}
		if prompt != "" {
			text = prompt + "\n" + text
		}
		prompt = text
	}
	if strings.TrimSpace(prompt) == "" || !utf8.ValidString(prompt) || strings.IndexByte(prompt, 0) >= 0 {
		return "", "", fmt.Errorf("INVALID_INPUT: a non-empty UTF-8 prompt is required (arguments, --stdin or --prompt-file)")
	}
	return prompt, source, nil
}
