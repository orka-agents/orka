/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"slices"
	"strings"
	"unicode"
)

func promptRequestsMutation(lowerPrompt string) bool {
	mutationPhrases := []string{
		"open a pr", "create a pr", "pull request", "push a branch", "push the branch",
		"commit the changes", "commit changes", "apply a fix", "make changes",
	}
	for _, phrase := range mutationPhrases {
		if hasNonNegatedSubstring(lowerPrompt, phrase) {
			return true
		}
	}
	mutationVerbs := []string{
		"modify", "modifying", "edit", "editing", "rewrite", "rewriting",
		"refactor", "refactoring", "patch", "patching", "fix", "fixing",
		"commit", "committing", "push", "pushing", "delete", "deleting",
		"remove", "removing", "update", "updating",
	}
	for _, verb := range mutationVerbs {
		if hasNonNegatedWord(lowerPrompt, verb) {
			return true
		}
	}
	return false
}

func hasNonNegatedSubstring(text, phrase string) bool {
	offset := 0
	for {
		rel := strings.Index(text[offset:], phrase)
		if rel < 0 {
			return false
		}
		idx := offset + rel
		if !precededByNegation(text[:idx]) {
			return true
		}
		offset = idx + len(phrase)
	}
}

func hasNonNegatedWord(text, word string) bool {
	offset := 0
	for {
		rel := strings.Index(text[offset:], word)
		if rel < 0 {
			return false
		}
		idx := offset + rel
		end := idx + len(word)
		beforeOK := idx == 0 || !isWordChar(rune(text[idx-1]))
		afterOK := end == len(text) || !isWordChar(rune(text[end]))
		if beforeOK && afterOK && !precededByNegation(text[:idx]) {
			return true
		}
		offset = idx + len(word)
	}
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func precededByNegation(prefix string) bool {
	if idx := strings.LastIndexAny(prefix, ".;!?\n"); idx >= 0 {
		prefix = prefix[idx+1:]
	}
	padded := " " + strings.TrimRight(prefix, " \t\r\n,:-") + " "
	for _, sep := range []string{" then ", " but ", " instead ", " however ", " just "} {
		if idx := strings.LastIndex(padded, sep); idx >= 0 {
			padded = " " + padded[idx+len(sep):]
		}
	}
	clause := " " + strings.TrimSpace(padded) + " "
	for _, neg := range []string{" do not ", " don't ", " never ", " without ", " avoid ", " no "} {
		if strings.Contains(clause, neg) {
			return true
		}
	}
	return false
}

func commandRunsEcho(command, args []string, want string) bool {
	tokens := make([]string, 0, len(command)+len(args))
	tokens = append(tokens, command...)
	tokens = append(tokens, args...)
	if len(tokens) == 0 {
		return false
	}
	wantLower := strings.ToLower(strings.TrimSpace(want))
	if isEchoExecutable(tokens[0]) {
		return matchesEchoPayload(tokens[1:], wantLower, false)
	}
	if len(tokens) == 3 && isShellExecutable(tokens[0]) && tokens[1] == "-c" {
		return shellSnippetRunsEcho(tokens[2], wantLower)
	}
	return false
}

func isEchoExecutable(bin string) bool {
	b := strings.ToLower(strings.TrimSpace(bin))
	return b == "echo" || b == "/bin/echo" || b == "/usr/bin/echo"
}

func isShellExecutable(bin string) bool {
	b := strings.ToLower(strings.TrimSpace(bin))
	return b == "sh" || b == "/bin/sh" || b == "ash" || b == "/bin/ash" || b == "bash" || b == "/bin/bash"
}

func shellSnippetRunsEcho(snippet, wantLower string) bool {
	trimmed := strings.TrimSpace(snippet)
	if trimmed == "" || strings.ContainsAny(trimmed, ";|&\n`") || strings.Contains(trimmed, "$(") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 || !isEchoExecutable(fields[0]) {
		return false
	}
	return matchesEchoPayload(fields[1:], wantLower, true)
}

func matchesEchoPayload(args []string, wantLower string, allowShellQuotes bool) bool {
	args = slices.Clone(args)
	for len(args) > 0 && (args[0] == "-n" || args[0] == "-e" || args[0] == "--") {
		args = args[1:]
	}
	if len(args) != 1 {
		return false
	}
	val := args[0]
	if allowShellQuotes {
		if len(val) >= 2 && ((val[0] == '\'' && val[len(val)-1] == '\'') || (val[0] == '"' && val[len(val)-1] == '"')) {
			val = val[1 : len(val)-1]
		}
		if strings.ContainsAny(val, `"'`) {
			return false
		}
	}
	return strings.EqualFold(val, wantLower)
}

func messageMatchesExactOneOf(message string, choices []string) bool {
	normalized := strings.ToLower(strings.TrimSpace(message))
	normalized = strings.Trim(normalized, " \t\r\n.,!?;:`'\"*()")
	for _, choice := range choices {
		if normalized == strings.ToLower(strings.TrimSpace(choice)) {
			return true
		}
	}
	return false
}

func messageContainsAll(message string, needles []string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	for _, needle := range needles {
		if !strings.Contains(lower, strings.ToLower(needle)) {
			return false
		}
	}
	return true
}
