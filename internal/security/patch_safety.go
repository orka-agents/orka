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
		reason:  "newly added line invokes a shell interpreter directly",
		pattern: regexp.MustCompile(`\b(os\.system|os\.popen|subprocess\.(Popen|run|call|check_output|check_call)\([^)]*shell\s*=\s*True|exec\.Command\(\s*"(?:sh|bash|/bin/sh|/bin/bash)"|child_process\.exec\()`),
	},
	{
		name:    "python-dynamic-exec",
		reason:  "newly added line introduces dynamic process execution or ctypes",
		pattern: regexp.MustCompile(`\b(os\.exec[lv]p?e?|os\.spawn[lv]p?e?|asyncio\.create_subprocess_shell|ctypes\.CDLL)\s*\(`),
	},
	{
		name:    "sensitive-host-path",
		reason:  "newly added line reads sensitive host credential or SSH/cloud secret paths",
		pattern: regexp.MustCompile(`(/etc/shadow|/etc/passwd|~/\.ssh/|/\.ssh/id_|/\.aws/credentials|/\.kube/config|/var/run/secrets/kubernetes\.io/serviceaccount/token)`),
	},
	{
		name:    "network-exfil-pipe",
		reason:  "newly added line pipes remote content into a shell or posts local files over curl/wget",
		pattern: regexp.MustCompile(`\b(curl|wget)\b[^\n]*(\|\s*(sh|bash)\b|--data-binary\s+@|-d\s+@|-F\s+[^=]+=@)`),
	},
}

func CheckSecurityPatchDiffSafety(diff string) []PatchSafetyViolation {
	var violations []PatchSafetyViolation
	currentPath := ""
	for _, rawLine := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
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
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		if isTestFileForPatchSafety(currentPath) {
			continue
		}
		added := strings.TrimPrefix(line, "+")
		if strings.TrimSpace(added) == "" {
			continue
		}
		for _, rule := range patchSafetyRules {
			if rule.pattern.MatchString(added) {
				violations = append(violations, PatchSafetyViolation{
					Rule:   rule.name,
					Path:   currentPath,
					Line:   truncateUTF8(singleLine(added), 200),
					Reason: rule.reason,
				})
				if len(violations) >= 10 {
					return violations
				}
				break
			}
		}
	}
	return violations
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
