/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var agentTextPattern = regexp.MustCompile(
	`(^|/)(AGENTS|CLAUDE|GEMINI|SKILL)\.md$|\.mdc$|(^|/)\.cursorrules$|(^|/)copilot-instructions\.md$|^\.github/instructions/`,
)

var agentTextBudgets = map[string]int64{
	"AGENTS.md":                             640,
	"CLAUDE.md":                             16,
	"workers/acp/images/opencode/AGENTS.md": 1200,
}

func TestAgentTextStaysWithinBudget(t *testing.T) {
	root := repoRoot(t)
	for _, f := range trackedFiles(t, root) {
		if !agentTextPattern.MatchString(f.path) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, f.path))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if budget := agentTextBudgets[f.path]; info.Size() > budget {
			t.Errorf("%s: %d bytes of agent instructions, budget %d. Coding agents load this text on every task, "+
				"and an ablation found that it did not improve their work. Put the rule in a lint, a test, a type or a "+
				"script with --help instead, and raise agentTextBudgets only with evidence that the text helps.",
				f.path, info.Size(), budget)
		}
	}
}
