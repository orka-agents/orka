//go:build !linux

package controller

import (
	"testing"
	"time"
)

func measureRepositoryMonitorEvidenceSanitizer(_ *testing.T, input string) time.Duration {
	start := time.Now()
	_, _ = repositoryMonitorEvidenceSanitizedLines(input, len(input))
	return time.Since(start)
}
