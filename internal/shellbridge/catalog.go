package shellbridge

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ToolDefinition describes the canonical JSON command. Native names and argument
// spellings are adapter details; both routes produce the same Command.
type ToolDefinition struct {
	Name           string          `json:"name"`
	NativeName     string          `json:"nativeName,omitempty"`
	Description    string          `json:"description"`
	Permission     string          `json:"permission"`
	SideEffect     bool            `json:"sideEffect"`
	Backends       []string        `json:"backends"`
	InputSchema    schema          `json:"inputSchema"`
	OutputSchema   schema          `json:"outputSchema"`
	Example        json.RawMessage `json:"example"`
	MaxResultBytes int             `json:"maxResultBytes"`
	TimeoutSeconds int             `json:"timeoutSeconds"` // zero inherits the job deadline
}

type schema map[string]any

func objectSchema(fields string) schema {
	props := schema{}
	var required []string
	for _, field := range strings.Fields(fields) {
		name := strings.TrimSuffix(field, "!")
		if name != field {
			required = append(required, name)
		}
		s := schema{"type": "string"}
		switch name {
		case "files":
			s = schema{"type": "array", "items": objectSchema("path! startLine endLine offset"), "minItems": 1, "maxItems": MaxBatchOpsPerTurn}
		case "mentions":
			s = schema{"type": "array", "items": schema{"type": "string"}}
		case "readOnly", "sinceCursor", "wait", "overwrite", "valid", "truncated", "recycled", "attached", "partialLine":
			s = schema{"type": "boolean"}
		case "startLine", "endLine", "maxTokens", "timeoutSec", "idleTimeoutSec", "limit", "maxTurns", "offset", "contextLines":
			s = schema{"type": "integer", "minimum": 1}
			switch name {
			case "offset":
				s["minimum"] = 0
			case "contextLines":
				s["minimum"], s["maximum"] = 0, 10
			case "timeoutSec", "idleTimeoutSec":
				s["maximum"] = 86400
			case "maxTurns":
				s["maximum"] = HardSubagentMaxTurn
			case "limit":
				s["maximum"] = MaxListEntries
			}
		case "size", "bytes", "exitCode", "elapsedMs", "appended", "nextOffset", "nextLine":
			s = schema{"type": "integer"}
		case "entries", "hits", "matches", "ranges":
			s = schema{"type": "array"}
		case "posted", "roomContext":
			s = schema{}
		case "isolate":
			s["enum"] = []string{"none", "worktree"}
		}
		props[name] = s
	}
	obj := schema{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		obj["required"] = required
	}
	return obj
}

func tool(name, native, permission, description, args, output, example string) ToolDefinition {
	d := ToolDefinition{Name: name, NativeName: native, Permission: permission, Description: description,
		SideEffect: permission != "read" && permission != "lookup", Backends: []string{"web"},
		InputSchema: objectSchema(args), OutputSchema: objectSchema(output), MaxResultBytes: MaxResultChars,
		Example: json.RawMessage(`{"op":"` + name + `",` + example + `}`)}
	delete(d.OutputSchema, "additionalProperties")
	if native != "" {
		d.Backends = append(d.Backends, "native")
	}
	if permission == "read" {
		d.Backends = append(d.Backends, "cli")
		d.TimeoutSeconds = 30
	}
	if name == "sh" {
		d.TimeoutSeconds = int(DefaultShellTimeout.Seconds())
	}
	if name == "search" {
		d.InputSchema["properties"].(schema)["limit"].(schema)["maximum"] = MaxSearchHits
	}
	if name == "read" {
		d.OutputSchema["properties"].(schema)["endLine"].(schema)["minimum"] = 0
	}
	return d
}

var catalog = []ToolDefinition{
	tool("list", "list_files", "read", "List directory entries.", "path limit offset", "path entries truncated nextOffset", `"path":"."`),
	tool("stat", "stat_file", "read", "Inspect file metadata.", "path!", "path size type mtime", `"path":"README.md"`),
	tool("read", "read_file", "read", "Read UTF-8 lines (one-based, inclusive). Resume at nextLine with offset=nextOffset (bytes within that line, default 0).", "path! startLine endLine offset", "path size content startLine endLine offset truncated nextLine nextOffset partialLine", `"path":"README.md","startLine":1,"endLine":80`),
	tool("read_many", "read_files", "read", "Read up to ten ranges. Resume each at nextLine with offset=nextOffset (bytes, default 0).", "files!", "ranges truncated", `"files":[{"path":"README.md","startLine":1,"endLine":8}]`),
	tool("glob", "glob_files", "read", "Match relative file paths; ** spans directories.", "pattern! path limit offset", "path pattern matches truncated nextOffset", `"pattern":"**/*.go"`),
	tool("search", "search_files", "read", "Search Go regex with up to ten context lines per side.", "pattern! path contextLines limit offset", "path pattern hits truncated nextOffset", `"pattern":"TODO","contextLines":2`),
	tool("patch.preview", "preview_patch", "read", "Check a unique edit and preview the diff without writing.", "path! old! new!", "path valid diff bytes truncated", `"path":"README.md","old":"Overview","new":"Introduction"`),
	tool("patch.check", "check_patch", "read", "Check a unique edit without writing.", "path! old! new!", "path valid bytes", `"path":"README.md","old":"Overview","new":"Introduction"`),
	tool("write", "write_file", "edit", "Atomically create or overwrite a file.", "path! content!", "path bytes backup", `"path":"notes.md","content":"notes"`),
	tool("append", "append_file", "edit", "Append text to a file.", "path! content!", "path bytes appended backup", `"path":"notes.md","content":"more"`),
	tool("edit", "edit_file", "edit", "Replace a unique substring.", "path! old! new!", "path bytes backup", `"path":"notes.md","old":"notes","new":"plan"`),
	tool("move", "move_file", "edit", "Rename within workspace.", "from! to!", "from to", `"from":"notes.md","to":"plan.md"`),
	tool("recycle", "recycle_file", "edit", "Move to the OS Recycle Bin.", "path!", "path recycled", `"path":"notes.md"`),
	tool("sh", "shell", "shell", "Run a host command with recycle-only guard.", "script! timeoutSec idleTimeoutSec", "command shell cwd exitCode stdout stderr elapsedMs truncated", `"script":"pwd"`),
	tool("skill.read", "read_skill", "lookup", "Read a registered skill manual.", "name!", "name path content", `"name":"webllm-bridge"`),
	tool("plugin.tool", "run_tool", "external", "Run a registered plugin with a JSON object string.", "name! content", "name output", `"name":"format","content":"{}"`),
	tool("mcp.call", "mcp_call", "external", "Call an MCP server tool with a JSON object string.", "server! tool! content", "target output", `"server":"docs","tool":"lookup","content":"{}"`),
	tool("subagent.spawn", "spawn_subagent", "delegate", "Delegate an independent task.", "task! role readOnly isolate maxTurns provider model", "id role status summary", `"role":"reviewer","task":"Inspect tests"`),
	tool("upload_to_sandbox", "", "transfer", "Attach a host file to the next browser turn.", "path!", "path filename bytes attached", `"path":"notes.md"`),
	tool("save_from_sandbox", "", "transfer", "Save a browser artifact.", "destPath! name url overwrite", "destPath bytes sha256 source filename backup", `"destPath":"notes.md"`),
	tool("room.context", "", "lookup", "Read conference room context.", "sinceCursor maxTokens", "", `"sinceCursor":true`),
	tool("room.post", "", "external", "Post to the conference room.", "message! mentions status", "posted", `"message":"Ready for review"`),
	tool("task.dispatch", "", "delegate", "Dispatch a task to an enabled backend.", "prompt! target backend title wait", "mode target backend exitCode", `"target":"leader","prompt":"Inspect tests"`),
}

func DescribeTool(name string) (ToolDefinition, bool) {
	for _, d := range catalog {
		if d.Name == name || name != "" && d.NativeName == name {
			return d, true
		}
	}
	return ToolDefinition{}, false
}

func ValidPreset(preset string) bool {
	switch preset {
	case "", "ask", "review", "edit", "shell":
		return true
	}
	return false
}

func (d ToolDefinition) allowed(preset string) bool {
	switch preset {
	case "":
		return true
	case "review":
		return d.Permission == "read"
	case "edit":
		return d.Permission == "read" || d.Permission == "edit"
	case "shell":
		return d.Permission == "read" || d.Permission == "edit" || d.Permission == "shell"
	}
	return false
}

func ToolNames(preset string) []string {
	names := []string{}
	for _, d := range catalog {
		if d.allowed(preset) {
			names = append(names, d.Name)
		}
	}
	return names
}

func (r *Runner) available(d ToolDefinition, cfg RunConfig, mode string, native, readOnlyMCP bool) bool {
	if !d.allowed(cfg.Preset) || native && d.NativeName == "" {
		return false
	}
	if cfg.ReadOnly && d.SideEffect && !readOnlyMCP && d.Name != "subagent.spawn" && !(cfg.Preset == "" && d.Name == "sh" && r.hooks.Authorize != nil) {
		return false
	}
	switch d.Name {
	case "sh":
		return mode == "ssh"
	case "skill.read":
		return r.hooks.ReadSkill != nil
	case "plugin.tool":
		return r.hooks.RunTool != nil
	case "mcp.call":
		return r.hooks.CallMCP != nil
	case "subagent.spawn":
		return cfg.SubagentDepth < MaxSubagentDepth && r.hooks.SpawnSubagent != nil
	case "room.context":
		return r.hooks.Context != nil
	case "room.post":
		return r.hooks.Post != nil
	case "task.dispatch":
		return cfg.AllowDispatch && r.hooks.Dispatch != nil
	case "upload_to_sandbox", "save_from_sandbox":
		return r.ext != nil
	}
	return true
}

func toolPrompt(task string, allow func(ToolDefinition) bool) string {
	var b strings.Builder
	b.WriteString("## WebNeon Bridge Protocol\n\n")
	sh, _ := DescribeTool("sh")
	if !allow(sh) {
		b.WriteString("You do NOT have local shell access.\n")
	}
	fmt.Fprintf(&b, "Use only the following tools. Emit 1 to %d directives per turn, then wait for @@RESULT. Workspace paths are relative.\n", MaxBatchOpsPerTurn)
	for _, d := range catalog {
		if allow(d) {
			fmt.Fprintf(&b, "- %s `@@BRIDGE %s`\n", d.Description, d.Example)
		}
	}
	b.WriteString("Finish naturally or with @@DONE <summary> as the last directive.\n\n## Task\n\n")
	return b.String() + strings.TrimSpace(task) + "\n"
}

// Native providers retain their established wire names for shell and JSON arguments.
func (d ToolDefinition) nativeSchema() json.RawMessage {
	raw, _ := json.Marshal(d.InputSchema)
	s := string(raw)
	for alias, key := range argAliases(d.Name) {
		if alias == "command" || alias == "argsJson" {
			s = strings.ReplaceAll(s, `"`+key+`"`, `"`+alias+`"`)
		}
	}
	return json.RawMessage(s)
}

func argAliases(op string) map[string]string {
	switch op {
	case "sh":
		return map[string]string{"command": "script"}
	case "plugin.tool", "mcp.call":
		return map[string]string{"argsJson": "content"}
	case "subagent.spawn":
		return map[string]string{"prompt": "task"}
	case "save_from_sandbox":
		return map[string]string{"path": "destPath"}
	case "search":
		return map[string]string{"context": "contextLines"}
	}
	return nil
}

func (d ToolDefinition) offline() bool { return slices.Contains(d.Backends, "cli") }
