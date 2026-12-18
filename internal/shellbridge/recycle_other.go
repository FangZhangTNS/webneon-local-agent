//go:build !windows

package shellbridge

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// moveToRecycleBin moves a file into a recoverable temp trash folder on non-Windows hosts.
func moveToRecycleBin(absPath string) error {
	trashDir := filepath.Join(os.TempDir(), "webllm-local-agent-trash")
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return err
	}
	dest := filepath.Join(trashDir, fmt.Sprintf("%d_%s", time.Now().UnixNano(), filepath.Base(absPath)))
	return os.Rename(absPath, dest)
}
