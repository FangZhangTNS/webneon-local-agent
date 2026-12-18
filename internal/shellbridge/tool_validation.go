package shellbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type FileRange struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine,omitempty"`
	EndLine   int    `json:"endLine,omitempty"`
	Offset    int    `json:"offset,omitempty"`
}

func batchSizeError() error { return fmt.Errorf("expected 1 to %d commands", MaxBatchOpsPerTurn) }

// Reject duplicate keys before any adapter can silently replace an earlier value.
func jsonObject(raw []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	args := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok || args[key] != nil {
			return nil, fmt.Errorf("invalid or duplicate field %q", key)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		args[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON")
	}
	return args, nil
}

func decodeBatch(raw []byte) ([]Command, error) {
	raw = bytes.TrimSpace(raw)
	var items []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, jsonSyntaxError(err)
		}
	} else {
		if !json.Valid(raw) {
			var v json.RawMessage
			return nil, jsonSyntaxError(json.Unmarshal(raw, &v))
		}
		items = []json.RawMessage{raw}
	}
	if len(items) == 0 || len(items) > MaxBatchOpsPerTurn {
		return nil, batchSizeError()
	}
	cmds := make([]Command, len(items))
	for i, item := range items {
		cmd, err := decodeTool("", item)
		if err != nil {
			return nil, fmt.Errorf("command %d: %w", i+1, err)
		}
		cmds[i] = cmd
	}
	return cmds, nil
}

func jsonSyntaxError(err error) error {
	if err != nil && strings.Contains(err.Error(), "unexpected end of JSON input") {
		return errIncomplete
	}
	return err
}

func decodeTool(name string, raw []byte) (Command, error) {
	args, err := jsonObject(raw)
	if err != nil {
		return Command{}, err
	}
	if name == "" {
		if err := json.Unmarshal(args["op"], &name); err != nil || name == "" {
			return Command{}, errors.New("op is required")
		}
		delete(args, "op")
	}
	d, ok := DescribeTool(name)
	if name == "done" {
		d.Name = "done"
		d.InputSchema = objectSchema("summary")
	} else if !ok {
		return Command{}, fmt.Errorf("unknown tool %q", truncateUTF8Bytes(name, 64))
	}
	for alias, key := range argAliases(d.Name) {
		if v, ok := args[alias]; ok {
			if _, exists := args[key]; exists {
				return Command{}, fmt.Errorf("conflicting fields %s and %s", alias, key)
			}
			args[key] = v
			delete(args, alias)
		}
	}
	if d.Name == "mcp.call" && args["name"] != nil {
		if args["server"] != nil || args["tool"] != nil {
			return Command{}, errors.New("use name or server/tool")
		}
		d.InputSchema = objectSchema("name! content")
	}
	if err := validateObject(args, d.InputSchema); err != nil {
		return Command{}, fmt.Errorf("%s: %w", d.Name, err)
	}
	data, err := json.Marshal(args)
	if err != nil {
		return Command{}, err
	}
	cmd := Command{Op: d.Name}
	if err = json.Unmarshal(data, &cmd); err != nil {
		return Command{}, err
	}
	return cmd, nil
}

// Use the declared input schema for field presence, types and bounds. Nested
// file ranges are checked before decoding into Go structs (case-sensitive keys).
func validateObject(args map[string]json.RawMessage, spec schema) error {
	props, _ := spec["properties"].(schema)
	required, _ := spec["required"].([]string)
	for _, key := range required {
		if args[key] == nil {
			return fmt.Errorf("missing %s", key)
		}
	}
	for key, v := range args {
		field, ok := props[key].(schema)
		if !ok {
			return fmt.Errorf("unknown field %q", truncateUTF8Bytes(key, 60))
		}
		if string(v) == "null" {
			return fmt.Errorf("%s cannot be null", key)
		}
		switch field["type"] {
		case "string":
			var s string
			if json.Unmarshal(v, &s) != nil {
				return fmt.Errorf("%s must be a string", key)
			}
			if slices.Contains(required, key) && key != "new" && key != "content" && (s == "" || key != "old" && strings.TrimSpace(s) == "") {
				return fmt.Errorf("empty %s", key)
			}
			if enum, ok := field["enum"].([]string); ok && !slices.Contains(enum, s) {
				return fmt.Errorf("invalid %s", key)
			}
		case "integer":
			var n int
			lo, _ := field["minimum"].(int)
			hi, _ := field["maximum"].(int)
			if json.Unmarshal(v, &n) != nil || n < lo || hi > 0 && n > hi {
				return fmt.Errorf("invalid %s", key)
			}
		case "array":
			var items []json.RawMessage
			lo, _ := field["minItems"].(int)
			hi, _ := field["maxItems"].(int)
			if json.Unmarshal(v, &items) != nil || len(items) < lo || hi > 0 && len(items) > hi {
				return fmt.Errorf("invalid %s", key)
			}
			for i, item := range items {
				if key == "files" {
					obj, err := jsonObject(item)
					if err == nil {
						err = validateObject(obj, field["items"].(schema))
					}
					if err != nil {
						return fmt.Errorf("files[%d]: %w", i, err)
					}
				} else if len(item) == 0 || item[0] != '"' {
					return fmt.Errorf("invalid %s item", key)
				}
			}
		}
	}
	return nil
}

func validateCommands(cmds []Command) error {
	if len(cmds) > MaxBatchOpsPerTurn {
		return batchSizeError()
	}
	for i, c := range cmds {
		if c.Op == "done" && i != len(cmds)-1 {
			return errors.New("done must be the last command")
		}
		if err := validateValues(c); err != nil {
			return fmt.Errorf("command %d (%s): %w", i+1, c.Op, err)
		}
	}
	return nil
}

func validateValues(c Command) error {
	if c.EndLine > 0 && c.StartLine > c.EndLine {
		return errors.New("startLine exceeds endLine")
	}
	for _, f := range c.Files {
		if f.EndLine > 0 && f.StartLine > f.EndLine {
			return errors.New("startLine exceeds endLine")
		}
	}
	if len(c.Content) > MaxWriteBytes || len(c.New) > MaxWriteBytes || len(c.Old) > MaxWriteBytes {
		return errors.New("input exceeds 1 MiB")
	}
	switch c.Op {
	case "search":
		_, err := regexp.Compile(strings.TrimSpace(c.Pattern))
		return err
	case "glob":
		return validateGlob(c.Pattern)
	case "sh":
		if len(c.Script) > MaxShellScriptBytes || c.TimeoutSec > 86400 || c.IdleTimeoutSec > 86400 || strings.ContainsRune(c.Script, 0) {
			return errors.New("invalid shell payload or timeout")
		}
		if reason := checkDestructiveCommand(c.Script); reason != "" {
			return errors.New(reason)
		}
	case "plugin.tool", "mcp.call":
		if c.Content != "" {
			if _, err := jsonObject([]byte(c.Content)); err != nil {
				return fmt.Errorf("invalid JSON arguments: %w", err)
			}
		}
		if c.Op == "mcp.call" && c.Server == "" && !strings.Contains(strings.Trim(c.Name, "."), ".") {
			return errors.New("expected server.tool")
		}
	case "subagent.spawn":
		if strings.TrimSpace(c.Task) == "" && strings.TrimSpace(c.Prompt) == "" {
			return errors.New("task is required")
		}
	}
	return nil
}

// Missing inputs can be created by an earlier command. Validate the nearest
// existing ancestor now and resolve the complete path again at execution time.
func (w *Workspace) checkPath(path string, mutation bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "."
	}
	if !filepath.IsLocal(path) || strings.ContainsAny(path, ":\x00") {
		return errors.New("PATH_OUTSIDE_ROOT: expected a relative workspace path")
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." || isProtectedSegment(strings.TrimRight(part, " .")) {
			return errors.New("PATH_OUTSIDE_ROOT: protected or parent path")
		}
	}
	for {
		_, rel, err := w.Resolve(path, true)
		if err == nil {
			if mutation && rel == "." {
				return errors.New("PATH_OUTSIDE_ROOT: workspace root is not a mutation target")
			}
			return nil
		}
		var oe *OpError
		if !errors.As(err, &oe) || oe.Code != "NOT_FOUND" || path == "." {
			return err
		}
		if _, err := os.Lstat(filepath.Join(w.Root, path)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unresolved path or symlink")
		}
		path = filepath.Dir(path)
		mutation = false
	}
}

func (w *Workspace) checkPaths(c Command) error {
	switch c.Op {
	case "move":
		if err := w.checkPath(c.From, true); err != nil {
			return err
		}
		_, _, err := w.Resolve(c.To, false)
		if err != nil {
			return err
		}
		return w.checkPath(c.To, true)
	case "write", "append":
		if err := w.checkPath(c.Path, true); err != nil {
			return err
		}
		_, _, err := w.Resolve(c.Path, false)
		return err
	case "edit", "recycle":
		return w.checkPath(c.Path, true)
	case "list", "read", "stat", "glob", "search", "patch.preview", "patch.check":
		return w.checkPath(c.Path, false)
	case "read_many":
		for _, f := range c.Files {
			if err := w.checkPath(f.Path, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateTools performs offline protocol and workspace checks, without asking
// for approval, contacting providers or exposing argument values in the result.
func (w *Workspace) ValidateTools(raw []byte, preset string) ([]string, error) {
	if !ValidPreset(preset) {
		return nil, errors.New("invalid preset")
	}
	raw = bytes.TrimSpace(raw)
	var cmds []Command
	var err error
	if bytes.HasPrefix(raw, []byte("@@")) {
		cmds, err = extractCommands(string(raw), true)
	} else {
		cmds, err = decodeBatch(raw)
	}
	if err != nil {
		return nil, err
	}
	if len(cmds) == 0 {
		return nil, batchSizeError()
	}
	if err := validateCommands(cmds); err != nil {
		return nil, err
	}
	names := make([]string, len(cmds))
	for i, c := range cmds {
		d, ok := DescribeTool(c.Op)
		if c.Op != "done" && (!ok || !d.allowed(preset)) {
			return nil, fmt.Errorf("command %d: %s is not permitted", i+1, c.Op)
		}
		if err := w.checkPaths(c); err != nil {
			return nil, fmt.Errorf("command %d: %w", i+1, err)
		}
		names[i] = c.Op
	}
	return names, nil
}

// CallTool is deliberately limited to offline workspace inspection. Mutations
// and host execution require a server session with its own approval policy.
func (w *Workspace) CallTool(ctx context.Context, preset, name string, raw []byte) (OpResult, error) {
	d, ok := DescribeTool(name)
	if !ok || !d.offline() || !d.allowed(preset) {
		return OpResult{}, errors.New("TOOL_DENIED: offline calls require a permitted read-only tool")
	}
	c, err := decodeTool(name, raw)
	if err != nil {
		return OpResult{}, err
	}
	if err := validateValues(c); err != nil {
		return OpResult{}, err
	}
	if err := w.checkPaths(c); err != nil {
		return OpResult{}, err
	}
	r := NewRunner(nil, w, RoomHooks{})
	result := r.runOp(ctx, "", RunConfig{Preset: preset, ReadOnly: true}, "sandbox", nil, c, 1, 1)
	if !result.OK {
		return result, fmt.Errorf("%s: %s", result.ErrorCode, result.Error)
	}
	return result, nil
}
