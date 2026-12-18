package shellbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q -> %q) failed: %v", link, target, err)
	}
}

func TestWorkspaceRejectsSymlinkEscapeAndProtectedTargets(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ws.BackupDir = filepath.Join(t.TempDir(), "baks")

	// 1. Symlink pointing outside workspace root
	outsideLink := filepath.Join(root, "escape.txt")
	mustSymlink(t, outsideFile, outsideLink)

	if _, err := ws.Read("escape.txt", 0, 0); err == nil {
		t.Fatal("Read followed symlink outside root")
	}
	if _, err := ws.Write("escape.txt", "pwned"); err == nil {
		t.Fatal("Write followed symlink outside root")
	}
	if _, err := ws.Append("escape.txt", "pwned"); err == nil {
		t.Fatal("Append followed symlink outside root")
	}
	gotOutside, err := os.ReadFile(outsideFile)
	if err != nil || string(gotOutside) != "OUTSIDE_SECRET" {
		t.Fatalf("outside file was modified: %q err=%v", string(gotOutside), err)
	}

	// 2. Dangling symlink pointing outside workspace root (mustExist=false)
	danglingLink := filepath.Join(root, "dangling.txt")
	mustSymlink(t, filepath.Join(outsideDir, "created-outside.txt"), danglingLink)
	if _, err := ws.Write("dangling.txt", "pwned"); err == nil {
		t.Fatal("Write allowed through dangling symlink")
	}
	if _, err := ws.Append("dangling.txt", "pwned"); err == nil {
		t.Fatal("Append allowed through dangling symlink")
	}

	// 3. Symlink inside root pointing to protected .env file
	envLink := filepath.Join(root, "innocent.txt")
	mustSymlink(t, filepath.Join(root, ".env"), envLink)
	if _, err := ws.Read("innocent.txt", 0, 0); err == nil {
		t.Fatal("Read bypassed .env blacklist via symlink")
	}
	if _, err := ws.Write("innocent.txt", "OVERWRITE=1"); err == nil {
		t.Fatal("Write bypassed .env blacklist via symlink")
	}
	if _, err := ws.Append("innocent.txt", "EXTRA=1"); err == nil {
		t.Fatal("Append bypassed .env blacklist via symlink")
	}

	// 4. Directory symlink inside root pointing to .git
	gitDirLink := filepath.Join(root, "meta")
	mustSymlink(t, filepath.Join(root, ".git"), gitDirLink)
	if _, err := ws.Read("meta/config", 0, 0); err == nil {
		t.Fatal("Read bypassed .git blacklist via dir symlink")
	}
	if _, err := ws.Write("meta/hooks_new", "evil"); err == nil {
		t.Fatal("Write bypassed .git blacklist via dir symlink")
	}

	// 5. Legitimate regular file inside workspace still works
	if _, err := ws.Write("ok.txt", "hello\n"); err != nil {
		t.Fatalf("regular Write failed: %v", err)
	}
	res, err := ws.Read("ok.txt", 0, 0)
	if err != nil || !strings.Contains(res["content"].(string), "hello") {
		t.Fatalf("regular Read failed: %+v err=%v", res, err)
	}
}

func TestWorkspaceReadLargeChineseFileAndSearchUTF8Truncation(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	// Build a >512 KiB Chinese file where MaxReadBytes (524288) splits a 3-byte UTF-8 rune:
	// 524288 % 3 == 2, so starting with pure 3-byte runes puts 2 trailing bytes at the cap!
	largeChinese := strings.Repeat("\u6c49", MaxReadBytes/3+100)
	if err := os.WriteFile(filepath.Join(root, "large_cn.txt"), []byte(largeChinese), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ws.Read("large_cn.txt", 0, 0)
	if err != nil {
		t.Fatalf("Read(>512KiB Chinese file) failed (misclassified as BINARY?): %v", err)
	}
	if trunc, _ := res["truncated"].(bool); !trunc {
		t.Fatalf("expected truncated=true, got %+v", res["truncated"])
	}
	content, _ := res["content"].(string)
	if !utf8.ValidString(content) || len(content) < MaxReadBytes-3 {
		t.Fatalf("invalid or too-short UTF-8 content: valid=%v len=%d", utf8.ValidString(content), len(content))
	}

	// Genuine binary file must still be rejected as BINARY.
	if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xff, 0xfe}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Read("bin.dat", 0, 0); err == nil || !strings.Contains(err.Error(), "BINARY") {
		t.Fatalf("expected BINARY error for binary file, got %v", err)
	}

	// Search snippet > 180 bytes with Chinese characters must stay valid UTF-8.
	longLine := "MATCH_" + strings.Repeat("\u4e2d\u6587\u68c0\u7d22\u6d4b\u8bd5", 40) + "\n"
	if err := os.WriteFile(filepath.Join(root, "search_cn.txt"), []byte(longLine), 0o644); err != nil {
		t.Fatal(err)
	}
	sRes, err := ws.Search("MATCH_", ".")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	hits := sRes["hits"].([]map[string]any)
	if len(hits) != 1 {
		t.Fatalf("expected 1 search hit, got %d", len(hits))
	}
	snippet, _ := hits[0]["text"].(string)
	if !utf8.ValidString(snippet) || !strings.HasSuffix(snippet, "...") {
		t.Fatalf("search snippet invalid UTF-8 or missing ellipsis: valid=%v text=%q", utf8.ValidString(snippet), snippet)
	}
}

func TestWorkspaceBackupDirBoundedCleanup(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	if ws.MaxBackups != MaxBackupFiles || MaxBackupFiles != 100 {
		t.Fatalf("default MaxBackups = %d (const=%d), want 100", ws.MaxBackups, MaxBackupFiles)
	}

	ws.BackupDir = filepath.Join(t.TempDir(), "baks")
	ws.MaxBackups = 5

	// First write creates the file (0 backups); subsequent 12 overwrites produce 12 backups,
	// which must be pruned down to at most 5 newest .bak files.
	for i := 0; i < 13; i++ {
		if _, err := ws.Write("doc.txt", strings.Repeat("v", i+1)); err != nil {
			t.Fatalf("Write #%d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(ws.BackupDir)
	if err != nil {
		t.Fatalf("ReadDir(BackupDir): %v", err)
	}
	bakCount := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".bak") {
			bakCount++
		}
	}
	if bakCount != 5 {
		t.Fatalf("expected backup dir bounded to 5 .bak files, got %d", bakCount)
	}
}
