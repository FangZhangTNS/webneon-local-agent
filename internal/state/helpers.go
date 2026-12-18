package state

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	seatActorPattern = regexp.MustCompile(`^[\p{L}\p{N}._-]{1,64}$`)
	windowsDeviceID  = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
	fileUnsafePart   = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)
)

func validSeatActor(name string) bool {
	return seatActorPattern.MatchString(name)
}

func safeFilePart(raw string) string {
	part := fileUnsafePart.ReplaceAllString(strings.TrimSpace(raw), "-")
	part = strings.Trim(part, "-._")
	if part == "" {
		return "agent"
	}
	if len(part) > 40 {
		end := 40
		for !utf8.RuneStart(part[end]) {
			end--
		}
		part = part[:end]
	}
	return part
}

func writeFileAtomically(path string, data []byte, perm os.FileMode) (os.FileInfo, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, ".wla-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpName := file.Name()
	committed := false
	defer func() {
		if !committed {
			_ = file.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return nil, err
	}
	if err := file.Chmod(perm); err != nil {
		return nil, err
	}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	info, err := os.Stat(tmpName)
	if err != nil {
		return nil, err
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		renameErr = os.Rename(tmpName, path)
		if renameErr == nil {
			committed = true
			return info, nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return nil, renameErr
}
