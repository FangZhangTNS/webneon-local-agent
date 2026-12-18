package state

import (
	"strings"

	"webllm-local-agent/internal/protocol"
)

// ContextEstimate contains only local counts. Prompt text and source paths stay in the renderer.
type ContextEstimate struct {
	EstimateSource  string             `json:"estimateSource"`
	Scope           string             `json:"scope"`
	EstimatedTokens int                `json:"estimatedTokens"`
	PromptTokens    int                `json:"promptTokens"`
	InjectedTokens  int                `json:"injectedTokens"`
	AgentsMdTokens  int                `json:"agentsMdTokens"`
	SkillIndex      SkillIndexEstimate `json:"skillIndex"`
}

func (opts ContextInjectOptions) bootstrapPlugins(dataDir, workspaceDir string) []protocol.PluginInfo {
	if opts.preview != nil {
		// Inspecting pi extensions can execute code and materialize the Node host script.
		return nil
	}
	return DiscoverPluginsDetailed(dataDir, workspaceDir)
}

// PreviewRunContext estimates a first turn without service state, plugin execution or config migration.
func PreviewRunContext(opts ContextInjectOptions, prompt string, native, bootstrap bool) ContextEstimate {
	prompt = strings.TrimSpace(prompt)
	est := ContextEstimate{
		EstimateSource: "local", Scope: "prompt-only", PromptTokens: EstimateTokens(prompt),
		SkillIndex: SkillIndexEstimate{BudgetTokens: skillIndexBudget()},
	}
	opts.preview = &est
	opts.AvailableAgents, opts.MCPTools = "", nil
	switch {
	case bootstrap && native:
		est.Scope = "provider-system"
		est.InjectedTokens = EstimateTokens(BuildProviderSystemPrompt(opts, nil).Text)
	case bootstrap:
		est.Scope = "web-bootstrap"
		est.InjectedTokens = EstimateTokens(BuildWebLLMBootstrapContext(opts, "").Text)
	case opts.WithAgents != nil && *opts.WithAgents:
		est.Scope = "rules-only"
		if native {
			est.InjectedTokens = EstimateTokens(BuildAgentRules(opts).Text)
		} else {
			est.InjectedTokens = EstimateTokens(BuildIsolatedPrompt(opts, "").Text)
		}
	}
	est.EstimatedTokens = est.PromptTokens + est.InjectedTokens
	return est
}
