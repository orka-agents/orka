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
	agentsSkillsDir := filepath.Join(root, ".agents", "skills")
	claudeSkillsDir := filepath.Join(root, ".claude", "skills")

	agentEntries, err := os.ReadDir(agentsSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}

	canonicalSkills := map[string]bool{}
	for _, entry := range agentEntries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		canonicalSkills[entry.Name()] = true
		skillFile := filepath.Join(agentsSkillsDir, entry.Name(), "SKILL.md")
		if _, err := os.Stat(skillFile); err != nil {
			t.Errorf(".agents/skills/%s: missing SKILL.md", entry.Name())
		}
	}

	claudeEntries, err := os.ReadDir(claudeSkillsDir)
	if err != nil {
		if os.IsNotExist(err) && len(canonicalSkills) == 0 {
			return
		}
		t.Fatalf(".claude/skills: %v (expected mirror symlinks for %d canonical skills)", err, len(canonicalSkills))
	}

	seenMirrors := map[string]bool{}
	for _, entry := range claudeEntries {
		name := entry.Name()
		linkPath := filepath.Join(claudeSkillsDir, name)
		target, err := os.Readlink(linkPath)
		if err != nil {
			t.Errorf(".claude/skills/%s: expected symlink to .agents/skills/%s, got error: %v", name, name, err)
			continue
		}
		resolved := filepath.Clean(filepath.Join(claudeSkillsDir, target))
		expected := filepath.Clean(filepath.Join(agentsSkillsDir, name))
		if resolved != expected {
			t.Errorf(".claude/skills/%s -> %s resolves to %s, want %s", name, target, resolved, expected)
			continue
		}
		skillFile := filepath.Join(resolved, "SKILL.md")
		if _, err := os.Stat(skillFile); err != nil {
			t.Errorf(".claude/skills/%s -> %s: target SKILL.md missing (%v); remove dangling symlink", name, target, err)
			continue
		}
		seenMirrors[name] = true
	}

	for name := range canonicalSkills {
		if !seenMirrors[name] {
			t.Errorf(".agents/skills/%s has no valid .claude/skills/%s mirror symlink", name, name)
		}
	}
}
