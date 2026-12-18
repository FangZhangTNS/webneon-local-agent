//go:build windows

package win32

import (
	"testing"

	"webllm-local-agent/internal/protocol"
)

func TestTrayLabelsFollowCurrentPreference(t *testing.T) {
	lang := "zh"
	w := StageWindow{cfg: StageWindowConfig{Language: func() string { return lang }}}
	if show, quit := w.trayLabels(); show != "\u663e\u793a\u7a97\u53e3" || quit != "\u9000\u51fa" {
		t.Fatal(show, quit)
	}
	lang = "en"
	if show, quit := w.trayLabels(); show != "Show Window" || quit != "Quit" {
		t.Fatal(show, quit)
	}
}

func TestLaunchNormalTriggersInitialWebViewVisibilitySync(t *testing.T) {
	st := newRestoreSyncState(protocol.LaunchNormal)
	if !st.needsSync {
		t.Fatalf("expected LaunchNormal to start with needsSync=true because HWND is created hidden")
	}
	if !st.onShowWindow(true, false) {
		t.Fatalf("expected onShowWindow(true, false) to request sync on initial LaunchNormal reveal")
	}

	var visCalls []bool
	resized := false
	notified := false
	ok := st.sync(webViewRestoreOps{
		ready: func() bool { return true },
		clientRect: func() (rect, bool) {
			return rect{Left: 0, Top: 0, Right: 1280, Bottom: 760}, true
		},
		putIsVisible:    func(v bool) { visCalls = append(visCalls, v) },
		notifyPosChange: func() { notified = true },
		resize:          func() { resized = true },
	})
	if !ok {
		t.Fatalf("expected restoreSync.sync to succeed")
	}
	if len(visCalls) != 2 || visCalls[0] || !visCalls[1] {
		t.Fatalf("expected putIsVisible(false) then putIsVisible(true), got %v", visCalls)
	}
	if !notified || !resized {
		t.Fatalf("expected notifyPosChange=%v and resize=%v to both be true", notified, resized)
	}
}
