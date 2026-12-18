package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"webllm-local-agent/internal/llm"
)

// DynamicMCPTool represents an MCP server tool auto-expanded into a first-class native tool
// with its exact JSON Schema and read-only annotation.
type DynamicMCPTool struct {
	ToolName     string // Provider-safe function name, e.g. "mcp__context7__query_docs"
	Server       string
	MCPTool      string
	Description  string
	InputSchema  json.RawMessage
	ReadOnlyHint bool
}

// SanitizeMCPFunctionName converts "<server>" + "<tool>" into a provider-compatible identifier
// matching ^[a-zA-Z0-9_-]{1,64}$ (compatible with OpenAI, Anthropic, and Gemini).
func SanitizeMCPFunctionName(server, tool string) string {
	clean := func(s string) string {
		var b strings.Builder
		for _, r := range strings.TrimSpace(s) {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
		return strings.Trim(b.String(), "_")
	}
	name := "mcp__" + clean(server) + "__" + clean(tool)
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

// ProviderRunConfig configures a native structured tool-calling run against an outbound llm.Provider.
type ProviderRunConfig struct {
	StepTimeout       time.Duration
	IdleTimeout       time.Duration
	RestrictRoot      bool
	Preset            string
	NonInteractive    bool
	OnOperation       func(turn, index int, op, digest, status string) error
	Provider          llm.Provider
	Model             string
	Room              string
	Actor             string
	Root              string
	SystemPrompt      string
	CompactionSummary string
	History           []llm.Message
	Prompt            string
	Images            []llm.ImageAttachment
	ExtraMCPTools     []DynamicMCPTool
	Mode              string // "ssh" | "sandbox"
	ReadOnly          bool
	AllowSubagent     bool
	SubagentDepth     int
	MaxTurns          int
	Shell             *ShellSession
	OnStep            func(step BridgeStepEvent)
	OnDelta           func(chunk string)
}

// ProviderRunner executes a true multi-turn structured tool-calling loop over any llm.Provider.
type ProviderRunner struct {
	ws    *Workspace
	hooks RoomHooks
}

func NewProviderRunner(ws *Workspace, hooks RoomHooks) *ProviderRunner {
	return &ProviderRunner{ws: ws, hooks: hooks}
}

func (r *Runner) buildTools(cfg RunConfig, mode string, extraMCP []DynamicMCPTool) ([]llm.ToolDef, map[string]DynamicMCPTool) {
	var tools []llm.ToolDef
	for _, d := range catalog {
		if r.available(d, cfg, mode, true, false) {
			tools = append(tools, llm.ToolDef{Name: d.NativeName, Description: d.Description, Parameters: d.nativeSchema()})
		}
	}
	mcpMap := make(map[string]DynamicMCPTool, len(extraMCP))
	for _, mt := range extraMCP {
		if strings.TrimSpace(mt.ToolName) == "" {
			mt.ToolName = SanitizeMCPFunctionName(mt.Server, mt.MCPTool)
		}
		d, _ := DescribeTool("mcp.call")
		if _, reserved := DescribeTool(mt.ToolName); reserved || mt.ToolName == "done" || !r.available(d, cfg, mode, true, mt.ReadOnlyHint) || mt.Server == "" || mt.MCPTool == "" {
			continue
		}
		if _, exists := mcpMap[mt.ToolName]; exists {
			continue
		}
		mcpMap[mt.ToolName] = mt
		desc := strings.TrimSpace(mt.Description)
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %s.%s", mt.Server, mt.MCPTool)
		} else {
			desc = fmt.Sprintf("[MCP %s.%s] %s", mt.Server, mt.MCPTool, desc)
		}
		tools = append(tools, llm.ToolDef{
			Name:        mt.ToolName,
			Description: desc,
			Parameters:  mt.InputSchema,
		})
	}
	return tools, mcpMap
}

// Run executes the multi-turn native tool-calling loop with multi-stage context compaction,
// overflow self-healing, streaming deltas, vision attachments, and auto-expanded MCP tools.
func (r *ProviderRunner) Run(ctx context.Context, cfg ProviderRunConfig) (RunResult, error) {
	if cfg.Provider == nil {
		return RunResult{}, errors.New("PROVIDER_REQUIRED: llm.Provider is nil")
	}
	if r.ws == nil {
		return RunResult{}, errors.New("INVALID_ARGS: workspace is required")
	}
	if !ValidPreset(cfg.Preset) {
		return RunResult{}, errors.New("INVALID_ARGS: invalid preset")
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = envIntPositive("WLA_MAX_TURNS", DefaultMaxTurns)
	}
	if maxTurns > HardMaxTurns {
		maxTurns = HardMaxTurns
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "ssh"
	}
	var shellSess *ShellSession
	if mode == "ssh" && (cfg.Preset == "" || cfg.Preset == "shell") {
		if cfg.Shell != nil {
			shellSess = cfg.Shell
		} else {
			startDir := strings.TrimSpace(cfg.Root)
			if startDir == "" {
				startDir = r.ws.Root
			}
			if sh, err := NewShellSession(startDir); err == nil {
				shellSess = sh
			} else if cfg.Preset == "shell" && !cfg.ReadOnly {
				return RunResult{}, err
			} else {
				mode = "sandbox"
			}
		}
	}

	bridge := NewRunner(nil, r.ws, r.hooks)
	if !cfg.AllowSubagent {
		bridge.hooks.SpawnSubagent = nil
	}
	if shellSess != nil {
		shellSess.configureTurn(cfg.StepTimeout, cfg.IdleTimeout, cfg.RestrictRoot, r.ws.Root)
	}
	runCfg := RunConfig{Preset: cfg.Preset, NonInteractive: cfg.NonInteractive, OnOperation: cfg.OnOperation, Root: cfg.Root, Room: cfg.Room, Actor: cfg.Actor, ReadOnly: cfg.ReadOnly, SubagentDepth: cfg.SubagentDepth, StepTimeout: cfg.StepTimeout, RestrictRoot: cfg.RestrictRoot}
	tools, mcpMap := bridge.buildTools(runCfg, mode, cfg.ExtraMCPTools)

	activeSummary := strings.TrimSpace(cfg.CompactionSummary)
	msgs := make([]llm.Message, 0, len(cfg.History)+2)
	if activeSummary != "" {
		msgs = append(msgs, FormatCompactionBoundaryMessage(activeSummary))
	}
	msgs = append(msgs, cfg.History...)
	msgs = append(msgs, llm.Message{
		Role:    "user",
		Content: strings.TrimSpace(cfg.Prompt),
		Images:  cfg.Images,
	})

	var res RunResult
	res.Slot = "provider:" + cfg.Provider.ID()
	res.Usage = &llm.Usage{}
	if shellSess != nil {
		res.CWD = shellSess.CWD()
		res.Shell = shellSess.Kind()
	}
	if r.ws != nil && r.ws.Checkpoint != nil {
		defer r.ws.Checkpoint.FinalizeShellCapture(context.Background())
	}

	emitStep := func(step BridgeStepEvent) {
		res.Steps = append(res.Steps, step)
		if cfg.OnStep != nil {
			cfg.OnStep(step)
		}
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = cfg.Provider.DefaultModel()
	}
	budget := ComputeCompactionBudget(cfg.Provider.ContextWindow(model))

	compactInLoop := func(forceAggressive bool) bool {
		// Stage 1: Zero-cost Micro-Compaction (prune old tool outputs while keeping recent ones verbatim).
		keepTools := 4
		maxToolChars := 1200
		if forceAggressive {
			keepTools = 2
			maxToolChars = 500
		}
		prunedMsgs, prunedCount := PruneOldToolOutputs(msgs, keepTools, maxToolChars)
		if prunedCount > 0 {
			msgs = prunedMsgs
			emitStep(BridgeStepEvent{
				Kind:    "notice",
				Op:      "context.micro_compact",
				Command: fmt.Sprintf("pruned %d old tool output(s)", prunedCount),
				OK:      true,
				Output:  fmt.Sprintf("Micro-compaction folded %d older tool result(s) to stay within %d-token context window.", prunedCount, budget.ContextWindow),
			})
		}
		est := EstimateMessagesTokens(cfg.SystemPrompt, msgs)
		if !forceAggressive && est < budget.FullCompactTrigger {
			return prunedCount > 0
		}

		// Stage 2: Structured incremental summarization preserving atomic tool_call/tool groups & recent tail.
		keepBudget := budget.KeepRecentTokens
		if forceAggressive {
			keepBudget = keepBudget / 2
		}
		// Skip existing boundary message when splitting so it merges cleanly via activeSummary.
		splitTarget := msgs
		if activeSummary != "" && len(splitTarget) > 0 && strings.HasPrefix(splitTarget[0].Content, "[Compacted Earlier Conversation Summary") {
			splitTarget = splitTarget[1:]
		}
		older, recent := SplitMessagesForCompaction(splitTarget, keepBudget)
		if len(older) == 0 {
			return prunedCount > 0
		}
		newSummary, usedLLM := SummarizeForCompaction(ctx, cfg.Provider, model, activeSummary, older, r.ws.Root)
		activeSummary = newSummary
		res.CompactionSummary = activeSummary
		res.Compacted = true

		rebuilt := make([]llm.Message, 0, len(recent)+1)
		rebuilt = append(rebuilt, FormatCompactionBoundaryMessage(activeSummary))
		rebuilt = append(rebuilt, recent...)
		msgs = rebuilt

		modeLabel := "LLM structured summary"
		if !usedLLM {
			modeLabel = "deterministic structured extraction"
		}
		emitStep(BridgeStepEvent{
			Kind:    "notice",
			Op:      "context.compact",
			Command: fmt.Sprintf("compacted %d older message(s)", len(older)),
			OK:      true,
			Output:  fmt.Sprintf("Compacted %d older message(s) via %s while keeping %d recent message(s) verbatim (est. %d / %d tokens).", len(older), modeLabel, len(recent), EstimateMessagesTokens(cfg.SystemPrompt, msgs), budget.ContextWindow),
		})
		return true
	}

	for turn := 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Turns = turn

		// Proactive multi-stage budget check BEFORE calling the model.
		if est := EstimateMessagesTokens(cfg.SystemPrompt, msgs); est >= budget.MicroPruneTrigger {
			compactInLoop(false)
		}

		chatResp, err := cfg.Provider.Chat(ctx, llm.ChatRequest{
			Model:    model,
			System:   cfg.SystemPrompt,
			Messages: msgs,
			Tools:    tools,
			OnDelta:  cfg.OnDelta,
		})
		// Stage 3: Reactive overflow recovery if provider still rejects prompt length.
		if err != nil && llm.IsContextOverflowError(err) {
			if compactInLoop(true) {
				chatResp, err = cfg.Provider.Chat(ctx, llm.ChatRequest{
					Model:    model,
					System:   cfg.SystemPrompt,
					Messages: msgs,
					Tools:    tools,
					OnDelta:  cfg.OnDelta,
				})
			}
		}
		if err != nil {
			return res, err
		}
		res.Usage.Add(chatResp.Usage)
		res.LastReply = chatResp.Content
		if chatResp.Model != "" {
			res.Model = chatResp.Model
		}
		// A length stop can leave both text and tool arguments incomplete.
		switch strings.ToLower(strings.TrimSpace(chatResp.StopReason)) {
		case "length", "max_tokens", "max_output_tokens":
			return res, fmt.Errorf("PROVIDER_OUTPUT_TRUNCATED: provider reached its output limit (%s)", chatResp.StopReason)
		}

		if len(chatResp.ToolCalls) == 0 {
			res.Summary = strings.TrimSpace(chatResp.Content)
			emitStep(BridgeStepEvent{Kind: "reply", OK: true, Output: res.Summary})
			return res, nil
		}

		msgs = append(msgs, llm.Message{
			Role:      "assistant",
			Content:   chatResp.Content,
			ToolCalls: chatResp.ToolCalls,
		})

		cmds, parseErr := decodeNative(chatResp.ToolCalls, mcpMap, cfg)
		if parseErr == nil {
			parseErr = bridge.checkBatch(cmds, runCfg, mode, shellSess, true)
		}
		var results []OpResult
		if parseErr == nil {
			results, err = bridge.runBatch(ctx, res.Slot, runCfg, mode, shellSess, cmds, turn, &res, emitStep)
			if err != nil {
				return res, err
			}
		}
		for i, call := range chatResp.ToolCalls {
			var result OpResult
			if parseErr != nil {
				result = OpResult{Op: call.Name, Status: "not_started", ErrorCode: "INVALID_CMD", Error: parseErr.Error()}
			} else {
				result = results[i]
			}
			out := strings.TrimPrefix(FormatResults([]OpResult{result}, MaxResultChars), "@@RESULT ")
			msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: call.ID, Name: call.Name, Content: out})
		}

		if turn == maxTurns-1 {
			msgs = append(msgs, llm.Message{
				Role:    "user",
				Content: fmt.Sprintf("[Notice: Turn %d/%d is your FINAL turn. Do not call more tools; provide your final answer now.]", maxTurns, maxTurns),
			})
		}
	}

	return res, fmt.Errorf("MAX_TURNS_REACHED: paused after %d consecutive auto-turns; send a follow-up message to continue", maxTurns)
}

func decodeNative(calls []llm.ToolCall, mcp map[string]DynamicMCPTool, cfg ProviderRunConfig) ([]Command, error) {
	if len(calls) > MaxBatchOpsPerTurn {
		return nil, batchSizeError()
	}
	cmds := make([]Command, len(calls))
	for i, call := range calls {
		if mt, ok := mcp[call.Name]; ok {
			if _, err := jsonObject([]byte(call.Arguments)); err != nil {
				return nil, fmt.Errorf("command %d: %w", i+1, err)
			}
			cmds[i] = Command{Op: "mcp.call", Server: mt.Server, Tool: mt.MCPTool, Content: call.Arguments, readOnlyMCP: mt.ReadOnlyHint}
			continue
		}
		if name, ok := DescribeTool(call.Name); !ok || name.NativeName != call.Name {
			return nil, fmt.Errorf("unknown native tool at command %d", i+1)
		}
		c, err := decodeTool(call.Name, []byte(call.Arguments))
		if err != nil {
			return nil, fmt.Errorf("command %d: %w", i+1, err)
		}
		if c.Op == "subagent.spawn" {
			c.Provider = cfg.Provider.ID()
			c.Model = cfg.Model
		}
		cmds[i] = c
	}
	return cmds, nil
}
