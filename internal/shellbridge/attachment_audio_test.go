package shellbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func attachmentTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	return dir
}

func TestAudioTempProtectsReplacement(t *testing.T) {
	attachmentTempDir(t)
	f, cleanup, err := audioTemp("wla-test-*.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.Name(), f.Name()+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.Name(), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if data, err := os.ReadFile(f.Name()); err != nil || string(data) != "replacement" {
		t.Fatal("replacement lost", err)
	}
}

func TestBoundAudioLifecycle(t *testing.T) {
	dir := attachmentTempDir(t)
	file := filepath.Join(dir, "wla-song-123.wav")
	wav := make([]byte, 44+8820)
	copy(wav, "RIFF    WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 44100)
	binary.LittleEndian.PutUint32(wav[28:], 88200)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(len(wav)-44))
	if err := os.WriteFile(file, wav, 0600); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "wla-*"))
		if err != nil || len(paths) != 1 || paths[0] != file {
			t.Fatal("unexpected files", paths, err)
		}
		if raw, err := os.ReadFile(file); err != nil || !bytes.Equal(raw, wav) {
			t.Fatal("original changed", err)
		}
	}
	binding := AttachmentBinding{SHA256: strings.Repeat("0", 64)}
	if _, raw, err := binding.UploadBytes(t.Context(), file, "mp3"); err == nil || !strings.Contains(err.Error(), "ATTACHMENT_CHANGED") || len(raw) != 0 {
		t.Fatal(err)
	}
	check()
	binding.SHA256 = fmt.Sprintf("%x", sha256.Sum256(wav))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := binding.UploadBytes(ctx, file, "mp3"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	check()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	name, raw, err := binding.UploadBytes(t.Context(), file, "mp3")
	if err != nil || name != "wla-song-123.mp3" || len(raw) < 64 || bytes.HasPrefix(raw, []byte("RIFF")) {
		t.Fatal(name, len(raw), err)
	}
	check()
	wav = []byte("invalid audio")
	if err := os.WriteFile(file, wav, 0600); err != nil {
		t.Fatal(err)
	}
	binding.SHA256 = fmt.Sprintf("%x", sha256.Sum256(wav))
	if _, _, err := binding.UploadBytes(t.Context(), file, "mp3"); err == nil {
		t.Fatal("invalid audio accepted")
	}
	check()
}
