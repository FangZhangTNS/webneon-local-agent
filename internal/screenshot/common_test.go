package screenshot

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSaveDataURLAndPrunePolicy(t *testing.T) {
	eng := NewEngine(t.TempDir())
	eng.maxFiles = 3
	eng.maxBytes = 1024 * 1024

	// Unrelated user file and subdirectory must NEVER be removed by pruning.
	keepFile := filepath.Join(eng.Dir(), "user-notes.txt")
	if err := os.WriteFile(keepFile, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("write keepFile: %v", err)
	}
	keepSubdir := filepath.Join(eng.Dir(), "shot-subdir")
	if err := os.MkdirAll(keepSubdir, 0o755); err != nil {
		t.Fatalf("mkdir keepSubdir: %v", err)
	}

	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	var created []string
	for i := 0; i < 6; i++ {
		res, err := eng.SaveDataURL(dataURL)
		if err != nil {
			t.Fatalf("SaveDataURL #%d: %v", i, err)
		}
		created = append(created, res.Path)
		time.Sleep(2 * time.Millisecond)
	}

	// Oldest 3 screenshots should be pruned; newest 3 should remain.
	for i, p := range created {
		_, err := os.Stat(p)
		if i < 3 && err == nil {
			t.Fatalf("expected old screenshot #%d (%s) to be pruned", i, p)
		}
		if i >= 3 && err != nil {
			t.Fatalf("expected recent screenshot #%d (%s) to remain: %v", i, p, err)
		}
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("unrelated file was unexpectedly removed: %v", err)
	}
	if info, err := os.Stat(keepSubdir); err != nil || !info.IsDir() {
		t.Fatalf("subdirectory was unexpectedly removed: err=%v", err)
	}
}

func TestPruneScreenshotsDirByTotalBytes(t *testing.T) {
	dir := t.TempDir()
	baseTime := time.Now().Add(-10 * time.Minute)
	payload := bytes.Repeat([]byte("A"), 500)
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("shot-test-%02d.jpg", i)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Budget 1200 bytes allows keeping at most the 2 newest 500-byte files (1000 <= 1200).
	removed := pruneScreenshotsDir(dir, 200, 1200)
	if removed != 3 {
		t.Fatalf("removed = %d, want 3", removed)
	}
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, fmt.Sprintf("shot-test-%02d.jpg", i))
		_, err := os.Stat(p)
		if i < 3 && err == nil {
			t.Fatalf("expected shot-test-%02d.jpg to be evicted by byte budget", i)
		}
		if i >= 3 && err != nil {
			t.Fatalf("expected shot-test-%02d.jpg to remain: %v", i, err)
		}
	}

	// Even if budget is smaller than 1 file, the newest file must still survive.
	removed = pruneScreenshotsDir(dir, 200, 100)
	if removed != 1 {
		t.Fatalf("second prune removed = %d, want 1", removed)
	}
	if _, err := os.Stat(filepath.Join(dir, "shot-test-04.jpg")); err != nil {
		t.Fatalf("newest screenshot must never be evicted: %v", err)
	}
}
