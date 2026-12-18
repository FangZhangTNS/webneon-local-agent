package shellbridge

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"webllm-local-agent/internal/llm"
)

// CompactionBudget defines model-aware token thresholds for multi-stage compaction.
type CompactionBudget struct {
	ContextWindow       int
	ReserveOutputTokens int
	MicroPruneTrigger   int
	FullCompactTrigger  int
	KeepRecentTokens    int
}

// ComputeCompactionBudget derives safe, model-aware compaction thresholds from a model's context window.
func ComputeCompactionBudget(contextWindow int) CompactionBudget {
	if contextWindow < 8192 {
		contextWindow = 32768
	}
	reserve := 16384
	if contextWindow/5 < reserve {
		reserve = contextWindow / 5
	}
	if reserve < 2048 {
		reserve = 2048
	}
	eightyPct := (contextWindow * 80) / 100
	fullTrigger := contextWindow - reserve
	if eightyPct < fullTrigger {
		fullTrigger = eightyPct
	}
	if fullTrigger < 4096 {
		fullTrigger = contextWindow * 70 / 100
	}
	microTrigger := (fullTrigger * 82) / 100
	keepRecent := (contextWindow * 18) / 100
	if keepRecent > 28000 {
		keepRecent = 28000
	}
	if keepRecent < 2048 {
		keepRecent = 2048
	}
	return CompactionBudget{
		ContextWindow:       contextWindow,
		ReserveOutputTokens: reserve,
		MicroPruneTrigger:   microTrigger,
		FullCompactTrigger:  fullTrigger,
		KeepRecentTokens:    keepRecent,
	}
}

// EstimateTextTokens estimates token count for mixed English/CJK/code text conservatively.
func EstimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	// ~3.5 ASCII chars per token, ~1.5 CJK/non-ASCII chars per token.
	toks := (ascii*10+34)/35 + (nonASCII*2+2)/3
	if toks < 1 {
		return 1
	}
	return toks
}

// EstimateMessageTokens estimates token overhead for one llm.Message (text + tool calls + image overhead).
func EstimateMessageTokens(m llm.Message) int {
	toks := 8 + EstimateTextTokens(m.Content) + EstimateTextTokens(m.Name)
	for _, tc := range m.ToolCalls {
		toks += 12 + EstimateTextTokens(tc.Name) + EstimateTextTokens(tc.Arguments)
	}
	// Vision images consume ~1000-1600 tokens each depending on resolution.
	toks += len(m.Images) * 1200
	return toks
}

// EstimateMessagesTokens returns total estimated tokens across system prompt + conversation messages.
func EstimateMessagesTokens(system string, msgs []llm.Message) int {
	total := EstimateTextTokens(system)
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}

// PruneOldToolOutputs performs Stage 1 Micro-Compaction: keeps the most recent keepLastToolMsgs
// tool results verbatim and folds older oversized tool results into compact head+tail summaries
// without altering message roles or tool_call_id pairings (zero LLM calls).
func PruneOldToolOutputs(msgs []llm.Message, keepLastToolMsgs int, maxOldChars int) ([]llm.Message, int) {
	if keepLastToolMsgs < 1 {
		keepLastToolMsgs = 4
	}
	if maxOldChars < 300 {
		maxOldChars = 1200
	}
	var toolIndices []int
	for i, m := range msgs {
		if m.Role == "tool" {
			toolIndices = append(toolIndices, i)
		}
	}
	if len(toolIndices) <= keepLastToolMsgs {
		return msgs, 0
	}
	pruneCutoff := len(toolIndices) - keepLastToolMsgs
	pruneSet := make(map[int]bool, pruneCutoff)
	for _, idx := range toolIndices[:pruneCutoff] {
		pruneSet[idx] = true
	}

	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	pruned := 0
	for i := range out {
		if !pruneSet[i] {
			continue
		}
		orig := out[i].Content
		if len(orig) <= maxOldChars || strings.HasPrefix(orig, "[pruned tool output:") {
			continue
		}
		head := truncateUTF8Bytes(orig, 420)
		tail := tailUTF8Bytes(orig, 240)
		toolLabel := out[i].Name
		if toolLabel == "" {
			toolLabel = "tool"
		}
		out[i].Content = fmt.Sprintf("[pruned tool output: %s, %d bytes omitted for context budget]\n--- head ---\n%s\n--- tail ---\n%s",
			toolLabel, len(orig), strings.TrimSpace(head), strings.TrimSpace(tail))
		pruned++
	}
	return out, pruned
}

func tailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// groupAtomicTurns groups messages into indivisible blocks so compaction NEVER splits an
// assistant message with ToolCalls away from its corresponding tool result messages.
func groupAtomicTurns(msgs []llm.Message) [][]llm.Message {
	var groups [][]llm.Message
	for i := 0; i < len(msgs); {
		m := msgs[i]
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			j := i + 1
			for j < len(msgs) && msgs[j].Role == "tool" {
				j++
			}
			groups = append(groups, msgs[i:j])
			i = j
			continue
		}
		groups = append(groups, msgs[i:i+1])
		i++
	}
	return groups
}

// SplitMessagesForCompaction splits msgs into (olderToSummarize, recentKept) while:
//  1. Never splitting an assistant(toolCalls) + tool(results) atomic group;
//  2. Always keeping at least the most recent user turn (and any subsequent tool chain);
//  3. Filling recentKept up to keepRecentTokens from the tail.
func SplitMessagesForCompaction(msgs []llm.Message, keepRecentTokens int) (older []llm.Message, recent []llm.Message) {
	groups := groupAtomicTurns(msgs)
	if len(groups) <= 2 {
		return nil, msgs
	}
	if keepRecentTokens <= 0 {
		keepRecentTokens = 8000
	}

	groupTokens := func(g []llm.Message) int {
		sum := 0
		for _, m := range g {
			sum += EstimateMessageTokens(m)
		}
		return sum
	}

	// Find split group index from tail while keeping recent within budget and preserving
	// atomic assistant(toolCalls)+tool(results) groups.
	// Note: because the caller prepends a user-role compaction summary boundary before `recent`,
	// splitting mid-tool-loop (even when the only user message is at groups[0]) is valid and
	// prevents infinite context-overflow loops during long single-turn tool chains.
	keptToks := 0
	splitIdx := len(groups)
	for idx := len(groups) - 1; idx >= 0; idx-- {
		g := groups[idx]
		gt := groupTokens(g)
		if splitIdx < len(groups) && keptToks+gt > keepRecentTokens {
			break
		}
		keptToks += gt
		splitIdx = idx
		// Ensure we leave at least 1 older group to summarize unless everything is tiny.
		if splitIdx == 1 {
			break
		}
	}
	if splitIdx <= 0 {
		return nil, msgs
	}
	for i := 0; i < splitIdx; i++ {
		older = append(older, groups[i]...)
	}
	for i := splitIdx; i < len(groups); i++ {
		recent = append(recent, groups[i]...)
	}
	return older, recent
}

const structuredCompactionSystemPrompt = `You are a context compaction engine for a coding agent.
Produce a concise, high-signal, factual continuation summary so the agent can seamlessly continue work without access to the compacted messages.
Do NOT invent facts. Preserve exact file paths, symbol names, commands, test results, error messages, and user constraints.
Stick strictly to this Markdown structure:

## Goal
- Current user objective(s) and definition of done.

## Constraints & Decisions
- Explicit user rules, architectural choices, and rejected approaches.

## Progress & Completed Work
- What is already implemented and verified.

## Active State & Modified Files
- Exact file paths read, created, edited, or pending, plus current branch/CWD state.

## Errors, Root Causes & Findings
- Key diagnostics, stack traces, or root causes uncovered.

## Next Steps
- Immediate remaining actions in priority order.`

// SummarizeForCompaction generates an incremental structured Markdown summary of olderMsgs,
// merging with existingSummary when present. Falls back deterministically if the LLM call fails.
func SummarizeForCompaction(
	ctx context.Context,
	provider llm.Provider,
	model string,
	existingSummary string,
	olderMsgs []llm.Message,
	cwd string,
) (string, bool) {
	if len(olderMsgs) == 0 {
		return strings.TrimSpace(existingSummary), false
	}

	var transcript strings.Builder
	if prev := strings.TrimSpace(existingSummary); prev != "" {
		transcript.WriteString("### Previous Compaction Summary (MERGE AND UPDATE — DO NOT DROP UNRESOLVED GOALS/CONSTRAINTS)\n")
		transcript.WriteString(prev)
		transcript.WriteString("\n\n")
	}
	transcript.WriteString("### Newly Compacted Conversation Segment\n")
	if cwd != "" {
		fmt.Fprintf(&transcript, "Workspace CWD: %s\n\n", cwd)
	}
	const maxTranscriptChars = 36000
	for _, m := range olderMsgs {
		if transcript.Len() >= maxTranscriptChars {
			transcript.WriteString("\n...[earlier segment truncated for summarizer budget]\n")
			break
		}
		role := strings.ToUpper(m.Role)
		if m.Name != "" {
			role += "(" + m.Name + ")"
		}
		body := strings.TrimSpace(m.Content)
		if len(body) > 2000 {
			body = truncateUTF8Bytes(body, 1400) + "\n...[truncated]...\n" + tailUTF8Bytes(body, 400)
		}
		if len(m.ToolCalls) > 0 {
			var tcNames []string
			for _, tc := range m.ToolCalls {
				tcNames = append(tcNames, fmt.Sprintf("%s(%s)", tc.Name, truncateUTF8Bytes(tc.Arguments, 180)))
			}
			if body != "" {
				body += "\n"
			}
			body += "ToolCalls: " + strings.Join(tcNames, "; ")
		}
		if body == "" {
			continue
		}
		fmt.Fprintf(&transcript, "[%s]\n%s\n\n", role, body)
	}

	if provider != nil {
		resp, err := provider.Chat(ctx, llm.ChatRequest{
			Model:  model,
			System: structuredCompactionSystemPrompt,
			Messages: []llm.Message{
				{
					Role:    "user",
					Content: "Update and produce the structured continuation summary for the conversation below:\n\n" + transcript.String(),
				},
			},
			MaxTokens: 2048,
		})
		if err == nil && strings.TrimSpace(resp.Content) != "" {
			return strings.TrimSpace(resp.Content), true
		}
	}

	return BuildDeterministicStructuredSummary(existingSummary, olderMsgs, cwd), false
}

var filePathPattern = regexp.MustCompile(`(?:[A-Za-z]:\\|/|[\w.-]+/)+[\w.-]+\.[A-Za-z0-9]{1,8}`)

// BuildDeterministicStructuredSummary creates a structured fallback summary preserving goals,
// extracted file paths, tool calls, and errors when an LLM summarizer is unavailable.
func BuildDeterministicStructuredSummary(existingSummary string, msgs []llm.Message, cwd string) string {
	var goals []string
	var completed []string
	var errorsFound []string
	filesMap := map[string]bool{}

	for _, m := range msgs {
		for _, match := range filePathPattern.FindAllString(m.Content, 20) {
			filesMap[match] = true
		}
		for _, tc := range m.ToolCalls {
			for _, match := range filePathPattern.FindAllString(tc.Arguments, 10) {
				filesMap[match] = true
			}
		}
		oneLine := strings.Join(strings.Fields(strings.TrimSpace(m.Content)), " ")
		if oneLine == "" {
			continue
		}
		switch m.Role {
		case "user":
			goals = append(goals, truncateUTF8Bytes(oneLine, 260))
		case "assistant":
			completed = append(completed, truncateUTF8Bytes(oneLine, 260))
		case "tool":
			low := strings.ToLower(oneLine)
			if strings.Contains(low, "error") || strings.Contains(low, "fail") {
				errorsFound = append(errorsFound, fmt.Sprintf("%s: %s", m.Name, truncateUTF8Bytes(oneLine, 220)))
			}
		}
	}

	var files []string
	for f := range filesMap {
		files = append(files, f)
	}
	sort.Strings(files)
	if len(files) > 25 {
		files = files[:25]
	}

	var b strings.Builder
	if prev := strings.TrimSpace(existingSummary); prev != "" {
		b.WriteString("## Previous Summary (Carried Forward)\n")
		b.WriteString(truncateUTF8Bytes(prev, 2400))
		b.WriteString("\n\n")
	}
	b.WriteString("## Goal\n")
	if len(goals) > 0 {
		start := len(goals) - 4
		if start < 0 {
			start = 0
		}
		for _, g := range goals[start:] {
			fmt.Fprintf(&b, "- %s\n", g)
		}
	} else {
		b.WriteString("- Continue active workspace task.\n")
	}
	b.WriteString("\n## Progress & Completed Work\n")
	if len(completed) > 0 {
		start := len(completed) - 6
		if start < 0 {
			start = 0
		}
		for _, c := range completed[start:] {
			fmt.Fprintf(&b, "- %s\n", c)
		}
	} else {
		b.WriteString("- Earlier turns compacted.\n")
	}
	b.WriteString("\n## Active State & Modified Files\n")
	if cwd != "" {
		fmt.Fprintf(&b, "- CWD: `%s`\n", cwd)
	}
	for _, f := range files {
		fmt.Fprintf(&b, "- `%s`\n", f)
	}
	if len(errorsFound) > 0 {
		b.WriteString("\n## Errors, Root Causes & Findings\n")
		start := len(errorsFound) - 5
		if start < 0 {
			start = 0
		}
		for _, e := range errorsFound[start:] {
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}
	return strings.TrimSpace(b.String())
}

// FormatCompactionBoundaryMessage wraps an active compaction summary as a clean user-role
// handoff block compatible with OpenAI, Anthropic, and Gemini role sequencing rules.
func FormatCompactionBoundaryMessage(summary string) llm.Message {
	return llm.Message{
		Role:    "user",
		Content: "[Compacted Earlier Conversation Summary — Continue From Here]\n\n" + strings.TrimSpace(summary),
	}
}
