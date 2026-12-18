package protocol

import (
	"fmt"
	"strings"
)

const (
	DefaultRoom     = "default"
	DefaultTaskID   = "default"
	BackendWebLLM   = "webllm"
	DefaultHTTPPort = 7543
	DefaultExtPort  = 17325
)

func NormalizeTaskID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultTaskID
	}
	return s
}

type WindowMode string

const (
	ModeWindowed   WindowMode = "windowed"
	ModeBorderless WindowMode = "borderless"
	ModeBordered   WindowMode = "bordered"
)

func ParseWindowMode(raw string) (WindowMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "windowed", "normal", "window":
		return ModeWindowed, nil
	case "borderless", "borderless-fullscreen", "fullscreen":
		return ModeBorderless, nil
	case "bordered", "bordered-fullscreen", "maximized":
		return ModeBordered, nil
	default:
		return "", fmt.Errorf("invalid window mode %q: expected windowed, borderless, or bordered", raw)
	}
}

type LaunchState string

const (
	LaunchMinimized  LaunchState = "minimized"
	LaunchBackground LaunchState = "background"
	LaunchNormal     LaunchState = "normal"
)

func ParseLaunchState(raw string) (LaunchState, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "minimized", "min":
		return LaunchMinimized, nil
	case "background", "bg", "behind":
		return LaunchBackground, nil
	case "normal", "foreground", "fg":
		return LaunchNormal, nil
	default:
		return "", fmt.Errorf("invalid launch state %q: expected minimized, background, or normal", raw)
	}
}

type ModeRequest struct {
	Mode     WindowMode `json:"mode"`
	Activate bool       `json:"activate,omitempty"`
}

// WindowTopmostRequest pins or unpins the desktop window above all other windows.
type WindowTopmostRequest struct {
	Enabled bool `json:"enabled"`
}

type ViewportReport struct {
	WidthPx  int `json:"widthPx"`
	HeightPx int `json:"heightPx"`
}

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type APIEnvelope struct {
	OK    bool      `json:"ok"`
	Data  any       `json:"data,omitempty"`
	Error *APIError `json:"error,omitempty"`
}

type RuntimeInfo struct {
	PID         int         `json:"pid"`
	Addr        string      `json:"addr"`
	ExtPort     int         `json:"extPort,omitempty"`
	Token       string      `json:"token"`
	DesktopExe  string      `json:"desktopExe,omitempty"`
	StageExe    string      `json:"stageExe,omitempty"`
	Version     string      `json:"version,omitempty"`
	StartedAt   string      `json:"startedAt"`
	LaunchState LaunchState `json:"launchState"`
}

// BridgeEvent represents a lightweight SSE event on GET /api/events/stream.
type BridgeEvent struct {
	Seq       uint64         `json:"seq"`
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload,omitempty"`
}
