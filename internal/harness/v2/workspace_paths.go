package v2

import (
	"path"
	"strings"
)

func WorkspaceDeltaPathAllowed(changedPath string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, patternValue := range patterns {
		patternValue = strings.TrimPrefix(strings.TrimSpace(patternValue), "./")
		if strings.HasSuffix(patternValue, "/**") && strings.HasPrefix(changedPath, strings.TrimSuffix(patternValue, "**")) {
			return true
		}
		if workspaceDeltaPatternMatches(patternValue, changedPath) {
			return true
		}
		if strings.TrimSuffix(patternValue, "/") == strings.TrimSuffix(changedPath, "/") {
			return true
		}
	}
	return false
}

func WorkspaceDeltaRepositoryControlPath(changedPath string) bool {
	lower := strings.ToLower(strings.TrimPrefix(changedPath, "./"))
	return strings.HasPrefix(lower, ".github/workflows/") ||
		strings.HasPrefix(lower, "config/rbac/") ||
		(strings.HasPrefix(lower, "charts/") && strings.Contains(lower, "secret"))
}

func workspaceDeltaPatternMatches(patternValue, changedPath string) bool {
	if !strings.Contains(patternValue, "**") {
		matched, err := path.Match(patternValue, changedPath)
		return err == nil && matched
	}
	return workspaceDeltaSegmentsMatch(strings.Split(patternValue, "/"), strings.Split(changedPath, "/"))
}

func workspaceDeltaSegmentsMatch(patternSegments, pathSegments []string) bool {
	patternIndex, pathIndex := 0, 0
	starPattern, starPath := -1, 0
	for pathIndex < len(pathSegments) {
		switch {
		case patternIndex < len(patternSegments) && patternSegments[patternIndex] == "**":
			starPattern, starPath = patternIndex, pathIndex
			patternIndex++
		case patternIndex < len(patternSegments) && workspaceDeltaSegmentMatches(patternSegments[patternIndex], pathSegments[pathIndex]):
			patternIndex++
			pathIndex++
		case starPattern >= 0:
			starPath++
			pathIndex = starPath
			patternIndex = starPattern + 1
		default:
			return false
		}
	}
	for patternIndex < len(patternSegments) && patternSegments[patternIndex] == "**" {
		patternIndex++
	}
	return patternIndex == len(patternSegments)
}

func workspaceDeltaSegmentMatches(pattern, segment string) bool {
	matched, err := path.Match(pattern, segment)
	return err == nil && matched
}
