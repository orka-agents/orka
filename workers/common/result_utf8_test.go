package common

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateSummaryKeepsWholeCharacters(t *testing.T) {
	got := TruncateSummary(strings.Repeat("é", 10), 5)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "éé\n[summary truncated, full summary: 20 chars]") {
		t.Fatalf("TruncateSummary() = %q, want whole characters", got)
	}
}
