package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

type runAttachment struct {
	Kind      string   `json:"kind"`
	Path      string   `json:"path,omitempty"`
	Bytes     int64    `json:"bytes"`
	SHA256    string   `json:"sha256"`
	Transcode string   `json:"transcode,omitempty"`
	Sources   []string `json:"sources,omitempty"`
}

type runFiles struct {
	paths    []string
	manifest []runAttachment
	pack     contextPack
}

func runDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func describeRunFile(path, mode string) (runAttachment, error) {
	a := runAttachment{Kind: "file", Path: path}
	volume := filepath.VolumeName(path) + string(filepath.Separator)
	ws := shellbridge.Workspace{Root: volume}
	resolved, _, err := ws.Resolve(strings.TrimPrefix(path, volume), true)
	if err != nil {
		return a, fmt.Errorf("--file: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return a, err
	}
	if shellbridge.IsTranscodableAudioExt(filepath.Ext(path), mode) {
		a.Transcode = mode
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || (a.Transcode == "" && info.Size() > shellbridge.MaxSandboxUpload) {
		return a, fmt.Errorf("--file requires a non-empty regular file within the upload limit: %s", path)
	}
	f, err := os.Open(resolved)
	if err != nil {
		return a, err
	}
	defer f.Close()
	h := sha256.New()
	a.Bytes, err = io.Copy(h, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return a, err
	}
	end, err := f.Stat()
	if err != nil || a.Bytes != info.Size() || !os.SameFile(info, end) || !info.ModTime().Equal(end.ModTime()) {
		return a, fmt.Errorf("--file changed while reading: %s", path)
	}
	a.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	return a, nil
}

func resolveRunFiles(root string, files, packs []string, mode string, describe, restrict, native bool) (runFiles, error) {
	in := runFiles{paths: make([]string, 0, len(files)+1), manifest: []runAttachment{}}
	if !native {
		names := files
		if len(packs) > 0 {
			names = append(files[:len(files):len(files)], "wla-pack.md")
		}
		if err := shellbridge.ValidateUploadNames(names, mode); err != nil {
			return in, err
		}
	}
	textBytes := 0
	for _, file := range files {
		path, err := filepath.Abs(file)
		if err != nil {
			return in, err
		}
		in.paths = append(in.paths, path)
		if native {
			raw, err := (shellbridge.AttachmentBinding{}).Read(context.Background(), path)
			if err != nil {
				return in, err
			}
			mimeType, err := shellbridge.ProviderAttachmentType(path, raw, textBytes)
			if err != nil {
				return in, err
			}
			if mimeType == "" {
				textBytes += len(raw)
			}
			in.manifest = append(in.manifest, runAttachment{Kind: "file", Path: path, Bytes: int64(len(raw)), SHA256: runDigest(raw)})
		} else if describe {
			a, err := describeRunFile(path, mode)
			if err != nil {
				return in, err
			}
			in.manifest = append(in.manifest, a)
		}
	}
	if len(packs) > 0 {
		pack, err := buildContextPack(root, packs, restrict)
		if err != nil {
			return in, err
		}
		if native {
			if _, err := shellbridge.ProviderAttachmentType("wla-pack.md", pack.data, textBytes); err != nil {
				return in, err
			}
		}
		in.pack = pack
		in.manifest = append(in.manifest, runAttachment{Kind: "pack", Bytes: int64(len(pack.data)), SHA256: runDigest(pack.data), Sources: pack.paths})
	}
	return in, nil
}

func (in runFiles) submissionAttachments(keyed bool) any {
	if len(in.pack.data) == 0 && (!keyed || len(in.paths) == 0) {
		return in.paths
	}
	// A legacy service decodes attachments as []string and rejects the object
	// before dispatch. It must never silently drop a pack or ignore a digest.
	inputs := shellbridge.AttachmentInputs{Version: 1, Paths: in.paths, Pack: in.pack.data}
	if keyed {
		for _, a := range in.manifest {
			inputs.SHA256 = append(inputs.SHA256, a.SHA256)
		}
	}
	return inputs
}

func legacyAttachmentError(err error) bool {
	var httpErr *ipc.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == 400 && httpErr.Code == "INVALID_JSON" && strings.Contains(httpErr.Message, "attachments")
}

type runContextPreview struct {
	state.ContextEstimate
	AttachTree  bool     `json:"attachTree"`
	Bootstrap   bool     `json:"bootstrap"`
	AgentsMd    bool     `json:"agentsMd"`
	PackSources []string `json:"packSources"`
	Excludes    []string `json:"excludes"`
}

func previewRunContext(body map[string]any, inputs runFiles, native, tree bool) runContextPreview {
	root := body["root"].(string)
	mode := body["mode"].(string)
	actor := strings.TrimSpace(body["actor"].(string))
	room := strings.TrimSpace(body["room"].(string))
	if actor == "" {
		actor = "web-gemini"
	}
	if room == "" {
		room = protocol.DefaultTaskID
	}
	if body["ephemeral"] == true {
		// The service assigns a unique actor. Do not count rules for the unsuffixed name.
		actor += "-eph-000000-0"
	}
	backend := protocol.BackendWebLLM
	if native {
		backend = "provider:" + strings.TrimPrefix(strings.TrimPrefix(body["provider"].(string), "provider:"), "PROVIDER:")
	}
	steer := !native && body["steer"] == true && body["ephemeral"] != true
	bootstrap := !steer && body["clean"] == false && (native || mode == "ssh")
	withAgents := !steer && body["withAgents"] == true
	preset, _ := body["preset"].(string)
	options := state.ContextInjectOptions{
		Preset:       preset,
		WorkspaceDir: root, CWD: root, Room: room, Actor: actor, Backend: backend,
		BridgeMode: mode, ReadOnly: body["readOnly"] == true, WithAgents: &withAgents,
	}
	return runContextPreview{
		ContextEstimate: state.PreviewRunContext(options, body["prompt"].(string), native, bootstrap),
		AttachTree:      tree, Bootstrap: bootstrap, AgentsMd: body["withAgents"] == true, PackSources: inputs.pack.paths,
		Excludes: []string{"attachments", "history", "plugins", "MCP", "runtime tool instructions and schemas"},
	}
}

func printRunPreview(opts globalOpts, body map[string]any, inputs runFiles, source, schemaSource string, tree, async bool, wait time.Duration, timeout int) {
	plan := maps.Clone(body)
	preset, _ := body["preset"].(string)
	provider := body["provider"].(string)
	native := provider != "" && !strings.EqualFold(provider, protocol.BackendWebLLM)
	tools := slices.DeleteFunc(shellbridge.ToolNames(preset), func(name string) bool {
		d, _ := shellbridge.DescribeTool(name)
		return native && d.NativeName == "" || name == "sh" && body["mode"] != "ssh" || body["readOnly"] == true && d.SideEffect
	})
	prompt := body["prompt"].(string)
	plan["prompt"] = map[string]any{"source": source, "bytes": len(prompt), "sha256": runDigest([]byte(prompt))}
	plan["context"] = previewRunContext(body, inputs, native, tree)
	plan["dryRun"], plan["preset"], plan["tools"] = true, preset, tools
	if preset == "shell" && slices.Contains(tools, "sh") {
		_, _, err := shellbridge.DetectHostShell()
		plan["localShellDetected"] = err == nil
		plan["shellReadinessCheck"] = "doctor --ready --preset shell"
	}
	plan["attachments"], plan["resultSchema"] = inputs.manifest, schemaSource
	plan["submitAsync"], plan["async"] = body["async"], async
	plan["waitTimeoutMs"], plan["timeoutSec"] = wait.Milliseconds(), timeout
	if _, ok := plan["budgetMs"]; !ok {
		plan["budgetMs"] = 0
	}
	plan["unverified"] = []string{"service and contract support", "backend readiness and capacity", "runtime policy and tool availability", "upload, transcoding and output permissions", "service context, skill index budget and actual token usage"}
	printResult(opts, plan, nil)
}

// Each attempt has its own receipt. Untrusted request IDs never become file names.
// A missing acknowledgement leaves the original key usable for jobs get.
func saveRunReceipt(body map[string]any, manifest []runAttachment) error {
	dir, err := ipc.StateDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "receipts")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	logical := maps.Clone(body)
	logical["attachments"] = manifest
	b, err := json.Marshal(logical)
	if err != nil {
		return err
	}
	hashes := make([]string, 0, len(manifest))
	for _, a := range manifest {
		hashes = append(hashes, a.SHA256)
	}
	budget, _ := body["budgetMs"].(int64)
	receipt := map[string]any{
		"requestId": body["requestId"], "createdAt": time.Now().UTC(),
		"requestSha256": runDigest(b), "attachmentSha256": hashes,
		"budgetMs": budget, "deadlineUnixMs": body["deadlineUnixMs"],
	}
	f, err := os.CreateTemp(dir, "run-*.tmp")
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(receipt); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), strings.TrimSuffix(f.Name(), ".tmp")+".json")
}

func runSubmitError(opts globalOpts, tracked bool, requestID string, err error) error {
	var httpErr *ipc.HTTPError
	var reported cliAlreadyReportedError
	if !tracked || errors.As(err, &httpErr) || errors.As(err, &reported) {
		return err
	}
	msg := fmt.Sprintf("SUBMIT_UNKNOWN: %v; inspect request %q with jobs get --request-id", err, requestID)
	return emitJSONErrorWithData(opts, msg, map[string]any{"requestId": requestID, "stage": "SUBMIT", "mayHaveSubmitted": true}, nil)
}
