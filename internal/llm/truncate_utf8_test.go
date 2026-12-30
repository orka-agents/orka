package llm

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateValueKeepsWholeCharacters(t *testing.T) {
	got := truncateValue("x" + strings.Repeat("é", maxValueLen))
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "é…") {
		t.Fatalf("truncateValue() = %q, want whole characters", got)
	}
}
