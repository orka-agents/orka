package events

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/redact"
)

var redactionFragments = []string{
	"https://", "http://", "//", "/", "?", "#", "%", "%zz", "%20", "@", "user:pw@", "host", "host:80", "a=b", "=", "&", ":", ";", ",", ".",
	"(", ")", "[", "]", "{", "}", "<", ">", "\"", "'", "`", " ", "\n", "\r\n", "\t", "\f", "\v", "\x01", "\x7f", "!",
	"_", "*", "**", "__", "_https://x/y?q=1_", "path/to", "file.go:12", "x?y", "C#", "- ", "abc", "é", "\u017f", "\u212a",
	"authorization: ", "Transaction-Token: ", "txn-token:", "cookie:", "set-cookie :\n", "token", ExecutionEventRedactedValue,
}

func redactWithFullPatterns(value string) string {
	value = matchExecutionEventHeaders(redact.SensitiveText(value))
	for _, step := range []struct {
		pattern *regexp.Regexp
		strip   func(candidate, before string) string
	}{
		{executionEventAbsoluteURLRe, stripExecutionEventURLQuery},
		{executionEventSchemeRelativeURLRe, stripPrefixedExecutionEventURLQuery},
		{executionEventPathRelativeURLRe, stripExecutionEventURLQuery},
		{executionEventSingleRelativeURLRe, stripExecutionEventURLQuery},
		{executionEventRelativeURLRe, stripPrefixedExecutionEventURLQuery},
	} {
		value = rewriteExecutionEventURLs(value, step.pattern.FindAllStringIndex(value, -1), step.strip)
	}
	return value
}

func TestExecutionEventRedactionMatchesFullPatterns(t *testing.T) {
	random := rand.New(rand.NewSource(7))
	redacted := 0
	for range 100_000 {
		var text strings.Builder
		for range 1 + random.Intn(16) {
			text.WriteString(redactionFragments[random.Intn(len(redactionFragments))])
		}
		input := text.String()
		want := redactWithFullPatterns(input)
		if got := RedactExecutionEventText(input); got != want {
			t.Fatalf("RedactExecutionEventText(%q) = %q, want %q", input, got, want)
		}
		if got, want := redactExecutionEventHeaders(input), matchExecutionEventHeaders(input); got != want {
			t.Fatalf("redactExecutionEventHeaders(%q) = %q, want %q", input, got, want)
		}
		if want != input {
			redacted++
		}
	}
	if redacted < 10_000 {
		t.Fatalf("only %d inputs were redacted", redacted)
	}
}

func TestExecutionEventHeaderRedactionKeepsMixedTransactionHeaders(t *testing.T) {
	input := "transaction-token: txn-token: transaction-token: synthetic-value"
	if got, want := redactExecutionEventHeaders(input), matchExecutionEventHeaders(input); got != want {
		t.Fatalf("redactExecutionEventHeaders(%q) = %q, want %q", input, got, want)
	}
}

func BenchmarkSanitizeExecutionEventPayload(b *testing.B) {
	for _, size := range []int{1 << 10, 32 << 10} {
		var text strings.Builder
		for i := 0; text.Len() < size; i++ {
			fmt.Fprintf(&text, "+\tif value := values[%d]; value.Valid() { // see docs/adr/%04d.md\n INFO request id=%d path=/api/v1/tasks status=200\n", i, i, i)
		}
		output := text.String()[:size]
		content, err := json.Marshal(map[string]string{"output": output})
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := SanitizeExecutionEventPayload("tool call completed", content, output); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
