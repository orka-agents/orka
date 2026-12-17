package patchverification

import (
	"bytes"
	"errors"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxUnifiedPatchSections = 1024
	maxUnifiedPatchPathLen  = 4096
	unifiedDiffNullPath     = "/dev/null"
	unifiedNoNewlineMarker  = `\ No newline at end of file`
)

var unifiedHunkHeaderPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(?:[ \t].*)?$`)

func NormalizeApplicationPatch(patch []byte) ([]byte, error) {
	if len(patch) == 0 || len(patch) > MaxPreparationPatchBytes || !sourceCleanText(string(patch)) ||
		bytes.Contains(patch, []byte("GIT binary patch")) {
		return nil, errors.New("patches require bounded text diffs; binary expansion is unsupported")
	}
	lines, trailingNewline := splitPatchLines(string(patch))
	out := make([]string, 0, len(lines))
	sections := 0
	var oldRem, newRem uint64
	inGitSection := false
	gitHeaderIdx := -1
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if oldRem > 0 || newRem > 0 {
			var ok bool
			oldRem, newRem, ok = advanceUnifiedHunkLine(line, oldRem, newRem)
			if !ok {
				return nil, ErrEvidence
			}
			out = append(out, lines[i])
			continue
		}
		if _, ok := strings.CutPrefix(line, "diff --git "); ok {
			sections++
			inGitSection = true
			gitHeaderIdx = len(out)
			out = append(out, lines[i])
			continue
		}
		if oldPath, oldSuffix, ok := parseUnifiedFileHeader(line, "--- "); ok && i+1 < len(lines) {
			nextLine := strings.TrimSuffix(lines[i+1], "\r")
			newPath, newSuffix, ok2 := parseUnifiedFileHeader(nextLine, "+++ ")
			if !ok2 || (oldPath == unifiedDiffNullPath && newPath == unifiedDiffNullPath) {
				return nil, ErrEvidence
			}
			if !inGitSection {
				if i+2 >= len(lines) {
					return nil, ErrEvidence
				}
				if _, _, ok3 := parseUnifiedHunkLine(strings.TrimSuffix(lines[i+2], "\r")); !ok3 {
					return nil, ErrEvidence
				}
				sections++
			}
			oldOut, newOut, gitOut := normalizeUnifiedHeaderPair(lines[i], lines[i+1], oldPath, oldSuffix, newPath, newSuffix)
			if inGitSection && gitHeaderIdx >= 0 && gitOut != "" {
				out[gitHeaderIdx] = gitOut
			}
			out = append(out, oldOut, newOut)
			inGitSection = false
			gitHeaderIdx = -1
			i++
			continue
		}
		if oldCount, newCount, ok := parseUnifiedHunkLine(line); ok {
			oldRem, newRem = oldCount, newCount
			inGitSection = false
			gitHeaderIdx = -1
		}
		out = append(out, lines[i])
	}
	if oldRem != 0 || newRem != 0 {
		return nil, ErrEvidence
	}
	if sections == 0 || sections > maxUnifiedPatchSections {
		return nil, ErrLimit
	}
	joined := strings.Join(out, "\n")
	if trailingNewline {
		joined += "\n"
	}
	return []byte(joined), nil
}

func PatchReferencedPaths(patch string) []string {
	lines, _ := splitPatchLines(patch)
	var paths []string
	var oldRem, newRem uint64
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if oldRem > 0 || newRem > 0 {
			var ok bool
			oldRem, newRem, ok = advanceUnifiedHunkLine(line, oldRem, newRem)
			if ok {
				continue
			}
			oldRem, newRem = 0, 0
		}
		if header, ok := strings.CutPrefix(line, "diff --git "); ok {
			paths = appendGitHeaderPaths(paths, header)
			continue
		}
		if oldPath, _, ok := parseUnifiedFileHeader(line, "--- "); ok && i+1 < len(lines) {
			if newPath, _, ok2 := parseUnifiedFileHeader(strings.TrimSuffix(lines[i+1], "\r"), "+++ "); ok2 {
				cleanOld, cleanNew, _ := stripUnifiedABPaths(oldPath, newPath)
				if cleanOld != "" && cleanOld != unifiedDiffNullPath {
					paths = append(paths, cleanOld)
				}
				if cleanNew != "" && cleanNew != unifiedDiffNullPath {
					paths = append(paths, cleanNew)
				}
				i++
				continue
			}
		}
		for _, prefix := range []string{"rename from ", "rename to ", "copy from ", "copy to "} {
			if raw, ok := strings.CutPrefix(line, prefix); ok {
				if parsed, valid := parseWholeUnifiedPath(raw); valid {
					paths = append(paths, parsed)
				}
			}
		}
		if oldCount, newCount, ok := parseUnifiedHunkLine(line); ok {
			oldRem, newRem = oldCount, newCount
		}
	}
	return paths
}

func splitPatchLines(patch string) ([]string, bool) {
	if patch == "" {
		return nil, false
	}
	trailing := strings.HasSuffix(patch, "\n")
	trimmed := strings.TrimSuffix(patch, "\n")
	return strings.Split(trimmed, "\n"), trailing
}

func parseUnifiedHunkLine(line string) (uint64, uint64, bool) {
	matches := unifiedHunkHeaderPattern.FindStringSubmatch(line)
	if matches == nil {
		return 0, 0, false
	}
	oldCount, ok := parseOptionalHunkCount(matches[2])
	if !ok {
		return 0, 0, false
	}
	newCount, ok := parseOptionalHunkCount(matches[4])
	if !ok {
		return 0, 0, false
	}
	return oldCount, newCount, true
}

func parseOptionalHunkCount(raw string) (uint64, bool) {
	if raw == "" {
		return 1, true
	}
	count, err := strconv.ParseUint(raw, 10, 32)
	return count, err == nil
}

func advanceUnifiedHunkLine(line string, oldRem, newRem uint64) (uint64, uint64, bool) {
	switch {
	case strings.HasPrefix(line, " "):
		if oldRem == 0 || newRem == 0 {
			return 0, 0, false
		}
		return oldRem - 1, newRem - 1, true
	case strings.HasPrefix(line, "-"):
		if oldRem == 0 {
			return 0, 0, false
		}
		return oldRem - 1, newRem, true
	case strings.HasPrefix(line, "+"):
		if newRem == 0 {
			return 0, 0, false
		}
		return oldRem, newRem - 1, true
	case line == unifiedNoNewlineMarker:
		return oldRem, newRem, true
	default:
		return 0, 0, false
	}
}

func parseUnifiedFileHeader(line, prefix string) (string, string, bool) {
	value, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return "", "", false
	}
	if strings.HasPrefix(value, `"`) {
		name, rest, valid := parseQuotedUnifiedPath(value)
		if !valid || (rest != "" && !strings.HasPrefix(rest, "\t")) {
			return "", "", false
		}
		return name, rest, true
	}
	name, rest, hasTab := strings.Cut(value, "\t")
	if name != unifiedDiffNullPath && !validUnifiedPatchPath(name) {
		return "", "", false
	}
	if hasTab {
		return name, "\t" + rest, true
	}
	return name, "", true
}

func parseWholeUnifiedPath(raw string) (string, bool) {
	if strings.HasPrefix(raw, `"`) {
		name, rest, ok := parseQuotedUnifiedPath(raw)
		return name, ok && rest == ""
	}
	return raw, !strings.ContainsRune(raw, '"') && validUnifiedPatchPath(raw)
}

func parseQuotedUnifiedPath(raw string) (string, string, bool) {
	for i := 1; i < len(raw); i++ {
		if raw[i] == '\\' {
			i++
			if i >= len(raw) {
				return "", "", false
			}
			continue
		}
		if raw[i] == '"' {
			name, err := strconv.Unquote(raw[:i+1])
			return name, raw[i+1:], err == nil && validUnifiedPatchPath(name)
		}
	}
	return "", "", false
}

func validUnifiedPatchPath(name string) bool {
	if name == "" || len(name) > maxUnifiedPatchPathLen || !utf8.ValidString(name) ||
		path.IsAbs(name) || path.Clean(name) != name || strings.ContainsAny(name, "\x00\r\n\t\\:") {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if component == "." || component == ".." || component == ".git" {
			return false
		}
	}
	return true
}

func stripUnifiedABPaths(oldPath, newPath string) (string, string, bool) {
	hasAB := (oldPath == unifiedDiffNullPath || strings.HasPrefix(oldPath, "a/")) &&
		(newPath == unifiedDiffNullPath || strings.HasPrefix(newPath, "b/")) &&
		(oldPath != unifiedDiffNullPath || newPath != unifiedDiffNullPath)
	if !hasAB {
		return oldPath, newPath, false
	}
	cleanOld, cleanNew := oldPath, newPath
	if cleanOld != unifiedDiffNullPath {
		cleanOld = strings.TrimPrefix(cleanOld, "a/")
	}
	if cleanNew != unifiedDiffNullPath {
		cleanNew = strings.TrimPrefix(cleanNew, "b/")
	}
	return cleanOld, cleanNew, true
}

func normalizeUnifiedHeaderPair(
	rawOld, rawNew, oldPath, oldSuffix, newPath, newSuffix string,
) (string, string, string) {
	cleanOld, cleanNew, hasAB := stripUnifiedABPaths(oldPath, newPath)
	if hasAB {
		return rawOld, rawNew, ""
	}
	oldOut := "--- " + unifiedDiffNullPath + oldSuffix
	if cleanOld != unifiedDiffNullPath {
		oldOut = "--- " + formatPrefixedPatchPath("a/", cleanOld) + oldSuffix
	}
	newOut := "+++ " + unifiedDiffNullPath + newSuffix
	if cleanNew != unifiedDiffNullPath {
		newOut = "+++ " + formatPrefixedPatchPath("b/", cleanNew) + newSuffix
	}
	gitOld, gitNew := cleanOld, cleanNew
	if gitOld == unifiedDiffNullPath {
		gitOld = cleanNew
	}
	if gitNew == unifiedDiffNullPath {
		gitNew = cleanOld
	}
	gitOut := "diff --git " + formatPrefixedPatchPath("a/", gitOld) + " " + formatPrefixedPatchPath("b/", gitNew)
	return oldOut, newOut, gitOut
}

func formatPrefixedPatchPath(prefix, relPath string) string {
	full := prefix + relPath
	if strings.ContainsAny(full, "\"\\\t\n\r") {
		return strconv.Quote(full)
	}
	return full
}

func appendGitHeaderPaths(paths []string, header string) []string {
	var oldRaw, newRaw string
	if strings.HasPrefix(header, `"`) {
		first, rest, ok := parseQuotedUnifiedPath(header)
		if !ok || !strings.HasPrefix(rest, " ") {
			return paths
		}
		second, ok := parseWholeUnifiedPath(rest[1:])
		if !ok {
			return paths
		}
		oldRaw, newRaw = first, second
	} else {
		middle := len(header) / 2
		if len(header)%2 != 1 || header[middle] != ' ' {
			return paths
		}
		oldOk := validUnifiedPatchPath(header[:middle])
		newOk := validUnifiedPatchPath(header[middle+1:])
		if !oldOk || !newOk {
			return paths
		}
		oldRaw, newRaw = header[:middle], header[middle+1:]
	}
	cleanOld, cleanNew, _ := stripUnifiedABPaths(oldRaw, newRaw)
	if cleanOld != "" {
		paths = append(paths, cleanOld)
	}
	if cleanNew != "" && cleanNew != cleanOld {
		paths = append(paths, cleanNew)
	}
	return paths
}
