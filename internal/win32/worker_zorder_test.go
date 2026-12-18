//go:build windows

package win32

import "testing"

func TestMatchesChromeWindowBounds(t *testing.T) {
	want := ChromeWindowBounds{Left: 100, Top: 80, Width: 1024, Height: 768}

	// Exact 96 DPI match
	if !matchesChromeWindowBounds(rect{Left: 100, Top: 80, Right: 1124, Bottom: 848}, 96, want) {
		t.Fatalf("expected exact 96 DPI bounds to match")
	}
	// Slight frame shadow tolerance (~8px)
	if !matchesChromeWindowBounds(rect{Left: 92, Top: 80, Right: 1132, Bottom: 856}, 96, want) {
		t.Fatalf("expected slight DWM border tolerance to match")
	}
	// 150% HiDPI (144 DPI) physical pixel match
	if !matchesChromeWindowBounds(rect{Left: 150, Top: 120, Right: 150 + 1536, Bottom: 120 + 1152}, 144, want) {
		t.Fatalf("expected 150%% HiDPI physical rect to match logical DIP bounds")
	}
	// Different window size/position must NOT match (protect user Chrome windows)
	if matchesChromeWindowBounds(rect{Left: 0, Top: 0, Right: 1920, Bottom: 1080}, 96, want) {
		t.Fatalf("must not match unrelated full-screen/user Chrome window")
	}
}
