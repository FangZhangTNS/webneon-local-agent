package shellbridge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// IsFragileWebGeminiAudioExt reports audio extensions known to trigger WebGemini
// no-code timeline hallucinations or heavy raw-PCM upload latency.
func IsFragileWebGeminiAudioExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".flac", ".ogg", ".oga", ".m4a", ".opus", ".aif", ".aiff":
		return true
	default:
		return false
	}
}

// IsTranscodableAudioExt reports whether ext should be transcoded under transcodeMode ("mp3" or "wav").
// Under "mp3", lossless .wav is ALSO transcoded to 320kbps MP3 (greatly speeding up multi-turn @@UPLOAD
// and preventing 24-bit WAV upload timeouts/size limits).
func IsTranscodableAudioExt(ext, transcodeMode string) bool {
	e := strings.ToLower(strings.TrimSpace(ext))
	switch strings.ToLower(strings.TrimSpace(transcodeMode)) {
	case "mp3":
		return e == ".wav" || IsFragileWebGeminiAudioExt(e)
	case "wav":
		return IsFragileWebGeminiAudioExt(e)
	default:
		return false
	}
}

// NormalizeTranscodeAudioMode validates and normalizes transcodeAudio ("", "none", "mp3", "wav").
func NormalizeTranscodeAudioMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "", "none", "mp3", "wav":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid --transcode-audio value %q (supported: mp3 | wav | none)", raw)
	}
}

// PrepareAudioFile optionally transcodes an audio file into a temporary 320k .mp3 or 16-bit .wav
// via local ffmpeg when transcodeMode is "mp3" or "wav". Returns the path to upload, an optional
// cleanup func for the temp file, a non-fatal warning message (if any), and an error on failure.
func PrepareAudioFile(path, transcodeMode string) (resolvedPath string, cleanup func(), warning string, err error) {
	return PrepareAudioFileContext(context.Background(), path, transcodeMode)
}

func PrepareAudioFileContext(ctx context.Context, path, transcodeMode string) (resolvedPath string, cleanup func(), warning string, err error) {
	if err := ctx.Err(); err != nil {
		return path, nil, "", err
	}
	mode, err := NormalizeTranscodeAudioMode(transcodeMode)
	if err != nil {
		return path, nil, "", err
	}
	ext := strings.ToLower(filepath.Ext(path))
	if mode == "" || mode == "none" {
		if IsFragileWebGeminiAudioExt(ext) {
			warning = fmt.Sprintf("uploading %s (%s) directly to WebGemini may cause audio timeline hallucinations in no-code mode; prefer .mp3 or pass --transcode-audio mp3", filepath.Base(path), ext)
		}
		return path, nil, warning, nil
	}
	if !IsTranscodableAudioExt(ext, mode) {
		return path, nil, "", nil
	}
	f, cleanup, err := transcodeAudio(ctx, path, mode)
	if err != nil {
		return path, nil, "", err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return path, nil, "", err
	}
	return f.Name(), cleanup, "", nil
}

// Ownership comes from CreateTemp, never from a client path or name pattern.
func audioTemp(pattern string) (*os.File, func(), error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, func() {
		_ = f.Close()
		if current, err := os.Lstat(f.Name()); err == nil && current.Mode().IsRegular() && os.SameFile(info, current) {
			_ = os.Remove(f.Name())
		}
	}, nil
}

// A seekable copy supports large lossless sources and containers such as M4A.
// Hash while copying so ffmpeg never reopens the mutable original after validation.
func (a AttachmentBinding) transcode(ctx context.Context, path, mode string) ([]byte, error) {
	source, err := openAttachment(path)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	input := source.Name()
	if a.SHA256 != "" {
		copyFile, cleanup, err := audioTemp("wla-source-*" + filepath.Ext(path))
		if err != nil {
			return nil, err
		}
		defer cleanup()
		h := sha256.New()
		dst := io.MultiWriter(copyFile, h)
		buf := make([]byte, 64<<10)
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n, err := source.Read(buf)
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return nil, writeErr
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		if err := a.verifyHash(fmt.Sprintf("%x", h.Sum(nil))); err != nil {
			return nil, err
		}
		input = copyFile.Name()
	}
	f, cleanup, err := transcodeAudio(ctx, input, mode)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return (AttachmentBinding{}).readFile(ctx, f)
}

func transcodeAudio(ctx context.Context, path, mode string) (*os.File, func(), error) {
	ffmpegPath, lookErr := exec.LookPath("ffmpeg")
	if lookErr != nil {
		return nil, nil, fmt.Errorf("--transcode-audio %s requires ffmpeg on PATH: %w", mode, lookErr)
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if stem == "" {
		stem = "audio"
	}
	tmpFile, cleanup, tmpErr := audioTemp(fmt.Sprintf("wla-%s-*.%s", stem, mode))
	if tmpErr != nil {
		return nil, nil, tmpErr
	}
	dst := tmpFile.Name()

	var args []string
	if mode == "mp3" {
		args = []string{"-y", "-v", "error", "-i", path, "-vn", "-c:a", "libmp3lame", "-b:a", "320k", dst}
	} else {
		args = []string{"-y", "-v", "error", "-i", path, "-vn", "-c:a", "pcm_s16le", dst}
	}
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.WaitDelay = 3 * time.Second
	combined := &limitedBuffer{limit: 4096}
	cmd.Stdout, cmd.Stderr = combined, combined
	if runErr := runShellCmd(ctx, cmd); runErr != nil || ctx.Err() != nil {
		cleanup()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("ffmpeg transcode %s -> .%s failed: %w (%s)", filepath.Base(path), mode, runErr, strings.TrimSpace(combined.String()))
	}
	return tmpFile, cleanup, nil
}
