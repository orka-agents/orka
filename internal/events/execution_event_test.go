package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRedactExecutionEventTextCoversSecrets(t *testing.T) {
	bearerValue := fakeDashToken("bearer")
	txnValue := fakeDashToken("txn")
	cookieValue := fakeDashToken("cookie")
	openAIKey := fakeOpenAIKey()
	githubKey := fakeGitHubKey()
	anthropicKey := fakeAnthropicKey()
	jwt := fakeJWT()
	githubAuthValue := fakeDashToken("github-auth")
	apiKeyAuthValue := fakeDashToken("api-key-auth")
	input := strings.Join([]string{
		"Authorization: Bearer " + bearerValue,
		"Authorization: token " + githubAuthValue,
		"Authorization: ApiKey " + apiKeyAuthValue,
		"Transaction-Token: " + txnValue,
		"Co" + "okie: sessionid=" + cookieValue + "; theme=dark",
		`api` + `_k` + `ey="` + openAIKey + `"`,
		githubKey,
		anthropicKey,
		jwt,
	}, "\n")
	got := RedactExecutionEventText(input)
	for _, leaked := range []string{
		bearerValue,
		githubAuthValue,
		apiKeyAuthValue,
		txnValue,
		cookieValue,
		openAIKey,
		githubKey,
		anthropicKey,
		jwt[:8],
	} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactExecutionEventText leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, ExecutionEventRedactedValue) {
		t.Fatalf("RedactExecutionEventText() = %q, want redaction marker", got)
	}
}

func TestRedactExecutionEventTextStripsURLQueriesAndFragments(t *testing.T) {
	capabilityURL := "https://account.blob.core.windows.net/output.txt?sp=r&sig=usable-secret#download"
	schemeRelativeURL := "//account.blob.core.windows.net/output.txt?sp=r&sig=scheme-relative-secret#download"
	rootRelativeURL := "/api/artifacts/output?sig=root-relative-secret#download"
	pathRelativeURL := "artifacts/output?sig=path-relative-secret#download"
	singleRelativeURL := "output?sig=single-relative-secret#download"
	singleFragmentURL := "callback#single-fragment-secret"
	queryRelativeURL := "?sig=query-relative-secret#refresh"
	malformedURL := "https://example.test/%zz?sig=malformed-secret"
	userinfoURL := "//alice:scheme-relative-password@example.com/output.txt"
	got := RedactExecutionEventText("download " + capabilityURL + ", mirror " + schemeRelativeURL +
		"; root " + rootRelativeURL + "; path " + pathRelativeURL + "; file " + singleRelativeURL +
		"; callback " + singleFragmentURL + "; refresh " + queryRelativeURL +
		"; malformed " + malformedURL +
		"; authenticated mirror " + userinfoURL + "; then open https://example.com/docs and /docs/getting-started.")
	for _, leaked := range []string{
		"sig=", "usable-secret", "scheme-relative-secret", "root-relative-secret", "path-relative-secret",
		"single-relative-secret", "single-fragment-secret", "query-relative-secret",
		"malformed-secret", "%zz", "#download", "#refresh", "alice", "scheme-relative-password",
	} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactExecutionEventText leaked %q in %q", leaked, got)
		}
	}
	query := "?" + ExecutionEventRedactedValue
	fragment := "#" + ExecutionEventRedactedValue
	if !strings.Contains(got, "https://account.blob.core.windows.net/output.txt"+query+fragment+",") ||
		!strings.Contains(got, "//account.blob.core.windows.net/output.txt"+query+fragment+";") ||
		!strings.Contains(got, "/api/artifacts/output"+query+fragment+";") ||
		!strings.Contains(got, "artifacts/output"+query+fragment+";") ||
		!strings.Contains(got, "file output"+query+fragment+";") ||
		!strings.Contains(got, "callback callback"+fragment+";") ||
		!strings.Contains(got, "refresh "+query+fragment+";") ||
		!strings.Contains(got, "malformed "+ExecutionEventRedactedValue+";") ||
		!strings.Contains(got, "//"+ExecutionEventRedactedValue+"@example.com/output.txt;") ||
		!strings.Contains(got, "https://example.com/docs") ||
		!strings.Contains(got, "/docs/getting-started.") {
		t.Fatalf("RedactExecutionEventText() = %q", got)
	}
}

func TestRedactExecutionEventTextMarksRemovedURLParts(t *testing.T) {
	marker := ExecutionEventRedactedValue
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "fragment in a command keeps surrounding text",
			input: "cat notes#section; echo done",
			want:  "cat notes#" + marker + "; echo done",
		},
		{
			name:  "fragment span ends at whitespace",
			input: "echo first#second;third fourth",
			want:  "echo first#" + marker + " fourth",
		},
		{
			name:  "relative query keeps the pipeline",
			input: "ls dir/file?x=1&y=2 | wc -l",
			want:  "ls dir/file?" + marker + " | wc -l",
		},
		{
			name:  "absolute URL query and fragment",
			input: "open https://example.com/a?b=c#d && echo ok",
			want:  "open https://example.com/a?" + marker + "#" + marker + " && echo ok",
		},
		{
			name:  "root relative query",
			input: "fetch /v1/items?page=2 then stop",
			want:  "fetch /v1/items?" + marker + " then stop",
		},
		{
			name:  "empty query and fragment delimiters stay",
			input: "see docs/page?#",
			want:  "see docs/page?#",
		},
		{
			name:  "trailing punctuation stays outside the marker",
			input: "(read guide/intro#setup).",
			want:  "(read guide/intro#" + marker + ").",
		},
		{
			name:  "markdown emphasis stays outside the marker",
			input: "**see guide/intro?step=2**",
			want:  "**see guide/intro?" + marker + "**",
		},
		{
			name:  "fragment at the end of a title",
			input: "Read docs/guide.md#install",
			want:  "Read docs/guide.md#" + marker,
		},
		{
			name:  "query at the end of a title",
			input: "Fetch https://example.com/items?page=2",
			want:  "Fetch https://example.com/items?" + marker,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactExecutionEventText(tc.input)
			if got != tc.want {
				t.Fatalf("RedactExecutionEventText(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if again := RedactExecutionEventText(got); again != got {
				t.Fatalf("RedactExecutionEventText is not stable: %q became %q", got, again)
			}
			if joined := RedactExecutionEventText(got + "secretvalue"); strings.HasSuffix(got, ExecutionEventRedactedValue) && strings.Contains(joined, "secretvalue") {
				t.Fatalf("RedactExecutionEventText kept text glued after a marker: %q", joined)
			}
		})
	}
}

func TestRedactExecutionEventTextKeepsQueryRedactedAfterEarlierMarker(t *testing.T) {
	marker := ExecutionEventRedactedValue
	chatToken := "xox" + "b-0123456789-Ab_c"
	pemBlock := "-----BEGIN " + "PRIVATE KEY-----MIIabc-----END " + "PRIVATE KEY-----"
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "token key before more parameters",
			input: "open https://example.com/p?" + fakeOpenAIKey() + "&state=fixture-value done",
			want:  "open https://example.com/p?" + marker + " done",
		},
		{
			name:  "partially matched token before more parameters",
			input: "open https://example.com/cb?" + chatToken + "&code=fixture-value done",
			want:  "open https://example.com/cb?" + marker + " done",
		},
		{
			name:  "partially matched token in a fragment",
			input: "open https://example.com/cb#" + chatToken + "&access=fixture-value done",
			want:  "open https://example.com/cb#" + marker + " done",
		},
		{
			name:  "partially matched token before a nested authority",
			input: "open https://example.com/?" + chatToken + "1//user:fixture-value@other.example/x done",
			want:  "open https://example.com/?" + marker + " done",
		},
		{
			name:  "private key block before more parameters",
			input: "open https://example.com/cb?" + pemBlock + "abc&code=fixture-value done",
			want:  "open https://example.com/cb?" + marker + " done",
		},
		{
			name:  "partially matched token before trailing underscore",
			input: "open https://example.com/?" + "xox" + "b-0123456789-Abc_",
			want:  "open https://example.com/?" + marker,
		},
		{
			name:  "partially matched fragment token before trailing underscore",
			input: "open https://example.com/#" + "xox" + "b-0123456789-Abc_ done",
			want:  "open https://example.com/#" + marker + " done",
		},
		{
			name:  "query value ending in underscores",
			input: "open https://example.com/?abc___",
			want:  "open https://example.com/?" + marker,
		},
		{
			name:  "relative query value ending in underscores",
			input: "see https://example.com/path?q=___ done",
			want:  "see https://example.com/path?" + marker + " done",
		},
		{
			name:  "query value ending in an asterisk after closed emphasis",
			input: "**bold** then https://example.com/?tok* done",
			want:  "**bold** then https://example.com/?" + marker + " done",
		},
		{
			name:  "strong emphasis around a relative link",
			input: "**see guide/intro?step=2**",
			want:  "**see guide/intro?" + marker + "**",
		},
		{
			name:  "underscore before a newline is not an emphasis opener",
			input: "_\n/a?x=1_ done",
			want:  "_\n/a?" + marker + " done",
		},
		{
			name:  "underscore emphasis around a link",
			input: "__open https://example.com/?code=abc__.",
			want:  "__open https://example.com/?" + marker + "__.",
		},
		{
			name:  "literal marker before more parameters",
			input: "open https://example.com/cb?" + marker + "x&code=fixture-value done",
			want:  "open https://example.com/cb?" + marker + " done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactExecutionEventText(tc.input)
			if strings.Contains(got, "fixture-value") || got != tc.want {
				t.Fatalf("RedactExecutionEventText(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRedactExecutionEventTextKeepsAuthorityAfterMarkedParts(t *testing.T) {
	marker := ExecutionEventRedactedValue
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "scheme relative URL with credentials and port",
			input: "fetch //builder:credential-value@example.com:8080/p?q=1 now",
			want:  "fetch //" + marker + "@example.com:8080/p?" + marker + " now",
		},
		{
			name:  "scheme relative URL with an IPv6 host",
			input: "fetch //[::1]:80/p?q=1 now",
			want:  "fetch //[::1]:80/p?" + marker + " now",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactExecutionEventText(tc.input); got != tc.want {
				t.Fatalf("RedactExecutionEventText(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRedactExecutionEventTextRedactsURLCredentials(t *testing.T) {
	marker := ExecutionEventRedactedValue
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "absolute URL with user and password",
			input: "git clone https://builder:credential-value@example.com/repo.git now",
			want:  "git clone https://" + marker + "@example.com/repo.git now",
		},
		{
			name:  "scheme relative URL with user only",
			input: "mirror //builder@example.com/path",
			want:  "mirror //" + marker + "@example.com/path",
		},
		{
			name:  "credentials with query and fragment",
			input: "get https://builder:credential-value@example.com/p?k=v#f done",
			want:  "get https://" + marker + "@example.com/p?" + marker + "#" + marker + " done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactExecutionEventText(tc.input)
			if strings.Contains(got, "builder") || strings.Contains(got, "credential-value") {
				t.Fatalf("RedactExecutionEventText(%q) leaked credentials in %q", tc.input, got)
			}
			if got != tc.want {
				t.Fatalf("RedactExecutionEventText(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if again := RedactExecutionEventText(got); again != got {
				t.Fatalf("RedactExecutionEventText is not stable: %q became %q", got, again)
			}
		})
	}
}

func TestRedactExecutionEventJSONPayload(t *testing.T) {
	bearerValue := fakeDashToken("bearer")
	cookieValue := fakeDashToken("cookie")
	openAIKey := fakeOpenAIKey()
	txnValue := fakeDashToken("txn")
	jwt := fakeJWT()
	contentBytes, err := json.Marshal(map[string]any{
		"headers": map[string]any{
			"Authorization": "Bearer " + bearerValue,
			"Cookie":        "sessionid=" + cookieValue,
		},
		"apiKey":  openAIKey,
		"message": "token " + jwt,
		"nested":  []any{map[string]any{"transaction_token": txnValue}},
		"benign":  "preserve me",
	})
	if err != nil {
		t.Fatalf("marshal test content: %v", err)
	}
	payload, err := SanitizeExecutionEventPayload("", json.RawMessage(contentBytes), "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	encoded := string(payload.Content)
	for _, leaked := range []string{bearerValue, cookieValue, openAIKey, jwt[:8], txnValue} {
		if strings.Contains(encoded, leaked) {
			t.Fatalf("SanitizeExecutionEventPayload leaked %q in %s", leaked, encoded)
		}
	}
	if !strings.Contains(encoded, "preserve me") {
		t.Fatalf("SanitizeExecutionEventPayload() = %s, want benign value preserved", encoded)
	}
	if !json.Valid(payload.Content) {
		t.Fatalf("sanitized content is not valid JSON: %s", payload.Content)
	}
}

func TestRedactExecutionEventJSONPreservesTokenUsageFields(t *testing.T) {
	content := json.RawMessage(`{"promptTokens":12,"completion_tokens":5,"cachedInputTokens":3,"totalTokenCount":17}`)
	payload, err := SanitizeExecutionEventPayload("", content, "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	var got map[string]int
	if err := json.Unmarshal(payload.Content, &got); err != nil {
		t.Fatalf("unmarshal sanitized content: %v", err)
	}
	if got["promptTokens"] != 12 || got["completion_tokens"] != 5 || got["cachedInputTokens"] != 3 || got["totalTokenCount"] != 17 {
		t.Fatalf("token usage fields = %#v, want numeric values preserved", got)
	}
}

func TestRedactExecutionEventJSONRedactsNonNumericTokenUsageFields(t *testing.T) {
	content := json.RawMessage(`{
		"inputTokens":"opaque-value",
		"outputTokens":true,
		"cachedInputTokens":{"value":3},
		"totalTokenCount":17
	}`)
	payload, err := SanitizeExecutionEventPayload("", content, "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(payload.Content, &got); err != nil {
		t.Fatalf("unmarshal sanitized content: %v", err)
	}
	for _, key := range []string{"inputTokens", "outputTokens", "cachedInputTokens"} {
		if got[key] != ExecutionEventRedactedValue {
			t.Fatalf("%s = %#v, want redacted", key, got[key])
		}
	}
	if got["totalTokenCount"] != float64(17) {
		t.Fatalf("numeric totalTokenCount = %#v, want 17", got["totalTokenCount"])
	}
}

func TestTruncateExecutionEventJSONPayloadBeforeDecode(t *testing.T) {
	content := json.RawMessage(`{"data":"` + strings.Repeat("x", MaxExecutionEventContentJSONBytes+100))
	payload, err := SanitizeExecutionEventPayload("", content, "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	if payload.Truncation == nil || !payload.Truncation.ContentJSONTruncated {
		t.Fatalf("Truncation metadata = %#v, want content JSON truncated", payload.Truncation)
	}
	if payload.Truncation.ContentJSONOriginalBytes != 0 {
		t.Fatalf("ContentJSONOriginalBytes = %d, want omitted for raw oversized input", payload.Truncation.ContentJSONOriginalBytes)
	}
	var contentBody map[string]any
	if err := json.Unmarshal(payload.Content, &contentBody); err != nil {
		t.Fatalf("unmarshal truncated content: %v", err)
	}
	if _, ok := contentBody["originalBytes"]; ok {
		t.Fatalf("truncated raw oversized content exposes originalBytes: %s", payload.Content)
	}
}

func TestTruncateExecutionEventJSONPayloadOmitsRawSecretPreview(t *testing.T) {
	apiValue := fakeOpenAIKey()
	content := json.RawMessage(`{"apiKey":"` + apiValue + `","data":"` +
		strings.Repeat("x", MaxExecutionEventContentJSONBytes+100))
	payload, err := SanitizeExecutionEventPayload("", content, "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	if strings.Contains(string(payload.Content), apiValue) {
		t.Fatalf("oversized content leaked key-based secret in preview: %s", payload.Content)
	}
}

func TestTruncateExecutionEventPayloadFields(t *testing.T) {
	payload, err := SanitizeExecutionEventPayload(
		strings.Repeat("s", MaxExecutionEventSummaryChars+10),
		nil,
		strings.Repeat("c", MaxExecutionEventContentTextChars+10),
	)
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	if payload.Truncation == nil || !payload.Truncation.SummaryTruncated || !payload.Truncation.ContentTextTruncated {
		t.Fatalf("Truncation metadata = %#v, want summary and contentText truncated", payload.Truncation)
	}
	if got := len([]rune(payload.Summary)); got > MaxExecutionEventSummaryChars {
		t.Fatalf("summary chars = %d, want <= %d", got, MaxExecutionEventSummaryChars)
	}
	if got := len([]rune(payload.ContentText)); got > MaxExecutionEventContentTextChars {
		t.Fatalf("contentText chars = %d, want <= %d", got, MaxExecutionEventContentTextChars)
	}
}

func TestTruncateExecutionEventJSONPayload(t *testing.T) {
	content := json.RawMessage(`{"data":"` + strings.Repeat("x", MaxExecutionEventContentJSONBytes+100) + `"}`)
	payload, err := SanitizeExecutionEventPayload("", content, "")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	if payload.Truncation == nil || !payload.Truncation.ContentJSONTruncated {
		t.Fatalf("Truncation metadata = %#v, want content JSON truncated", payload.Truncation)
	}
	var truncated map[string]any
	if err := json.Unmarshal(payload.Content, &truncated); err != nil {
		t.Fatalf("truncated content unmarshal: %v", err)
	}
	if truncated["truncated"] != true {
		t.Fatalf("truncated content = %#v, want truncated marker", truncated)
	}
}

func TestRedactExecutionEventPayloadPreservesShortBenignContent(t *testing.T) {
	content := json.RawMessage(`{"message":"hello","count":2}`)
	payload, err := SanitizeExecutionEventPayload("short summary", content, "short text")
	if err != nil {
		t.Fatalf("SanitizeExecutionEventPayload() error = %v", err)
	}
	if payload.Truncation != nil {
		t.Fatalf("Truncation = %#v, want nil", payload.Truncation)
	}
	if payload.Summary != "short summary" || payload.ContentText != "short text" {
		t.Fatalf("payload = %#v, want short fields preserved", payload)
	}
	if string(payload.Content) != `{"count":2,"message":"hello"}` && string(payload.Content) != `{"message":"hello","count":2}` {
		t.Fatalf("content = %s, want benign JSON preserved", payload.Content)
	}
}

func fakeDashToken(prefix string) string {
	return strings.Join([]string{prefix, "value", "for", "redaction"}, "-")
}

func fakeOpenAIKey() string {
	return strings.Join([]string{"sk", "test12345678901234567890"}, "-")
}

func fakeAnthropicKey() string {
	return strings.Join([]string{"sk", "ant", "api03", "1234567890abcdefghijklmnopqrstuvwxyz"}, "-")
}

func fakeGitHubKey() string {
	return "github" + "_pat_" + "1234567890abcdefghijklmnopqrstuvwxyz"
}

func fakeJWT() string {
	return strings.Join([]string{
		"ey" + "JhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
		"ey" + "JzdWIiOiJ0YXNrIiwiYXVkIjoib3JrYSJ9",
		"signaturevalue1234567890",
	}, ".")
}

func TestSanitizeExecutionEventJSONRedactsSecretKeys(t *testing.T) {
	github := "ghp_" + strings.Repeat("a", 36)
	jwt := "eyJ" + strings.Repeat("b", 12) + "." + strings.Repeat("c", 12) + "." + strings.Repeat("d", 12)
	content := fmt.Sprintf(`{"properties":{%q:"x",%q:"y","adminPassword":"z","location":"eastus"}}`, github, jwt)
	sanitized, _, err := SanitizeExecutionEventJSON(json.RawMessage(content))
	if err != nil {
		t.Fatal(err)
	}
	out := string(sanitized)
	if strings.Contains(out, github) || strings.Contains(out, jwt) {
		t.Fatalf("a credential key survived sanitization: %s", out)
	}
	var decoded struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(sanitized, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Properties) != 4 {
		t.Fatalf("properties = %v, want both redacted keys kept apart beside adminPassword and location", decoded.Properties)
	}
	if decoded.Properties["location"] != "eastus" {
		t.Fatalf("an ordinary key or value changed: %s", out)
	}
	if _, ok := decoded.Properties["adminPassword"]; !ok {
		t.Fatalf("a key naming a secret, which is not one, was dropped: %s", out)
	}
}

func TestSanitizeExecutionEventJSONKeepsKeysThatCollideWithARedactedKey(t *testing.T) {
	sanitized, _, err := SanitizeExecutionEventJSON(json.RawMessage(`{"password=1234":"a","password=[REDACTED]":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(sanitized, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 2 || strings.Contains(string(sanitized), "1234") {
		t.Fatalf("sanitized = %s, want both fields kept and the secret redacted", sanitized)
	}
}

func TestRedactExecutionEventResultTextPreservesFieldsBetweenURLRewriteAndSplitSecret(t *testing.T) {
	for input, want := range map[string]string{
		`{"url":"https://example.test/a?x=1","severity":"critical","parts":["the token is ","synthetic-private-value"],"tail":"kept"}`: `{"url":"https://example.test/a?[REDACTED]","severity":"critical","parts":["the token is ","[REDACTED]"],"tail":"kept"}`,
		`{"steps":["https://example.test/a?x=1","critical"]}`:                                                                          `{"steps":["[REDACTED]","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?x=1"," critical"]}`:                                                                         `{"steps":["https://example.test/a?[REDACTED]"," critical"]}`,
		`{"steps":["https://example.test/a?opaque=first-half","private-tail"]}`:                                                        `{"steps":["[REDACTED]","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?opaque=","synthetic-private-value"]}`:                                                       `{"steps":["[REDACTED]","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?opaque=","first","synthetic-private-value"]}`:                                               `{"steps":["[REDACTED]","[REDACTED]","[REDACTED]"]}`,
		`{"headers":["Authorization: Bear","er synthetic-private-tail"]}`:                                                              `{"headers":["[REDACTED]","[REDACTED]"]}`,
		`"Cookie: [REDACTED]"`:                               `"Cookie: [REDACTED]"`,
		`"Cookie: sessionid=synthetic-private-value"`:        `"Cookie: [REDACTED]"`,
		`{"severity?x=1":"reference","severity":"critical"}`: `{"severity?[REDACTED]":"reference","severity":"critical"}`,
		`{"severity":"critical","severity?x=1":"reference"}`: `{"severity":"critical","severity?[REDACTED]":"reference"}`,
	} {
		if got := RedactExecutionEventResultText(input); got != want {
			t.Fatalf("RedactExecutionEventResultText(%s) = %s, want %s", input, got, want)
		}
	}
}

func TestRedactExecutionEventTextRedactsValuesAfterALiteralMarker(t *testing.T) {
	marker := ExecutionEventRedactedValue
	for _, tc := range []struct{ input, want string }{
		{"see https://h.example/p?" + marker + "s3cretTokenValue1234 now", "see https://h.example/p?" + marker + " now"},
		{"see https://h.example/p#" + marker + "s3cretTokenValue1234 now", "see https://h.example/p#" + marker + " now"},
		{"see /p?" + marker + "s3cretTokenValue1234 now", "see /p?" + marker + " now"},
		{"see https://h.example/p?" + marker + "abcdefghijklmnopqrstuvwxyzabc now", "see https://h.example/p?" + marker + " now"},
		{"see https://h.example/p?" + marker + "secretvalue now", "see https://h.example/p?" + marker + " now"},
		{"see https://h.example/p#" + marker + "secretvalue now", "see https://h.example/p#" + marker + " now"},
	} {
		if got := RedactExecutionEventText(tc.input); got != tc.want {
			t.Errorf("RedactExecutionEventText(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestRedactExecutionEventTextStaysLinearOnManyTrailingEmphasisURLs(t *testing.T) {
	t.Parallel()
	input := strings.Repeat(" /a*_", 80000)
	started := time.Now()
	redacted := RedactExecutionEventText(input)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("redacting %d bytes took %s", len(input), elapsed)
	}
	if !strings.Contains(redacted, "/a*_") {
		t.Fatalf("redaction changed unmatched paths: %q", redacted[:64])
	}
}
