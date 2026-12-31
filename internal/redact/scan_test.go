package redact

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

var scanFragments = []string{
	"authorization", "Proxy-Authorization", "set-cookie", "Cookie", "txn-token", "token", "TOKEN", "secret", "password",
	"api key", "api\nkey", "apikey", "api_key", "client_secret", "private-key", "pwd", "credential", " is ", " IS\n",
	":", "=", ": ", " = ", ":\n", "\"", "'", "\\\"", "\\", "[", "]", ",", " ", "\n", "\r\n", "\t", "\f", "\v", "\x00",
	"Bearer ", "digest ", "basic\t", "abc", "x=1", "a=\"b\"", "a=\"b", "https://", "user:pw@", "@", "/", "?", "&", "+",
	"sig=", "signature=", "sas=", "X-Amz-Signature=", "x-goog-credential=", "/services/T0ABCDEF/", "/api/webhooks/123456/ab",
	"/webhookb2/", "AccountKey", "SharedAccessKey=", "sk-", "abcdefghijklmnopqrstuvwxyz", "ghp_", "AIza", "0123456789", "eyJ",
	"xoxb-", "npm_", "hvs.", "sk_live_", "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----", ".", "-", "_",
	"é", "\xff", "\xc5", "\u017f", "\u212a", ";", "#", "(", ">", redactedValue, "z",
}

func scanCorpus(size int) map[string]string {
	fill := func(line func(i int) string) string {
		var text strings.Builder
		for i := 0; text.Len() < size; i++ {
			text.WriteString(line(i))
		}
		return text.String()[:size]
	}
	return map[string]string{
		"log": fill(func(i int) string {
			return fmt.Sprintf("2026-01-02T03:%02d:%02dZ INFO request id=%d path=/api/v1/tasks status=200 latency=%dms\n", i/60%60, i%60, i, i%300)
		}),
		"code": fill(func(i int) string {
			return fmt.Sprintf("+\tif token := tokens[%d]; token.Valid() && len(token.ID) == %d {\n-\t\treturn fmt.Errorf(\"token: %%w\", err)\n", i, i)
		}),
		"assignments": fill(func(i int) string { return fmt.Sprintf("DB_PASSWORD_%d=value%d\n", i, i) }),
		"one line":    fill(func(i int) string { return fmt.Sprintf(`{"id":%d,"maxTokens":%d,"path":"a/b"},`, i, i) }),
	}
}

func TestSensitiveTextScanMatchesFullPatterns(t *testing.T) {
	random := rand.New(rand.NewSource(42))
	redacted := 0
	for range 100_000 {
		var text strings.Builder
		for range 1 + random.Intn(14) {
			text.WriteString(scanFragments[random.Intn(len(scanFragments))])
		}
		input := text.String()
		want := matchSensitiveText(input)
		if got := scanSensitiveText(input); !NeedsFullScan(input) && got != want {
			t.Fatalf("scan of %q = %q, want %q", input, got, want)
		}
		if want != input {
			redacted++
		}
	}
	if redacted < 10_000 {
		t.Fatalf("only %d inputs were redacted", redacted)
	}
	for name, input := range scanCorpus(64 << 10) {
		if scanSensitiveText(input) != matchSensitiveText(input) {
			t.Errorf("scan of the %s corpus differs from the full patterns", name)
		}
	}
}

func TestSensitiveTextKeepsUnicodeCaseFolds(t *testing.T) {
	for input, want := range map[string]string{
		"pa\u017f\u017fword=hunter2-value":    "pa\u017f\u017fword=" + redactedValue,
		"to\u212aen: synthetic-private-value": "to\u212aen: " + redactedValue,
	} {
		if got := SensitiveText(input); got != want {
			t.Errorf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
	}
}

func BenchmarkSensitiveText(b *testing.B) {
	for name, input := range scanCorpus(32 << 10) {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for b.Loop() {
				SensitiveText(input)
			}
		})
	}
}
