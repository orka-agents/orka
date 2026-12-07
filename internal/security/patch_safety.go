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

var patchSafetyRules = []patchSafetyRule{
	{
		name:    "shell-exec-wrapper",
		reason:  "newly added code invokes a shell interpreter directly",
		pattern: regexp.MustCompile(`\b(os\.system|os\.popen|subprocess\.(Popen|run|call|check_output|check_call)\s*\([^;{}]*?\bshell\s*=\s*True|exec\.Command\s*\(\s*"(?:sh|bash|/bin/sh|/bin/bash)"|exec\.CommandContext\s*\([^,]+,\s*"(?:sh|bash|/bin/sh|/bin/bash)"|child_process\.exec\s*\()`),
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

var patchHunkHeaderPattern = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,(\d+))? @@`)

func CheckSecurityPatchDiffSafety(diff string) []PatchSafetyViolation {
	var violations []PatchSafetyViolation
	currentPath := ""
	inHunk := false
	newHunkRemaining := 0
	var hunkContext []string
	var hunkAdded []string

	flushHunk := func() {
		if len(hunkAdded) == 0 || isTestFileForPatchSafety(currentPath) {
			hunkContext = hunkContext[:0]
			hunkAdded = hunkAdded[:0]
			return
		}
		joinedAdded := strings.Join(hunkAdded, "\n")
		joinedContext := strings.Join(hunkContext, "\n")
		for _, rule := range patchSafetyRules {
			if match := rule.pattern.FindString(joinedAdded); match != "" {
				violations = append(violations, PatchSafetyViolation{
					Rule:   rule.name,
					Path:   currentPath,
					Line:   truncateUTF8(singleLine(match), 200),
					Reason: rule.reason,
				})
				break
			}
			if match := rule.pattern.FindString(joinedContext); match != "" && !contextMatchWithoutAdded(rule.pattern, hunkContext, hunkAdded) {
				violations = append(violations, PatchSafetyViolation{
					Rule:   rule.name,
					Path:   currentPath,
					Line:   truncateUTF8(singleLine(match), 200),
					Reason: rule.reason,
				})
				break
			}
		}
		hunkContext = hunkContext[:0]
		hunkAdded = hunkAdded[:0]
	}

	for _, rawLine := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if !inHunk {
			if strings.HasPrefix(line, "diff --git ") {
				currentPath = ""
				continue
			}
			if strings.HasPrefix(line, "+++ ") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
				p = strings.TrimPrefix(p, "b/")
				if p == "/dev/null" {
					currentPath = ""
				} else {
					currentPath = p
				}
				continue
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
				continue
			}
			continue
		}

		if strings.HasPrefix(line, `\ No newline at end of file`) {
			continue
		}
		if strings.HasPrefix(line, "-") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added := strings.TrimPrefix(line, "+")
			hunkAdded = append(hunkAdded, added)
			hunkContext = append(hunkContext, added)
			newHunkRemaining--
		} else if strings.HasPrefix(line, " ") {
			hunkContext = append(hunkContext, strings.TrimPrefix(line, " "))
			newHunkRemaining--
		} else {
			flushHunk()
			inHunk = false
			if len(violations) >= 10 {
				return violations
			}
			if strings.HasPrefix(line, "diff --git ") {
				currentPath = ""
			} else if strings.HasPrefix(line, "+++ ") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
				p = strings.TrimPrefix(p, "b/")
				if p == "/dev/null" {
					currentPath = ""
				} else {
					currentPath = p
				}
			} else if m := patchHunkHeaderPattern.FindStringSubmatch(line); m != nil {
				inHunk = true
				newHunkRemaining = 1
				if m[1] != "" {
					_, _ = fmt.Sscanf(m[1], "%d", &newHunkRemaining)
				}
				if newHunkRemaining == 0 {
					inHunk = false
				}
			}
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

func contextMatchWithoutAdded(pattern *regexp.Regexp, contextLines, addedLines []string) bool {
	addedSet := make(map[string]int, len(addedLines))
	for _, a := range addedLines {
		addedSet[a]++
	}
	var unchanged []string
	for _, line := range contextLines {
		if addedSet[line] > 0 {
			addedSet[line]--
			continue
		}
		unchanged = append(unchanged, line)
	}
	return pattern.MatchString(strings.Join(unchanged, "\n"))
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
