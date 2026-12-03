/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeSkillsSymlinksValid(t *testing.T) {
	root := repoRoot(t)
	claudeSkillsDir := filepath.Join(root, ".claude", "skills")
	entries, err := os.ReadDir(claudeSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range entries {
		linkPath := filepath.Join(claudeSkillsDir, entry.Name())
		target, err := os.Readlink(linkPath)
		if err != nil {
			t.Errorf(".claude/skills/%s: expected symlink to .agents/skills/, got error: %v", entry.Name(), err)
			continue
		}
		resolved := filepath.Clean(filepath.Join(claudeSkillsDir, target))
		skillFile := filepath.Join(resolved, "SKILL.md")
		if _, err := os.Stat(skillFile); err != nil {
			t.Errorf(".claude/skills/%s -> %s: target SKILL.md missing (%v); remove dangling symlink", entry.Name(), target, err)
		}
	}

	agentsSkillsDir := filepath.Join(root, ".agents", "skills")
	agentEntries, err := os.ReadDir(agentsSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range agentEntries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		skillFile := filepath.Join(agentsSkillsDir, entry.Name(), "SKILL.md")
		if _, err := os.Stat(skillFile); err != nil {
			t.Errorf(".agents/skills/%s: missing SKILL.md", entry.Name())
		}
		mirrorLink := filepath.Join(claudeSkillsDir, entry.Name())
		if _, err := os.Lstat(mirrorLink); err != nil {
			t.Errorf(".agents/skills/%s has no .claude/skills/%s mirror symlink", entry.Name(), entry.Name())
		}
	}
}
