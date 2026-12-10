package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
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
	if !strings.Contains(got, "https://account.blob.core.windows.net/output.txt,") ||
		!strings.Contains(got, "//account.blob.core.windows.net/output.txt;") ||
		!strings.Contains(got, "/api/artifacts/output;") ||
		!strings.Contains(got, "artifacts/output;") ||
		!strings.Contains(got, "output;") ||
		!strings.Contains(got, "callback;") ||
		!strings.Contains(got, "malformed "+ExecutionEventRedactedValue+";") ||
		!strings.Contains(got, "//example.com/output.txt;") ||
		!strings.Contains(got, "https://example.com/docs") ||
		!strings.Contains(got, "/docs/getting-started.") {
		t.Fatalf("RedactExecutionEventText() = %q", got)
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
		`{"url":"https://example.test/a?x=1","severity":"critical","parts":["the token is ","synthetic-private-value"],"tail":"kept"}`: `{"url":"https://example.test/a","severity":"critical","parts":["the token is ","[REDACTED]"],"tail":"kept"}`,
		`{"steps":["https://example.test/a?x=1","critical"]}`:                                                                          `{"steps":["https://example.test/a","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?x=1"," critical"]}`:                                                                         `{"steps":["https://example.test/a"," critical"]}`,
		`{"steps":["https://example.test/a?opaque=first-half","private-tail"]}`:                                                        `{"steps":["https://example.test/a","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?opaque=","synthetic-private-value"]}`:                                                       `{"steps":["https://example.test/a","[REDACTED]"]}`,
		`{"steps":["https://example.test/a?opaque=","first","synthetic-private-value"]}`:                                               `{"steps":["https://example.test/a","[REDACTED]","[REDACTED]"]}`,
		`{"headers":["Authorization: Bear","er synthetic-private-tail"]}`:                                                              `{"headers":["[REDACTED]","[REDACTED]"]}`,
		`"Cookie: [REDACTED]"`:                               `"Cookie: [REDACTED]"`,
		`"Cookie: sessionid=synthetic-private-value"`:        `"Cookie: [REDACTED]"`,
		`{"severity?x=1":"reference","severity":"critical"}`: `{"severity (2)":"reference","severity":"critical"}`,
		`{"severity":"critical","severity?x=1":"reference"}`: `{"severity":"critical","severity (2)":"reference"}`,
	} {
		if got := RedactExecutionEventResultText(input); got != want {
			t.Fatalf("RedactExecutionEventResultText(%s) = %s, want %s", input, got, want)
		}
	}
}
