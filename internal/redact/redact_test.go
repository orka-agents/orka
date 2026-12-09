/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSensitiveTextPreservesRedactedMarkdown(t *testing.T) {
	value := strings.Repeat("a", 32)
	for input, want := range map[string]string{
		"Environment assignment `API_KEY=\"" + value + "\"`.": "Environment assignment `API_KEY=\"[REDACTED]\"`.",
		"Environment assignment `API_KEY='" + value + "'`.":   "Environment assignment `API_KEY='[REDACTED]'`.",
		`{"api_key":"` + value + `","line":12}`:               `{"api_key":"[REDACTED]","line":12}`,
	} {
		if got := SensitiveText(input); got != want || SensitiveText(got) != got {
			t.Fatal("redaction changed delimiters outside the credential or was not stable on a second pass")
		}
	}
	input := "API_KEY=" + redactedValue + strings.Repeat("a", 32)
	if got := SensitiveText(input); got != "API_KEY="+redactedValue {
		t.Fatal("a credential using the redaction marker as a prefix was not fully redacted")
	}
}

func TestSensitiveTextRedactsTxnTokenHeader(t *testing.T) {
	input := `curl -H "Txn-Token: opaque-secret-token" https://orka.example.test`
	got := SensitiveText(input)
	if strings.Contains(got, "opaque-secret-token") {
		t.Fatalf("SensitiveText leaked Txn-Token value: %q", got)
	}
	if !strings.Contains(got, "Txn-Token: "+redactedValue) {
		t.Fatalf("SensitiveText() = %q, want redacted Txn-Token header", got)
	}
}

func TestSensitiveTextRedactsJWT(t *testing.T) {
	input := "token eyJhbGciOiJSUzI1NiIsInR5cCI6InR4bnRva2VuK2p3dCJ9.eyJzdWIiOiJ3b3JrbG9hZCIsInR4biI6InR4bi0xMjMifQ.signaturevalue1234567890"
	got := SensitiveText(input)
	if strings.Contains(got, "eyJhbGci") {
		t.Fatalf("SensitiveText leaked JWT: %q", got)
	}
}

func TestSensitiveTextRedactsURLUserInfoWithoutPassword(t *testing.T) {
	input := `repo https://token@example.com/org/repo.git`
	got := SensitiveText(input)
	if strings.Contains(got, "token@example") {
		t.Fatalf("SensitiveText leaked URL userinfo: %q", got)
	}
	if !strings.Contains(got, "https://"+redactedValue+"@example.com") {
		t.Fatalf("SensitiveText() = %q, want redacted URL userinfo", got)
	}
}

func TestSensitiveTextRedactsSignedURLQueries(t *testing.T) {
	cases := map[string]string{
		"https://acct.blob.core.windows.net/c/b?sv=2024-05-04&se=2026-01-01&sig=abc%2Fdef123&sr=b":                     "https://acct.blob.core.windows.net/c/b?sv=2024-05-04&se=2026-01-01&sig=[REDACTED]&sr=b",
		"https://bucket.s3.amazonaws.com/k?X-Amz-Credential=AKIA%2F20260101&X-Amz-Signature=0123abcd&X-Amz-Expires=60": "https://bucket.s3.amazonaws.com/k?X-Amz-Credential=[REDACTED]",
		"see https://storage.googleapis.com/b/o?X-Goog-Signature=deadbeef for details":                                 "see https://storage.googleapis.com/b/o?X-Goog-Signature=[REDACTED] for details",
		"plain https://example.com/path?page=2&sort=asc stays":                                                         "plain https://example.com/path?page=2&sort=asc stays",
		"fetch https://h.example/o?sig=abc123#download, then https://h.example/p?signature=xyz; done":                  "fetch https://h.example/o?sig=[REDACTED]#download, then https://h.example/p?signature=[REDACTED]; done",
	}
	for input, want := range cases {
		if got := SensitiveText(input); got != want {
			t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSensitiveTextRedactsCompleteCommaBearingValue(t *testing.T) {
	got := SensitiveText("dial failed: password=short,correct-horse-battery-staple rejected")
	if strings.Contains(got, "correct-horse-battery-staple") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("SensitiveText() = %q, want the complete comma-bearing value redacted", got)
	}
}

func TestSensitiveTextRedactsCookieHeaders(t *testing.T) {
	for _, input := range []string{
		"Cookie: sessionid=correct-horse-battery-staple; theme=dark",
		"Set-Cookie: sessionid=correct-horse-battery-staple; HttpOnly; Secure",
	} {
		got := SensitiveText(input)
		if strings.Contains(got, "correct-horse-battery-staple") || !strings.Contains(got, redactedValue) {
			t.Fatalf("SensitiveText(%q) = %q, want the cookie value redacted", input, got)
		}
	}
}

func TestSensitiveTextRedactsSerializedAuthorizationHeaders(t *testing.T) {
	value := "Vq7Rk2Lm" + "9Xw4Tz8Np3Hs"
	for input, want := range map[string]string{
		`{"Authorization":"Bearer ` + value + `"}`:                                `{"Authorization":"[REDACTED]"}`,
		`{'Authorization': 'Bearer ` + value + `'}`:                               `{'Authorization': '[REDACTED]'}`,
		`    Authorization: 'Bearer ` + value + `'`:                               `    Authorization: '[REDACTED]'`,
		`headers: { authorization: 'Bearer ` + value + `' }`:                      `headers: { authorization: '[REDACTED]' }`,
		`map[Authorization:[Bearer ` + value + `]]`:                               `map[Authorization:[[REDACTED]]]`,
		`{"Authorization":"Basic ` + value + `="}`:                                `{"Authorization":"[REDACTED]"}`,
		`Authorization: token ` + value:                                           `Authorization: [REDACTED]`,
		`Authorization: Token ` + value:                                           `Authorization: [REDACTED]`,
		`Proxy-Authorization: Basic ` + value:                                     `Proxy-Authorization: [REDACTED]`,
		`Authorization: Token token="` + value + `"`:                              `Authorization: [REDACTED]`,
		`Authorization: Token token = "` + value + `"`:                            `Authorization: [REDACTED]`,
		`Authorization: Token token='` + value + `' x`:                            `Authorization: [REDACTED] x`,
		`Authorization: Token token="` + value:                                    `Authorization: [REDACTED]`,
		`{"Authorization":"Token token=\"` + value + `\""}`:                       `{"Authorization":"[REDACTED]"}`,
		`{"m":"{\"Authorization\":\"Basic ` + value + `\"}"}`:                     `{"m":"{\"Authorization\":\"[REDACTED]\"}"}`,
		`Authorization: Digest username="ci", response="` + value + `", qop=auth`: `Authorization: [REDACTED]`,
		`Authorization: Digest username="ci\"bot", response="` + value + `"`:      `Authorization: [REDACTED]`,
	} {
		if got := SensitiveText(input); got != want || SensitiveText(got) != got {
			t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSensitiveTextAuthorizationStaysOnItsLine(t *testing.T) {
	value := "Vq7Rk2Lm" + "9Xw4Tz8Np3Hs"
	input := "Authorization: Basic " + value + "=\npassword: \"violet meadow copper kettle\""
	want := "Authorization: [REDACTED]\npassword: \"[REDACTED]\""
	if got := SensitiveText(input); got != want {
		t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
	}
}

func TestSensitiveTextRedactsWellKnownTokenPrefixes(t *testing.T) {
	body := "Ab3Cd5Ef" + strings.Repeat("7Gh9Jk2Lm4", 4)
	for _, prefix := range []string{"ya29.", "AI" + "za", "sk_" + "live_", "sk_" + "test_", "rk_" + "live_", "gl" + "pat-", "npm" + "_", "hv" + "s.", "dckr" + "_pat_", "xo" + "xb-", "xo" + "xp-", "xo" + "xa-", "xo" + "xr-"} {
		input := "failed with " + prefix + body + " (401)"
		if got := SensitiveText(input); got != "failed with "+redactedValue+" (401)" {
			t.Fatalf("SensitiveText(%q prefix) = %q", prefix, got)
		}
	}
}

func TestSensitiveTextRedactsWebhookPathsAndConnectionStringKeys(t *testing.T) {
	body := "Ab3Cd5Ef" + strings.Repeat("7Gh9Jk2Lm4", 4)
	for input, want := range map[string]string{
		"POST https://hooks.slack.com/services/" + "T0" + "1ABCDEF/B0" + "1ABCDEF/" + body + " failed": "POST https://hooks.slack.com/services/" + redactedValue + " failed",
		"https://discord.com/api/webhooks/1234567890/" + body:                                          "https://discord.com/api/webhooks/" + redactedValue,
		"DefaultEndpointsProtocol=https;AccountName=ci;AccountKey=" + body + "==;EndpointSuffix=x":     "DefaultEndpointsProtocol=https;AccountName=ci;AccountKey=" + redactedValue + ";EndpointSuffix=x",
		"Endpoint=sb://ns/;SharedAccessKeyName=Root;SharedAccessKey=" + body + "=":                     "Endpoint=sb://ns/;SharedAccessKeyName=Root;SharedAccessKey=" + redactedValue,
	} {
		if got := SensitiveText(input); got != want {
			t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSensitiveTextRedactsEscapedAndOperatorAssignments(t *testing.T) {
	value := "correct-horse-battery-staple"
	for input, want := range map[string]string{
		`const token = \"ab\\\"` + value + `\"`:        `const token = \"[REDACTED]\"`,
		`const token = "ab\"` + value + `"`:            `const token = "[REDACTED]"`,
		`token = "foo\" ` + value + `"`:                `token = "[REDACTED]"`,
		`password = "foo\" token=x ` + value + `"`:     `password = "[REDACTED]"`,
		`password = "prefix\",` + value + `"`:          `password = "[REDACTED]"`,
		`password = 'prefix\',` + value + `'`:          `password = '[REDACTED]'`,
		`--password='` + value + `\'`:                  `--password='[REDACTED]'`,
		"password = `first\n" + value + "\n`":          "password = `[REDACTED]`",
		"export PASSWORD=\"first\n" + value + "\n\"":   "export PASSWORD=\"[REDACTED]\"",
		"export PASSWORD='first\n" + value + "\n'":     "export PASSWORD='[REDACTED]'",
		`password = "ab\""; api_key = "` + value + `"`: `password = "[REDACTED]"; api_key = "[REDACTED]"`,
		`password = 'ab\''; api_key = '` + value + `'`: `password = '[REDACTED]'; api_key = '[REDACTED]'`,
		`const token = \"` + value + `\"`:              `const token = \"[REDACTED]\"`,
		`token = \'` + value + `\'`:                    `token = \'[REDACTED]\'`,
		`\"password\":\"` + value + `\"`:               `\"password\":\"[REDACTED]\"`,
		`secret := "` + value + `"`:                    `secret := "[REDACTED]"`,
		`'api_key' => '` + value + `'`:                 `'api_key' => '[REDACTED]'`,
		`token=` + value + `\"`:                        `token=[REDACTED]\"`,
		`token=` + value + `\\"`:                       `token=[REDACTED]"`,
		`client_secret=` + value + `\n`:                `client_secret=[REDACTED]`,
	} {
		got := SensitiveText(input)
		if got != want {
			t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
		if SensitiveText(got) != got {
			t.Fatalf("SensitiveText(%q) was not stable on a second pass", input)
		}
	}
}

func TestSensitiveTextKeepsNeighbouringQuotedValuesSeparate(t *testing.T) {
	value := "correct-horse-battery-staple"
	got := SensitiveText(`--password="C:\keys\" --api-key="` + value + `"`)
	if want := `--password="[REDACTED]" --api-key="[REDACTED]"`; got != want {
		t.Fatalf("SensitiveText() = %q, want %q", got, want)
	}
}

func TestSensitiveTextKeepsSerializedJSONValid(t *testing.T) {
	value := "correct-horse-battery-staple"
	for _, source := range []string{
		"pocSecretRaw = `{\"apiVersion\":\"v1\",\"kind\":\"Secret\"}`",
		"pocSecretRaw := `{\"apiVersion\":\"v1\"}`",
		"const token = \"" + value + "\"",
		"password: \"" + value + " tail\"",
		"client_secret=" + value + "\\",
		"token = `" + value,
	} {
		raw, err := json.Marshal(map[string]string{"command": source})
		if err != nil {
			t.Fatal(err)
		}
		got := SensitiveText(string(raw))
		if !json.Valid([]byte(got)) {
			t.Fatalf("SensitiveText(%s) = %s, want valid JSON", raw, got)
		}
		if strings.Contains(got, value) {
			t.Fatalf("SensitiveText(%s) = %s, want the value redacted", raw, got)
		}
	}
}

func TestJSONDocumentRedactsByValue(t *testing.T) {
	value := "correct-horse-battery-staple"
	input := "{\n  \"kind\": \"result\",\n  \"count\": 4096,\n  \"maxTokens\": 4096,\n  \"tokenizer\": \"cl100k_base\",\n  \"tokenUsage\": {\"input_tokens\": 5, \"output_tokens\": 7},\n  \"pass\\u0077ord\": \"" + value + "\",\n  \"password\": \"" + value + "\",\n  \"my password\": \"" + value + "\",\n" +
		"  \"pin_secret\": 12345678,\n  \"Authorization\": \"Bearer " + value + "\",\n  \"proxy-authorization\": [\"Basic " + value + "\"],\n" +
		"  \"secrets\": {\"a\": \"" + value + "\"},\n  \"quoted\": {\"password\": \"ab\\\"" + value + "\"},\n" +
		"  \"note\": \"the token is " + value + "\",\n" +
		"  \"steps\": [\"Set-Cookie: sessionid=" + value + "\", 3, true, null, {\"command\": \"const token = \\\"" + value + "\\\"\\npocSecretRaw = `{\\\"kind\\\":\\\"Secret\\\"}`\"}],\n" +
		"  \"plain\": \"<a&b> unchanged \\u00e9\"\n}\n"
	if !json.Valid([]byte(input)) {
		t.Fatalf("test input is not valid JSON: %s", input)
	}
	got, ok := JSONDocument(input, SensitiveText)
	if !ok {
		t.Fatal("JSONDocument() rejected a valid document")
	}
	if strings.Contains(got, value) || strings.Contains(got, "12345678") {
		t.Fatalf("JSONDocument() = %s, want every value redacted", got)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("JSONDocument() = %s, want valid JSON: %v", got, err)
	}
	for _, key := range []string{"password", "my password", "pin_secret", "Authorization", "proxy-authorization", "secrets"} {
		if decoded[key] != redactedValue {
			t.Fatalf("JSONDocument() %q = %#v, want %q", key, decoded[key], redactedValue)
		}
	}
	tokenUsage, ok := decoded["tokenUsage"].(map[string]any)
	if !ok || tokenUsage["input_tokens"] != float64(5) || tokenUsage["output_tokens"] != float64(7) {
		t.Fatalf("JSONDocument() tokenUsage = %#v, want preserved usage counts", decoded["tokenUsage"])
	}
	steps := decoded["steps"].([]any)
	command := steps[4].(map[string]any)["command"].(string)
	if decoded["kind"] != "result" || decoded["count"] != float64(4096) || decoded["maxTokens"] != float64(4096) || decoded["tokenizer"] != "cl100k_base" || decoded["note"] != "the token is "+redactedValue ||
		decoded["plain"] != "<a&b> unchanged é" || len(steps) != 5 || !strings.HasPrefix(command, `const token = "`+redactedValue+`"`) ||
		decoded["quoted"].(map[string]any)["password"] != redactedValue {
		t.Fatalf("JSONDocument() decoded to %#v", decoded)
	}
	for _, unchanged := range []string{"{\n  \"kind\": \"result\",\n  \"count\": 4096,\n", "\"plain\": \"<a&b> unchanged \\u00e9\"\n}\n", ", 3, true, null, "} {
		if !strings.Contains(got, unchanged) {
			t.Fatalf("JSONDocument() = %s, want %q preserved verbatim", got, unchanged)
		}
	}
	if again, ok := JSONDocument(got, SensitiveText); !ok || again != got {
		t.Fatal("JSONDocument() was not stable on a second pass")
	}
}

func TestJSONDocumentRedactsSecretsSplitAcrossArrayElements(t *testing.T) {
	body := "MIIEowIBAAKCAQEAcorrecthorsebatterystaple"
	input := `{"kept":["first line","second line"],"lines":["prefix","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","suffix"],"count":[1,2]}`
	got, ok := JSONDocument(input, SensitiveText)
	if !ok || strings.Contains(got, body) {
		t.Fatalf("JSONDocument() = %s, %t, want the split key redacted", got, ok)
	}
	want := `{"kept":["first line","second line"],"lines":["prefix","[REDACTED]","[REDACTED]","[REDACTED]","suffix"],"count":[1,2]}`
	if got != want {
		t.Fatalf("JSONDocument() = %s, want %s", got, want)
	}
	objInput := `{"ok":"kept","begin":"-----BEGIN RSA PRIVATE KEY-----","body":"` + body + `","end":"-----END RSA PRIVATE KEY-----","after":"also kept"}`
	objGot, objOK := JSONDocument(objInput, SensitiveText)
	if !objOK || strings.Contains(objGot, body) {
		t.Fatalf("JSONDocument(object split PEM) = %s, %t, want the split key redacted", objGot, objOK)
	}
	objWant := `{"ok":"kept","begin":"[REDACTED]","body":"[REDACTED]","end":"[REDACTED]","after":"also kept"}`
	if objGot != objWant {
		t.Fatalf("JSONDocument(object split PEM) = %s, want %s", objGot, objWant)
	}
	mixedInput := `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","between","-----BEGIN RSA PRIVATE KEY-----","second-private-body"]}`
	mixedGot, mixedOK := JSONDocument(mixedInput, SensitiveText)
	if !mixedOK || strings.Contains(mixedGot, body) || strings.Contains(mixedGot, "second-private-body") {
		t.Fatalf("JSONDocument(complete + incomplete PEM) = %s, %t, want both redacted", mixedGot, mixedOK)
	}
	mixedWant := `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","between","[REDACTED]","[REDACTED]"]}`
	if mixedGot != mixedWant {
		t.Fatalf("JSONDocument(complete + incomplete PEM) = %s, want %s", mixedGot, mixedWant)
	}
	pemAndNatural := `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","unrelated","the token is ","violet-meadow-copper-kettle","tail"]}`
	pnGot, pnOK := JSONDocument(pemAndNatural, SensitiveText)
	if !pnOK || strings.Contains(pnGot, body) || strings.Contains(pnGot, "violet-meadow-copper-kettle") {
		t.Fatalf("JSONDocument(PEM + natural language) = %s, %t, want both secrets redacted", pnGot, pnOK)
	}
	pnWant := `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","unrelated","the token is ","[REDACTED]","tail"]}`
	if pnGot != pnWant {
		t.Fatalf("JSONDocument(PEM + natural language) = %s, want %s", pnGot, pnWant)
	}
	pemInlineToken := `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----\n` + body + `\n-----END RSA PRIVATE KEY-----\nthe token is ","violet-meadow-copper-kettle","tail"]}`
	pitGot, pitOK := JSONDocument(pemInlineToken, SensitiveText)
	if !pitOK || strings.Contains(pitGot, body) || strings.Contains(pitGot, "violet-meadow-copper-kettle") {
		t.Fatalf("JSONDocument(PEM+prefix in one leaf, token in next) = %s, %t, want both redacted", pitGot, pitOK)
	}
	pitWant := `{"lines":["kept","[REDACTED]","[REDACTED]","tail"]}`
	if pitGot != pitWant {
		t.Fatalf("JSONDocument(PEM+prefix in one leaf, token in next) = %s, want %s", pitGot, pitWant)
	}
	quotedOverPEM := `{"lines":["kept","password = \"-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","violet-meadow-copper-kettle\"","tail"]}`
	qopGot, qopOK := JSONDocument(quotedOverPEM, SensitiveText)
	if !qopOK || strings.Contains(qopGot, body) || strings.Contains(qopGot, "violet-meadow-copper-kettle") {
		t.Fatalf("JSONDocument(quoted assignment spanning PEM leaves) = %s, %t, want all secret leaves redacted", qopGot, qopOK)
	}
	qopWant := `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","[REDACTED]","tail"]}`
	if qopGot != qopWant {
		t.Fatalf("JSONDocument(quoted assignment spanning PEM leaves) = %s, want %s", qopGot, qopWant)
	}
	multilineCmd := `{"command":"export PASSWORD=\"first\nviolet-meadow-copper-kettle\n\""}`
	mcGot, mcOK := JSONDocument(multilineCmd, SensitiveText)
	if !mcOK || strings.Contains(mcGot, "violet-meadow-copper-kettle") || !json.Valid([]byte(mcGot)) {
		t.Fatalf("JSONDocument(multiline quoted command) = %s, %t, want valid JSON with secret redacted", mcGot, mcOK)
	}
	mcWant := `{"command":"export PASSWORD=\"[REDACTED]\""}`
	if mcGot != mcWant {
		t.Fatalf("JSONDocument(multiline quoted command) = %s, want %s", mcGot, mcWant)
	}
	punctCmd := `{"command":"password = \"prefix\\\",violet-meadow-copper-kettle\""}`
	pcGot, pcOK := JSONDocument(punctCmd, SensitiveText)
	if !pcOK || strings.Contains(pcGot, "violet-meadow-copper-kettle") || !json.Valid([]byte(pcGot)) {
		t.Fatalf("JSONDocument(escaped quote + punctuation) = %s, %t, want valid JSON with secret redacted", pcGot, pcOK)
	}
	pcWant := `{"command":"password = \"[REDACTED]\""}`
	if pcGot != pcWant {
		t.Fatalf("JSONDocument(escaped quote + punctuation) = %s, want %s", pcGot, pcWant)
	}
}

func TestJSONDocumentRejectsWhatItCannotRedactByValue(t *testing.T) {
	deep := strings.Repeat("[", maxJSONDocumentDepth+1) + strings.Repeat("]", maxJSONDocumentDepth+1)
	for _, input := range []string{"", "  ", `"password=x"`, "42", `Result: {"a":1}`, `{"a":1} trailing`, `{"a":`, `{"a":1}{"b":2}`, deep} {
		if got, ok := JSONDocument(input, SensitiveText); ok || got != input {
			t.Fatalf("JSONDocument(%q) = %q, %t, want the input rejected unchanged", input, got, ok)
		}
	}
	for _, input := range []string{`[]`, `{}`, " {\"a\":[1,{\"b\":null}]}\n", deep[1 : len(deep)-1]} {
		if got, ok := JSONDocument(input, SensitiveText); !ok || got != input {
			t.Fatalf("JSONDocument(%q) = %q, %t, want it unchanged", input, got, ok)
		}
	}
}

func TestJSONDocumentSkipsPerLeafRedactionWhenJoinedClean(t *testing.T) {
	items := make([]string, 200)
	for i := range items {
		items[i] = "clean-entry"
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	got, ok := JSONDocument(string(raw), func(s string) string {
		calls++
		return SensitiveText(s)
	})
	if !ok || got != string(raw) {
		t.Fatalf("JSONDocument() = %q, %t, want unchanged", got, ok)
	}
	if calls != 1 {
		t.Fatalf("JSONDocument() invoked redactText %d times on clean array of %d leaves, want 1", calls, len(items))
	}
}
