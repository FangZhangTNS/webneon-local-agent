package state

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	defaultSkillIndexBudget = 2048
	cliSkillIndex           = "cli"
	webSkillIndex           = "web"
	providerSkillIndex      = "provider"
)

// The budget covers complete registry rows. Fixed instructions and manuals are separate.
type SkillIndexEstimate struct {
	Enabled         bool `json:"enabled"`
	BudgetTokens    int  `json:"budgetTokens"`
	EstimatedTokens int  `json:"estimatedTokens"`
	Total           int  `json:"total"`
	Included        int  `json:"included"`
	Omitted         int  `json:"omitted"`
}

func skillIndexBudget() int {
	raw := strings.TrimSpace(os.Getenv("WLA_SKILL_INDEX_BUDGET"))
	n, err := strconv.ParseUint(raw, 10, strconv.IntSize-1)
	if err != nil {
		return defaultSkillIndexBudget
	}
	return int(n)
}

func skillIndexRow(sk RegisteredSkill) string {
	line := "- `" + sk.Name + "`"
	if sk.Description != "" {
		line += ": " + sk.Description
	}
	return strings.ToValidUTF8(line, "\uFFFD") + "\n"
}

func (opts ContextInjectOptions) writeSkillIndex(b *strings.Builder, skills []RegisteredSkill, target string) bool {
	stats := SkillIndexEstimate{Enabled: true, BudgetTokens: skillIndexBudget(), Total: len(skills)}
	if len(skills) > 0 {
		if target == providerSkillIndex {
			b.WriteString("## Registered Skills (use `read_skill` on demand)\n\n")
		} else {
			b.WriteString("## [Injected] skill-list (Registered Skills)\n\n")
			if target == webSkillIndex {
				b.WriteString("Use `@@SKILL <name>` (or `@@SH wla skill read <name>`) to read a skill's full content without typing file paths:\n\n")
			} else if opts.Preset != "shell" || !opts.ReadOnly {
				b.WriteString("Use `wla skill read <name>` to read a skill's full content on demand:\n\n")
			}
		}
		// Charge rounded estimates per row; a long description cannot crowd out later short rows.
		for _, sk := range skills {
			row := skillIndexRow(sk)
			cost := EstimateTokens(row)
			if stats.BudgetTokens > 0 && cost > stats.BudgetTokens-stats.EstimatedTokens {
				stats.Omitted++
				continue
			}
			b.WriteString(row)
			stats.EstimatedTokens += cost
			stats.Included++
		}
		if stats.Omitted > 0 {
			fmt.Fprintf(b, "\n%d skill(s) omitted from this index. ", stats.Omitted)
			switch target {
			case webSkillIndex:
				b.WriteString("If available, use `@@SKILL :list` to browse and `@@SKILL <name>` to read. ")
			case providerSkillIndex:
				b.WriteString("If available, call `read_skill` with name `:list` to browse, then with a skill name to read. ")
			}
			if opts.Preset != "shell" || !opts.ReadOnly {
				b.WriteString("With shell access, use `wla skill list` and `wla skill read <name>`.")
			}
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	if opts.preview != nil {
		opts.preview.SkillIndex = stats
	}
	return len(skills) > 0
}

// Reuse the existing skill reader so discovery also works without a shell or a new tool grant.
func readSkillIndexPage(ref, dataDir, workspaceDir string) (string, string, error) {
	offset := 0
	if ref != ":list" {
		var err error
		offset, err = strconv.Atoi(strings.TrimPrefix(ref, ":list:"))
		if err != nil || offset < 0 {
			return "", "", fmt.Errorf("invalid skill index offset")
		}
	}
	skills := ListRegisteredSkills(dataDir, workspaceDir)
	var b strings.Builder
	fmt.Fprintf(&b, "Registered skills: %d\n", len(skills))
	// Leave room for the continuation and tool envelope after JSON escaping.
	remaining := 8192
	for i := offset; i < len(skills); i++ {
		sk := skills[i]
		if len(sk.Description) > 512 {
			sk.Description = ""
		}
		row := skillIndexRow(sk)
		encoded, _ := json.Marshal(row)
		if i > offset && len(encoded) > remaining {
			fmt.Fprintf(&b, "Next: :list:%d\n", i)
			break
		}
		remaining -= len(encoded)
		b.WriteString(row)
	}
	return b.String(), "builtin:skill-list", nil
}
