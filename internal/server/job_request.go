package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func bridgeRequestKey(id string) string {
	return fmt.Sprintf("bridge.request.%x", sha256.Sum256([]byte(id)))
}

var generatedAttachmentName = regexp.MustCompile(`^wla-(pack|.+)-[0-9]+\.(md|mp3|wav)$`)

func (req *bridgeRunRequest) decodeAttachments(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] != '{' {
		return json.Unmarshal(raw, &req.Attachments)
	}
	var in shellbridge.AttachmentInputs
	if err := json.Unmarshal(raw, &in); err != nil || in.Version != 1 {
		return fmt.Errorf("unsupported attachment contract")
	}
	req.Attachments = in.Paths
	if len(in.Pack) > 0 {
		req.Attachments = append(req.Attachments, "wla-pack.md")
	}
	if len(in.SHA256) > 0 && (len(in.SHA256) != len(req.Attachments) || strings.TrimSpace(req.RequestID) == "") {
		return fmt.Errorf("attachment hashes require a requestId and one hash per attachment")
	}
	req.bindings = make([]shellbridge.AttachmentBinding, len(req.Attachments))
	for i, hash := range in.SHA256 {
		if len(hash) != sha256.Size*2 || strings.TrimSpace(req.Attachments[i]) == "" {
			return fmt.Errorf("invalid attachment fingerprint at index %d", i)
		}
		req.bindings[i].SHA256 = hash
	}
	if len(in.Pack) > 0 {
		req.bindings[len(req.bindings)-1].Inline = in.Pack
	}
	return nil
}

func attachmentDigest(ctx context.Context, path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// Reuse workspace path protections for both the link and its resolved target.
	volume := filepath.VolumeName(abs) + string(filepath.Separator)
	ws := shellbridge.Workspace{Root: volume}
	resolved, _, err := ws.Resolve(strings.TrimPrefix(abs, volume), true)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected a regular file")
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var size int64
	for {
		if err := bridgeContextErr(ctx); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		size += int64(n)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	end, err := f.Stat()
	if err != nil || size != info.Size() || !os.SameFile(info, end) || !end.ModTime().Equal(info.ModTime()) {
		return "", fmt.Errorf("attachment changed during hashing")
	}
	name := filepath.Base(abs)
	if strings.EqualFold(filepath.Dir(abs), filepath.Clean(os.TempDir())) {
		name = generatedAttachmentName.ReplaceAllString(name, "wla-$1.$2")
	}
	return fmt.Sprintf("%x:%s", h.Sum(nil), name), nil
}

func bridgeRequestDigest(ctx context.Context, req bridgeRunRequest) (string, error) {
	return bridgeRequestFingerprint(ctx, req, "")
}

func bridgeRequestFingerprint(ctx context.Context, req bridgeRunRequest, saved string) (string, error) {
	req.Async = false
	req.Room = nonEmptyStr(strings.TrimSpace(req.Room), protocol.DefaultTaskID)
	req.Actor = nonEmptyStr(strings.TrimSpace(req.Actor), "web-gemini")
	req.Slot = strings.TrimSpace(req.Slot)
	req.Mode = nonEmptyStr(strings.ToLower(strings.TrimSpace(req.Mode)), "ssh")
	req.GeminiURL = strings.TrimSpace(req.GeminiURL)
	req.AccountID = strings.TrimSpace(req.AccountID)
	req.ResumedFrom = strings.TrimSpace(req.ResumedFrom)
	req.Provider = strings.TrimSpace(req.Provider)
	if strings.EqualFold(req.Provider, protocol.BackendWebLLM) {
		req.Provider = ""
	}
	req.Model = strings.TrimSpace(req.Model)
	req.TranscodeAudio = strings.ToLower(strings.TrimSpace(req.TranscodeAudio))
	if req.TranscodeAudio == "none" {
		req.TranscodeAudio = ""
	}
	if req.Ephemeral && req.ResumedFrom == "" {
		req.Steer = false
	}
	if req.BudgetMs > 0 {
		req.DeadlineUnixMs = 0
	}
	root, err := filepath.Abs(strings.TrimSpace(req.Root))
	if err != nil {
		return "", err
	}
	if real, e := filepath.EvalSymlinks(root); e == nil {
		root = real
	}
	req.Root = filepath.ToSlash(root)
	if req.OutReport != "" {
		out, err := filepath.Abs(req.OutReport)
		if err != nil {
			return "", err
		}
		req.OutReport = filepath.ToSlash(out)
	}
	files := req.Attachments
	if req.RequestID != "" || len(req.bindings) > 0 {
		req.Attachments = nil
		for i, path := range files {
			if strings.TrimSpace(path) == "" {
				continue
			}
			var digest string
			if len(req.bindings) > 0 && req.bindings[i].Inline != nil {
				digest = fmt.Sprintf("%x:%s", sha256.Sum256(req.bindings[i].Inline), path)
			} else if req.RequestID == "" {
				req.Attachments = append(req.Attachments, path)
				continue
			} else {
				digest, err = attachmentDigest(ctx, strings.TrimSpace(path))
			}
			if err != nil {
				if stop := bridgeContextErr(ctx); stop != nil {
					return "", stop
				}
				return "", protocol.NewDomainError("ATTACHMENT_READ_FAILED", http.StatusBadRequest, false, "", fmt.Sprintf("cannot fingerprint attachment %d", i+1), err)
			}
			// Retain the exact bytes' hash from this pass. Reopening the file to
			// construct the worker binding would race the durable receipt.
			if len(req.bindings) > 0 {
				hash, _, _ := strings.Cut(digest, ":")
				if expected := req.bindings[i].SHA256; expected != "" && expected != hash {
					return "", protocol.NewDomainError("ATTACHMENT_CHANGED", http.StatusBadRequest, false, "", fmt.Sprintf("attachment %d changed before admission", i+1), nil)
				}
				req.bindings[i].SHA256 = hash
			}
			req.Attachments = append(req.Attachments, digest)
		}
	}
	b, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(b))
	// Old CLI releases sent temporary audio outputs. Only compare that format
	// against an existing receipt; new reservations always bind the source.
	if saved != "" && saved != fingerprint && len(req.bindings) == len(files) && len(req.Attachments) == len(files) && req.TranscodeAudio != "" {
		for i, path := range files {
			path = strings.TrimSpace(path)
			if !shellbridge.IsTranscodableAudioExt(filepath.Ext(path), req.TranscodeAudio) {
				continue
			}
			name, raw, err := req.bindings[i].UploadBytes(ctx, path, req.TranscodeAudio)
			if err != nil {
				return fingerprint, nil
			}
			req.Attachments[i] = fmt.Sprintf("%x:wla-%s", sha256.Sum256(raw), name)
		}
		if legacy, err := json.Marshal(req); err == nil && fmt.Sprintf("%x", sha256.Sum256(legacy)) == saved {
			return saved, nil
		}
	}
	return fingerprint, nil
}

func (s *Server) jobQueryID(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query()
	id, key := strings.TrimSpace(q.Get("id")), strings.TrimSpace(q.Get("requestId"))
	if (id == "") == (key == "") || len(q["id"]) > 1 || len(q["requestId"]) > 1 || len(key) > 256 || strings.ContainsAny(key, "\r\n\x00") {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "specify exactly one id or requestId")
		return "", false
	}
	if key == "" {
		return id, true
	}
	if s.jobs.store == nil {
		writeErr(w, 503, "REQUEST_STORE_FAILED", "job receipt unavailable")
		return "", false
	}
	value, err := s.jobs.store.BridgeReceipt(bridgeRequestKey(key))
	if err != nil {
		writeErr(w, 503, "REQUEST_STORE_FAILED", "job receipt unavailable")
		return "", false
	}
	if value == "" {
		writeErr(w, http.StatusNotFound, "JOB_NOT_FOUND", "requestId not found")
		return "", false
	}
	id, _, ok := strings.Cut(value, ":")
	if !ok || id == "" {
		writeUnknownJob(w, BridgeJobSnapshot{RequestID: key})
		return "", false
	}
	return id, true
}
