package worker

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestToolHTTPErrorBodyKeepsWholeCharacters(t *testing.T) {
	got := redactToolHTTPErrorBody("x" + strings.Repeat("é", toolHTTPErrorBodyLimit))
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "é...[truncated]") {
		t.Fatalf("error body ends with %q, want whole characters", got[len(got)-20:])
	}
}
