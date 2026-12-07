package security

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

type PatchSafetyViolation struct {
	Rule   string `json:"rule"`
	Path   string `json:"path,omitempty"`
	Line   string `json:"line"`
	Reason string `json:"reason"`
}

type patchSafetyRule struct {
	name    string
	reason  string
	pattern *regexp.Regexp
}

var (
	subprocessCallStartPattern = regexp.MustCompile(`\bsubprocess\.(?:Popen|run|call|check_output|check_call)\s*\(`)
	shellTrueArgPattern        = regexp.MustCompile(`\bshell\s*=\s*True\b`)
	patchHunkHeaderPattern     = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,(\d+))? @@`)
)

var patchSafetyRules = []patchSafetyRule{
	{
		name:    "shell-exec-wrapper",
		reason:  "newly added code invokes a shell interpreter directly",
		pattern: regexp.MustCompile(`\b(os\.system|os\.popen|exec\.Command\s*\(\s*(?:"(?:sh|bash|/bin/sh|/bin/bash)"|` + "`" + `(?:sh|bash|/bin/sh|/bin/bash)` + "`" + `)|exec\.CommandContext\s*\([^,]+,\s*(?:"(?:sh|bash|/bin/sh|/bin/bash)"|` + "`" + `(?:sh|bash|/bin/sh|/bin/bash)` + "`" + `)|child_process\.exec\s*\()`),
	},
	{
		name:    "python-dynamic-exec",
		reason:  "newly added code introduces dynamic process execution or ctypes",
		pattern: regexp.MustCompile(`\b(os\.exec[lv]p?e?|os\.spawn[lv]p?e?|asyncio\.create_subprocess_shell|ctypes\.CDLL)\s*\(`),
	},
	{
		name:    "sensitive-host-path",
		reason:  "newly added code reads sensitive host credential or SSH/cloud secret paths",
		pattern: regexp.MustCompile(`(/etc/shadow|/etc/passwd|~/\.ssh/|/\.ssh/id_|/\.aws/credentials|/\.kube/config|/var/run/secrets/kubernetes\.io/serviceaccount/token)`),
	},
	{
		name:    "network-exfil-pipe",
		reason:  "newly added code pipes remote content into a shell or posts local files over curl/wget",
		pattern: regexp.MustCompile(`\b(curl|wget)\b[^\n]*(\|\s*(sh|bash)\b|--data(?:-(?:binary|ascii|urlencode))?(?:\s+|=)@|-d\s*@|-F\s+[^=\s]+=@|--upload-file\b|--post-file(?:\s+|=))`),
	},
}

type hunkPostLine struct {
	text  string
	added bool
}

type byteSpan struct {
	start int
	end   int
}

func CheckSecurityPatchDiffSafety(diff string) []PatchSafetyViolation {
	var violations []PatchSafetyViolation
	currentPath := ""
	inHunk := false
	newHunkRemaining := 0
	var hunkLines []hunkPostLine

	flushHunk := func() {
		if len(hunkLines) == 0 || isTestFileForPatchSafety(currentPath) {
			hunkLines = hunkLines[:0]
			return
		}
		joined, addedSpans := buildHunkTextAndAddedSpans(hunkLines)
		hunkLines = hunkLines[:0]
		if len(addedSpans) == 0 {
			return
		}
		if match := findAddedSubprocessShellCall(joined, addedSpans); match != "" {
			violations = append(violations, PatchSafetyViolation{
				Rule:   "shell-exec-wrapper",
				Path:   currentPath,
				Line:   truncateUTF8(singleLine(match), 200),
				Reason: "newly added code invokes a shell interpreter directly",
			})
			return
		}
		for _, rule := range patchSafetyRules {
			for _, loc := range rule.pattern.FindAllStringIndex(joined, -1) {
				if spanOverlapsAny(loc[0], loc[1], addedSpans) {
					violations = append(violations, PatchSafetyViolation{
						Rule:   rule.name,
						Path:   currentPath,
						Line:   truncateUTF8(singleLine(joined[loc[0]:loc[1]]), 200),
						Reason: rule.reason,
					})
					return
				}
			}
		}
	}

	handleOutsideHunk := func(line string) {
		if strings.HasPrefix(line, "diff --git ") {
			currentPath = ""
			return
		}
		if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			p = strings.TrimPrefix(p, "b/")
			if p == "/dev/null" {
				currentPath = ""
			} else {
				currentPath = p
			}
			return
		}
		if m := patchHunkHeaderPattern.FindStringSubmatch(line); m != nil {
			inHunk = true
			newHunkRemaining = 1
			if m[1] != "" {
				_, _ = fmt.Sscanf(m[1], "%d", &newHunkRemaining)
			}
			if newHunkRemaining == 0 {
				inHunk = false
			}
		}
	}

	for _, rawLine := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if !inHunk {
			handleOutsideHunk(line)
			continue
		}
		if strings.HasPrefix(line, `\ No newline at end of file`) || strings.HasPrefix(line, "-") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			hunkLines = append(hunkLines, hunkPostLine{text: strings.TrimPrefix(line, "+"), added: true})
			newHunkRemaining--
		} else if strings.HasPrefix(line, " ") {
			hunkLines = append(hunkLines, hunkPostLine{text: strings.TrimPrefix(line, " "), added: false})
			newHunkRemaining--
		} else {
			flushHunk()
			inHunk = false
			if len(violations) >= 10 {
				return violations
			}
			handleOutsideHunk(line)
			continue
		}
		if newHunkRemaining <= 0 {
			flushHunk()
			inHunk = false
			if len(violations) >= 10 {
				return violations
			}
		}
	}
	flushHunk()
	return violations
}

func buildHunkTextAndAddedSpans(lines []hunkPostLine) (string, []byteSpan) {
	var b strings.Builder
	var spans []byteSpan
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		start := b.Len()
		b.WriteString(l.text)
		end := b.Len()
		if l.added && end > start {
			spans = append(spans, byteSpan{start: start, end: end})
		}
	}
	return b.String(), spans
}

func spanOverlapsAny(start, end int, spans []byteSpan) bool {
	for _, s := range spans {
		if start < s.end && end > s.start {
			return true
		}
	}
	return false
}

func findAddedSubprocessShellCall(text string, addedSpans []byteSpan) string {
	for _, loc := range subprocessCallStartPattern.FindAllStringIndex(text, -1) {
		callEnd := scanBalancedParenCall(text, loc[1]-1)
		if callEnd <= loc[0] {
			continue
		}
		callText := text[loc[0]:callEnd]
		if !shellTrueArgPattern.MatchString(callText) {
			continue
		}
		if spanOverlapsAny(loc[0], callEnd, addedSpans) {
			return callText
		}
	}
	return ""
}

func scanBalancedParenCall(text string, openParenIdx int) int {
	if openParenIdx < 0 || openParenIdx >= len(text) || text[openParenIdx] != '(' {
		return -1
	}
	depth := 0
	var quote byte
	escaped := false
	for i := openParenIdx; i < len(text); i++ {
		ch := text[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(text)
}

func FormatPatchSafetyFailure(violations []PatchSafetyViolation) string {
	if len(violations) == 0 {
		return ""
	}
	v := violations[0]
	if v.Path != "" {
		return fmt.Sprintf("patch safety gate rejected %s (%s: %s)", v.Path, v.Rule, v.Reason)
	}
	return fmt.Sprintf("patch safety gate rejected diff (%s: %s)", v.Rule, v.Reason)
}

func isTestFileForPatchSafety(filePath string) bool {
	if filePath == "" {
		return false
	}
	base := strings.ToLower(path.Base(filePath))
	lower := strings.ToLower(filePath)
	return strings.HasSuffix(base, "_test.go") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.Contains(lower, "/testdata/") ||
		strings.Contains(lower, "/fixtures/")
}
