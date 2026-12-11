/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package redact

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSensitiveTextPreservesRedactedMarkdown(t *testing.T) {
	value := strings.Repeat("a", 32)
	for input, want := range map[string]string{
		"Environment assignment `API_KEY=\"" + value + "\"`.":     "Environment assignment `API_KEY=\"[REDACTED]\"`.",
		"Environment assignment `API_KEY='" + value + "'`.":       "Environment assignment `API_KEY='[REDACTED]'`.",
		"Use `API_KEY=\"" + value + "\"` with `curl`.":            "Use `API_KEY=\"[REDACTED]\"` with `curl`.",
		"Use `API_KEY=" + value + "` with `curl`.":                "Use `API_KEY=[REDACTED]` with `curl`.",
		"\"password=" + value + "\" and \"public-result\"":        "\"password=[REDACTED]\" and \"public-result\"",
		"\"export password=" + value + "\" and \"public-result\"": "\"export password=[REDACTED]\" and \"public-result\"",
		"'export password=" + value + "' and 'public-result'":     "'export password=[REDACTED]' and 'public-result'",
		"Use `export API_KEY=\"" + value + "\"` and `curl`.":      "Use `export API_KEY=\"[REDACTED]\"` and `curl`.",
		"Use `export API_KEY=" + value + "` and `curl`.":          "Use `export API_KEY=[REDACTED]` and `curl`.",
		`{"api_key":"` + value + `","line":12}`:                   `{"api_key":"[REDACTED]","line":12}`,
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
		`const token = \"ab\\\"` + value + `\"`:                                                        `const token = \"[REDACTED]\"`,
		`the password is \"prefix\"` + value:                                                           `the password is [REDACTED]`,
		`the password is \'prefix\'` + value + ` done`:                                                 `the password is [REDACTED] done`,
		`the password is \"prefix\" done`:                                                              `the password is \"[REDACTED]\" done`,
		`the password is \"prefix\", next`:                                                             `the password is \"[REDACTED]\", next`,
		`const token = "ab\"` + value + `"`:                                                            `const token = "[REDACTED]"`,
		`token = "foo\" ` + value + `"`:                                                                `token = "[REDACTED]"`,
		`password = "foo\" token=x ` + value + `"`:                                                     `password = "[REDACTED]"`,
		`password = "prefix\"; ` + value + `; token="`:                                                 `password = "[REDACTED]"`,
		`const password = "prefix\"; ` + value + `-token=";`:                                           `const password = "[REDACTED]";`,
		`const password = "prefix\"; ` + value + `; token="; const note = "a\"b";`:                     `const password = "[REDACTED]"; const note = "a\"b";`,
		`const password = "prefix\"; ` + value + `; token=".split('"');`:                               `const password = "[REDACTED]".split('"');`,
		`password = "prefix\" --token="`:                                                               `password = "[REDACTED]"`,
		`password = "prefix\",` + value + `"`:                                                          `password = "[REDACTED]"`,
		`password = 'prefix\',` + value + `'`:                                                          `password = '[REDACTED]'`,
		`password = 'prefix\'; ` + value:                                                               `password = [REDACTED]`,
		`connect(password='prefix\'` + value + `')`:                                                    `connect(password='[REDACTED]')`,
		`--password='` + value + `\'`:                                                                  `--password='[REDACTED]'`,
		`--password="C:\keys\" --api-key="+private-canary-123456"`:                                     `--password="[REDACTED]" --api-key="[REDACTED]"`,
		`--password="C:\keys\" --api-key=";private-canary-123456"`:                                     `--password="[REDACTED]" --api-key="[REDACTED]"`,
		`--password="C:\keys\" --api-key=""`:                                                           `--password="[REDACTED]" --api-key="[REDACTED]"`,
		"password = `first\n" + value + "\n`":                                                          "password = `[REDACTED]`",
		"password: `prefix`" + value:                                                                   "password: [REDACTED]",
		"password: `prefix`/" + value:                                                                  "password: [REDACTED]",
		"password: `prefix`!$" + value:                                                                 "password: [REDACTED]",
		"const password = `prefix`+suffix;":                                                            "const password = `[REDACTED]`+suffix;",
		"const password = `prefix\\`," + value + ",token=`;note=`public`;":                             "const password = `[REDACTED]`;note=`public`;",
		"const password = `prefix\\`; PRIVATE_CANARY; token=`[\"toString\"](); const note = `public`;": "const password = [REDACTED] const note = `public`;",
		`{"js":"const password = ` + "`prefix\\\\`; PRIVATE_CANARY; token=`[\\\"toString\\\"](); const note = `public`;" + `"}`:                           `{"js":"const password = [REDACTED] const note = ` + "`public`;" + `"}`,
		"const password = `${(() => {\n<!-- } }`\nreturn 1; })()}PRIVATE_CANARY`;":                                                                        "const password = `[REDACTED]`;",
		"const password = `${(() => {\n--> } }`\nreturn 1; })()}PRIVATE_CANARY`;":                                                                         "const password = `[REDACTED]`;",
		"const password = `${(() => { 1 /* \n */ --> } }`\nreturn 1; })()}PRIVATE_CANARY`;":                                                               "const password = `[REDACTED]`;",
		"const password = `${(() => {\n  <!-- } }`\n  return 1; })()}PRIVATE_CANARY`;":                                                                    "const password = `[REDACTED]`;",
		`{"js":"const password = ` + "`${(() => {\\n<!-- } }`\\nreturn 1; })()}PRIVATE_CANARY`;" + `"}`:                                                   `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		"const password = `${class extends function() {} {} / /[}`]/.source}PRIVATE_CANARY`;":                                                             "const password = `[REDACTED]`;",
		"const password = `${class extends (() => {}) {} / /[}`]/.source}PRIVATE_CANARY`;":                                                                "const password = `[REDACTED]`;",
		"const password = `${class extends ({a: 1}).constructor {} / /[}`]/.source}PRIVATE_CANARY`;":                                                      "const password = `[REDACTED]`;",
		"const password = `${(() => {for (using x of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                                      "const password = `[REDACTED]`;",
		"const password = `${(() => {let using; for (using of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                             "const password = `[REDACTED]`;",
		"const password = `${(() => {let of = 1; for (using of of / /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                       "const password = `[REDACTED]`;",
		"const password = `${(() => {let using = 1; for (using / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;":                                    "const password = `[REDACTED]`;",
		"const password = `${(() => {let using = [1]; for (using[0] of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                    "const password = `[REDACTED]`;",
		"const password = `${(() => {let using = {}; for (using.x of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                      "const password = `[REDACTED]`;",
		"const password = `${(() => {if (false) for (using instanceof of / /[}}`]/.source;;) {} })()}PRIVATE_USING_CANARY`;":                              "const password = `[REDACTED]`;",
		"const password = `${(async () => {let using = 1, of = 1; for (await\nusing instanceof of / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;": "const password = `[REDACTED]`;",
		"const password = `${(async () => {let using = 1, of = 1; for (await using instanceof of / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;":  "const password = `[REDACTED]`;",
		"const password = `${(async () => {let using = 1, of = 1; for (await using + of / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;":           "const password = `[REDACTED]`;",
		"const password = `${(async () => {let using = 1; for (await using / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;":                        "const password = `[REDACTED]`;",
		"const password = `${(() => {let of = 1; for (var using in of / /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                   "const password = `[REDACTED]`;",
		"const password = `${(() => {var let = () => ({}), of = 1; for (let().x in of / /[}}`]/.source) {} })()}PRIVATE_LET_CANARY`;":                     "const password = `[REDACTED]`;",
		"const password = `${(() => {var let = {}, of = 1; for (let.x in of / /[}}`]/.source) {} })()}PRIVATE_LET_CANARY`;":                               "const password = `[REDACTED]`;",
		"const password = `${(() => {var let, of = 1; for (let in of / /[}}`]/.source) {} })()}PRIVATE_LET_CANARY`;":                                      "const password = `[REDACTED]`;",
		"const password = `${(() => {var let = 1, of = 1; for (let instanceof of / /[}}`]/.source;;) break; })()}PRIVATE_LET_CANARY`;":                    "const password = `[REDACTED]`;",
		"const password = `${(() => {var let = 1, of = 1; for (let + of / /[}}`]/.source;;) break; })()}PRIVATE_LET_CANARY`;":                             "const password = `[REDACTED]`;",
		"const password = `${(() => {for (let [x] of /[}}`]/.source) {} })()}PRIVATE_LET_CANARY`;":                                                        "const password = `[REDACTED]`;",
		"const password = `${(() => {for (let {x} of /[}}`]/.source) {} })()}PRIVATE_LET_CANARY`;":                                                        "const password = `[REDACTED]`;",
		"const password = `${(() => {for (var await of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                                    "const password = `[REDACTED]`;",
		"const password = `${(() => {let await; for (await of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                             "const password = [REDACTED]",
		"const password = `${(async () => {for (await using x of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                          "const password = `[REDACTED]`;",
		"const password = `${(async () => {for (await using of of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;":                                         "const password = `[REDACTED]`;",
		"const password = `${(async () => {let of = 1; for (await of / /[}}`]/.source;;) break; })()}PRIVATE_USING_CANARY`;":                              "const password = [REDACTED]",
		`{"js":"const password = ` + "`${(() => {for (using x of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;" + `"}`:                                   `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		`{"js":"const password = ` + "`${(() => {let using; for (using of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;" + `"}`:                          `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		`{"js":"const password = ` + "`${(async () => {for (await using x of /[}}`]/.source) {} })()}PRIVATE_USING_CANARY`;" + `"}`:                       `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		"const password = `${(() => { return\n{} /[}}`]/.test('x'); })()}PRIVATE_SUFFIX_CANARY`;":                                                         "const password = `[REDACTED]`;",
		"const password = `${(() => { let x\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":                                                  "const password = [REDACTED]",
		"const password = `${(() => { let x\n/[}}`]/.test(\"x\"); return 0; })()}PRIVATE_CANARY":                                                          "const password = [REDACTED]",
		"const password = `${/[}`]/.source}PRIVATE_CANARY":                                                                                                "const password = [REDACTED]",
		`const password='prefix\' PRIVATE_CANARY';`:                                                                                                       `const password='[REDACTED]';`,
		`let password='prefix\' PRIVATE_CANARY';`:                                                                                                         `let password='[REDACTED]';`,
		`var password='prefix\' PRIVATE_CANARY';`:                                                                                                         `var password='[REDACTED]';`,
		`{"js":"const password='prefix\\' PRIVATE_CANARY';"}`:                                                                                             `{"js":"const password='[REDACTED]';"}`,
		`const password='a'+'PRIVATE_CANARY';`:        `const password='[REDACTED]';`,
		`readonly PASSWORD='head\'"' PRIVATE_CANARY"`: `readonly PASSWORD=[REDACTED]`,
		`{"js":"const password = ` + "`${(() => { let x\\n/[}}`]/.test(\\\"x\\\"); return 0; })()}PRIVATE_CANARY" + `"}`:         `{"js":"const password = [REDACTED]"}`,
		"const password = `${(() => { var x\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":                         "const password = [REDACTED]",
		"const password = `${(() => { let x = 1, y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":                  "const password = [REDACTED]",
		"const password = `${(() => { let x = [1, 2], y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":             "const password = [REDACTED]",
		"const password = `${(() => { let x\n= 1 / /[}}`]/.source; return x; })()}SYNTHETIC_ASI_CANARY`;":                        "const password = `[REDACTED]`;",
		"const password = `${(() => { let x\n([]), x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":                         "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n\"a\", x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":                    "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n++x, x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":                      "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n!x, x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":                       "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n, y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":                "const password = [REDACTED]",
		"const password = `${(() => { let x\n, y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":                    "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n.5, x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":                       "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n/*c*/\"a\", x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":               "const password = [REDACTED]",
		"const password = `${(() => { var let = 1, x = 2; let\nthis, x\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":       "const password = [REDACTED]",
		"const password = `${(() => { let x = 1\n!= 2, y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":            "const password = [REDACTED]",
		"const password = `${(() => { var let = 1, y = 2; let = 2, y\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":         "const password = [REDACTED]",
		"const password = `${(() => { var let = 1, y = 2; let + 1, y\n/ /[}}`]/.source; return 0; })()}SYNTHETIC_LEAK`;":         "const password = [REDACTED]",
		"const password = `${(() => { let [a] = [1], y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":              "const password = [REDACTED]",
		"const password = `${(() => { let {a} = {a: 1}, y\n/[}}`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_CANARY`;":           "const password = [REDACTED]",
		`{"js":"const password = ` + "`${(() => { let x\\n/[}}`]/.test(\\\"x\\\"); return 0; })()}SYNTHETIC_ASI_CANARY`;" + `"}`: `{"js":"const password = [REDACTED]"}`,
		"const await=1;const password=`${await/(/[}`]/.source.length)}PRIVATE_SUFFIX_CANARY`;":                                   "const await=1;const password=[REDACTED]",
		"const yield=1;const password=`${yield/(/[}`]/.source.length)}PRIVATE_SUFFIX_CANARY`;":                                   "const yield=1;const password=[REDACTED]",
		`{"js":"const await=1;const password=` + "`${await/(/[}`]/.source.length)}PRIVATE_SUFFIX_CANARY`;" + `"}`:                `{"js":"const await=1;const password=[REDACTED]"}`,
		`password := "" + "correct-horse-battery"`:                                                                               `password := "[REDACTED]"`,
		`password := "first" + "correct-horse-battery"; note := "public"`:                                                        `password := "[REDACTED]"; note := "public"`,
		"password := \"first\" +\n\"correct-horse-battery\"; note := \"public\"":                                                 "password := \"[REDACTED]\"; note := \"public\"",
		"const password = \"head\"\n+ \"PRIVATE_CONCAT_CANARY\";":                                                                "const password = \"[REDACTED]\";",
		`{"js":"const password = \"head\"\n+ \"PRIVATE_CONCAT_CANARY\";"}`:                                                       `{"js":"const password = \"[REDACTED]\";"}`,
		`password := "" + /* annotation */ "violet-meadow-copper-kettle"`:                                                        `password := "[REDACTED]"`,
		`{"go":"password := \"\" + /* annotation */ \"violet-meadow-copper-kettle\""}`:                                           `{"go":"password := \"[REDACTED]\""}`,
		"const password = \"head\" /* c1 */ + // c2\n\"PRIVATE_CONCAT_CANARY\"; note = \"ok\";":                                  "const password = \"[REDACTED]\"; note = \"ok\";",
		`const password = "" + 'correct-horse-battery' + "tail";`:                                                                `const password = "[REDACTED]";`,
		`const token = \"prefix\" + \"PRIVATE_CONCAT_CANARY\";`:                                                                  `const token = \"[REDACTED]\";`,
		`const token = \'prefix\' + \'PRIVATE_CONCAT_CANARY\';`:                                                                  `const token = \'[REDACTED]\';`,
		`const token = \"prefix\" + \"part2\" + \"PRIVATE_CONCAT_CANARY\"; note = \"ok\";`:                                       `const token = \"[REDACTED]\"; note = \"ok\";`,
		`const token = \"\" + \"PRIVATE_CONCAT_CANARY\";`:                                                                        `const token = \"[REDACTED]\";`,
		"const password = `` + `correct-horse-battery`;":                                                                         "const password = `[REDACTED]`;",
		`{"go":"password := \"\" + \"correct-horse-battery\""}`:                                                                  `{"go":"password := \"[REDACTED]\""}`,
		`const password = "prefix\"; SYNTHETIC_CANARY; token="[0]; /"/.test("x");`:                                               `const password = "[REDACTED]"[0]; /"/.test("x");`,
		`const password = "prefix\"; PRIVATE_CANARY; token=" / /"/.source.length;`:                                               `const password = "[REDACTED]" / /"/.source.length;`,
		`{"js":"const password = \"prefix\\\"; PRIVATE_CANARY; token=\" / /\"/.source.length;"}`:                                 `{"js":"const password = \"[REDACTED]\" / /\"/.source.length;"}`,
		`const password = "C:\\keys\"; PRIVATE_CANARY; token=" / /"/.source.length;`:                                             `const password = "[REDACTED]" / /"/.source.length;`,
		`{"js":"const password = \"C:\\\\keys\\\"; PRIVATE_CANARY; token=\" / /\"/.source.length;"}`:                             `{"js":"const password = \"[REDACTED]\" / /\"/.source.length;"}`,
		`const password = "C:\\keys\"; PRIVATE_CANARY; token="; const note = '"';`:                                               `const password = "[REDACTED]"; const note = '"';`,
		`{"js":"const password = \"C:\\\\keys\\\"; PRIVATE_CANARY; token=\"; const note = '\"';"}`:                               `{"js":"const password = \"[REDACTED]\"; const note = '\"';"}`,
		`obj.password = "C:\\keys\"; PRIVATE_CANARY; token="; const note = '"';`:                                                 `obj.password = "[REDACTED]"; const note = '"';`,
		`{"js":"obj.password = \"C:\\\\keys\\\"; PRIVATE_CANARY; token=\"; const note = '\"';"}`:                                 `{"js":"obj.password = \"[REDACTED]\"; const note = '\"';"}`,
		`password = "C:\\keys\"; PRIVATE_CANARY; token="; const note = '"';`:                                                     `password = "[REDACTED]"; const note = '"';`,
		`$password = "C:\\keys\"; PRIVATE_CANARY; token="; const note = '"';`:                                                    `$password = "[REDACTED]"; const note = '"';`,
		`{"js":"const password = \"prefix\\\"; SYNTHETIC_CANARY; token=\"[0]; /\"/.test(\"x\");"}`:                               `{"js":"const password = \"[REDACTED]\"[0]; /\"/.test(\"x\");"}`,
		"const password = `${(function* () { yield\n{} /[}}`]/.test('x'); })()}PRIVATE_SUFFIX_CANARY`;":                          "const password = `[REDACTED]`;",
		"const password = `${(() => { return /*\n*/ {} /[}}`]/.test('x'); })()}PRIVATE_SUFFIX_CANARY`;":                          "const password = `[REDACTED]`;",
		"const password = `${(() => { return {}\n })()}PRIVATE_SUFFIX_CANARY`;":                                                  "const password = `[REDACTED]`;",
		"const password = `${(() => { return {a:1} / /[}}`]/.source; })()}PRIVATE_SUFFIX_CANARY`;":                               "const password = `[REDACTED]`;",
		`{"js":"const password = ` + "`${(() => { return\\n{} /[}}`]/.test('x'); })()}PRIVATE_SUFFIX_CANARY`;" + `"}`:            `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		`{"js":"const password = ` + "`${class extends function() {} {} / /[}`]/.source}PRIVATE_CANARY`;" + `"}`:                 `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		"const password = `C:\\keys\\`;PRIVATE_CANARY;${token=`tail`}`;":                                                         "const password = `[REDACTED]`;",
		`{"js":"const password = ` + "`C:\\\\keys\\\\`;PRIVATE_CANARY;${token=`tail`}`;" + `"}`:                                  `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		"const password = `prefix\\`" + value + "`":                                                                              "const password = `[REDACTED]`",
		"const password = `first\\` --token=x " + value + "`":                                                                    "const password = `[REDACTED]`",
		"password := `${don't} " + value + "`":                                                                                   "password := `[REDACTED]`",
		"password := `${ " + value + "`":                                                                                         "password := `[REDACTED]`",
		"const password = `prefix${`" + value + "`}`":                                                                            "const password = `[REDACTED]`",
		"const password = `${/[}`]/.source}" + value + "`;":                                                                      "const password = `[REDACTED]`;",
		"const password = `${(() => { return /[}`]/.source; })()}" + value + "`;":                                                "const password = `[REDACTED]`;",
		"const password = `${(() => { if (true) /[}}`]/.test('x'); return ''; })()}" + value + "`;":                              "const password = `[REDACTED]`;",
		"const password = `${(() => { if /* comment */ (true) /[}}`]/.test('x'); return ''; })()}" + value + "`;":                "const password = `[REDACTED]`;",
		"const password = `${(() => { if (true) /* ready */ /[}}`]/.test('x'); return ''; })()}" + value + "`;":                  "const password = `[REDACTED]`;",
		"const password = `${(() => { if (\")\") /[}}`]/.test('x'); return ''; })()}" + value + "`;":                             "const password = `[REDACTED]`;",
		"const password = `${(()=>{if(/\\)/.test(x))/[}}`]/.test(x);return(1)})()}" + value + "`;":                               "const password = `[REDACTED]`;",
		"const password = `${(() => { if // comment\n (true) /[}}`]/.test('x'); return ''; })()}" + value + "`;":                 "const password = `[REDACTED]`;",
		"const password = `${(()=>{if(true){}/[}}`]/.test(x);return(1)})()}" + value + "`;":                                      "const password = `[REDACTED]`;",
		"const password = `prefix${fn(\"}`" + value:                                                                              "const password = [REDACTED]",
		"const password = `prefix${fn(\"`" + value:                                                                               "const password = [REDACTED]",
		"const password = `${/*}`*/1}" + value + "`;":                                                                            "const password = `[REDACTED]`;",
		"const password = `${//}`\n1}" + value + "`;":                                                                            "const password = `[REDACTED]`;",
		"password = `C:\\keys\\`":                        "password = `[REDACTED]`",
		"export PASSWORD=\"first\n" + value + "\n\"":     "export PASSWORD=\"[REDACTED]\"",
		"export PASSWORD='first\n" + value + "\n'":       "export PASSWORD='[REDACTED]'",
		`password = "ab\""; api_key = "` + value + `"`:   `password = "[REDACTED]"; api_key = "[REDACTED]"`,
		`password = 'ab\''; api_key = '` + value + `'`:   `password = '[REDACTED]'; api_key = '[REDACTED]'`,
		`const token = \"` + value + `\"`:                `const token = \"[REDACTED]\"`,
		`token = \'` + value + `\'`:                      `token = \'[REDACTED]\'`,
		`\"password\":\"` + value + `\"`:                 `\"password\":\"[REDACTED]\"`,
		`secret := "` + value + `"`:                      `secret := "[REDACTED]"`,
		`'api_key' => '` + value + `'`:                   `'api_key' => '[REDACTED]'`,
		`:api_key => "` + value + `"`:                    `:api_key => "[REDACTED]"`,
		`password => "is required"`:                      `password => "is required"`,
		`const validate = password => "is required"`:     `const validate = password => "is required"`,
		`const validate = password=> "is required"`:      `const validate = password=> "is required"`,
		`{validate:password => "is required"}`:           `{validate:password => "is required"}`,
		`{validate :password => "is required"}`:          `{validate :password => "is required"}`,
		`const note = 'password => "is required"'`:       `const note = 'password => "is required"'`,
		`PASSWORD=>` + value:                             `PASSWORD=[REDACTED]`,
		`password =>` + value:                            `password =[REDACTED]`,
		`PASSWORD=> "` + value + `"`:                     `PASSWORD=> "[REDACTED]"`,
		`token=` + value + `\"`:                          `token=[REDACTED]\"`,
		`token=` + value + `\\"`:                         `token=[REDACTED]"`,
		`client_secret=` + value + `\n`:                  `client_secret=[REDACTED]`,
		`password="correct horse battery`:                `password=[REDACTED]`,
		`password="prefix\"private-tail`:                 `password=[REDACTED]`,
		`password='correct horse battery`:                `password=[REDACTED]`,
		"password = `first private-tail-canary":          "password = [REDACTED]",
		"the password is correct horse battery":          "the password is [REDACTED]",
		"the password is correct and horse battery":      "the password is [REDACTED]",
		"the password is ready steady go":                "the password is [REDACTED]",
		"the password is always ready":                   "the password is [REDACTED]",
		`password is alpha "beta" gamma`:                 `password is [REDACTED]`,
		`{"message":"password is alpha \"beta\" gamma"}`: `{"message":"password is [REDACTED]"}`,
		`{"hint":"echo $(whoami)","message":"password is correct horse battery","ok":true}`:                                                                     `{"hint":"echo $(whoami)","message":"password is [REDACTED]","ok":true}`,
		`{"message":"Don't forget: password is correct horse battery","ok":true}`:                                                                               `{"message":"Don't forget: password is [REDACTED]","ok":true}`,
		`{"command":"echo $(whoami); password is correct horse battery","ok":true}`:                                                                             `{"command":"echo $(whoami); password is [REDACTED]","ok":true}`,
		"{\"message\":\"password is `first ${suffix}\",\"ok\":true}":                                                                                            `{"message":"password is [REDACTED]","ok":true}`,
		"{\"items\":[\"password is `alpha beta\"],\"note\":\"`\"}":                                                                                              "{\"items\":[\"password is [REDACTED]\"],\"note\":\"`\"}",
		"{\"items\":[\"password is 'alpha beta\"],\"note\":\"'\"}":                                                                                              "{\"items\":[\"password is [REDACTED]\"],\"note\":\"'\"}",
		"{\"items\":[\"password = `alpha beta\"],\"note\":\"`\"}":                                                                                               "{\"items\":[\"password = [REDACTED]\"],\"note\":\"`\"}",
		"const note = `\"`; const password = `prefix\",\"private-tail-canary`;":                                                                                 "const note = `\"`; const password = `[REDACTED]`;",
		"const note = `${`\"`}`; const password = `prefix\",\"private-tail-canary`;":                                                                            "const note = `${`\"`}`; const password = `[REDACTED]`;",
		"/* \" */ const password = `prefix\",\"private-tail-canary`;":                                                                                           "/* \" */ const password = `[REDACTED]`;",
		"const re = /\"/; const password = `prefix\",\"private-tail-canary`;":                                                                                   "const re = /\"/; const password = `[REDACTED]`;",
		"const re = /[\"]/; const password = `prefix\",\"private-tail-canary`;":                                                                                 "const re = /[\"]/; const password = `[REDACTED]`;",
		"const re = /[\"]/; const password = `alpha\" private-tail-canary":                                                                                      "const re = /[\"]/; const password = [REDACTED]",
		"const re = /\"/; const password = `alpha\" private-tail-canary":                                                                                        "const re = /\"/; const password = [REDACTED]",
		"const re = /* note */ /[\"]/; const password = `alpha\" private-tail-canary":                                                                           "const re = /* note */ /[\"]/; const password = [REDACTED]",
		"if (ok) /[\"]/.test(x); const password = `alpha\" private-tail-canary":                                                                                 "if (ok) /[\"]/.test(x); const password = [REDACTED]",
		"const note = 'don\\'t \"'; const password = `alpha\" private-tail-canary":                                                                              "const note = 'don\\'t \"'; const password = [REDACTED]",
		"echo \"PASSWORD=`printf 'head\" private-tail":                                                                                                          "echo \"PASSWORD=[REDACTED]",
		"if (\")\") /[\"]/, password = `head\" private-tail":                                                                                                    "if (\")\") /[\"]/, password = [REDACTED]",
		`env "PASSWORD=prefix"!"private-tail" printenv PASSWORD`:                                                                                                `env "PASSWORD=[REDACTED]" printenv PASSWORD`,
		`env "PASSWORD=prefix"."private-tail" printenv PASSWORD`:                                                                                                `env "PASSWORD=[REDACTED]" printenv PASSWORD`,
		`env "PASSWORD=prefix"!"private-tail"`:                                                                                                                  `env "PASSWORD=[REDACTED]"`,
		`env "PASSWORD=prefix".]"private-tail" printenv PASSWORD`:                                                                                               `env "PASSWORD=[REDACTED]" printenv PASSWORD`,
		`env "PASSWORD=prefix".}"private-tail" printenv PASSWORD`:                                                                                               `env "PASSWORD=[REDACTED]" printenv PASSWORD`,
		`env "PASSWORD=prefix"a"private-tail" printenv PASSWORD`:                                                                                                `env "PASSWORD=[REDACTED]" printenv PASSWORD`,
		"const note = 'don\\'t \"'; const password = `prefix\",\"private-tail-canary`;":                                                                         "const note = 'don\\'t \"'; const password = `[REDACTED]`;",
		"echo \"$(PASSWORD=`printf 'prefix\",\"private-tail-canary'` printenv PASSWORD)\"":                                                                      "echo \"$(PASSWORD=`[REDACTED]` printenv PASSWORD)\"",
		"{\"message\":\"password = `first ${suffix}\",\"ok\":true}\n":                                                                                           "{\"message\":\"password = [REDACTED]\",\"ok\":true}\n",
		`{"hint":"echo ` + "`whoami`" + `","message":"password is alpha ` + "`beta`" + ` gamma","ok":true}`:                                                     `{"hint":"echo ` + "`whoami`" + `","message":"password is [REDACTED]","ok":true}`,
		`"password is alpha beta" and "public"`:                                                                                                                 `"password is [REDACTED]" and "public"`,
		`"PASSWORD=prefix\" private-tail"`:                                                                                                                      `"PASSWORD=[REDACTED]"`,
		"\"password is `alpha beta\"":                                                                                                                           "\"password is [REDACTED]\"",
		"the password is \"correct horse battery\" done":                                                                                                        "the password is \"[REDACTED]\" done",
		"the password is 'first''private-tail'":                                                                                                                 "the password is '[REDACTED]'",
		"the password is 'first''private-tail' done":                                                                                                            "the password is '[REDACTED]' done",
		`{"msg":"the password is 'first''private-tail'"}`:                                                                                                       `{"msg":"the password is '[REDACTED]'"}`,
		"the password is `correct horse battery` done":                                                                                                          "the password is `[REDACTED]` done",
		"const password = `${\\u{61}return/(/[}`]/.source.length)}PRIVATE_CANARY`;":                                                                             "const password = [REDACTED]",
		"const password = `${\\u{61}return/1}PRIVATE_CANARY`;":                                                                                                  "const password = [REDACTED]",
		"const password = `${1..return / /[}`]/.source}SYNTHETIC_DOT_CANARY`;":                                                                                  "const password = `[REDACTED]`;",
		`{"js":"const password = ` + "`${1..return / /[}`]/.source}SYNTHETIC_DOT_CANARY`;" + `"}`:                                                               `{"js":"const password = ` + "`[REDACTED]`;" + `"}`,
		`{"parts":["the password is correct"," horse battery"]}`:                                                                                                `{"parts":["[REDACTED]","[REDACTED]"]}`,
		`{"parts":["the password is correct ","horse battery"]}`:                                                                                                `{"parts":["[REDACTED]","[REDACTED]"]}`,
		`{"parts":["the password is ","correct"," horse battery"]}`:                                                                                             `{"parts":["the password is ","[REDACTED]","[REDACTED]"]}`,
		`{"parts":["the password is correct"," horse battery\n","public tail"]}`:                                                                                `{"parts":["[REDACTED]","[REDACTED]","public tail"]}`,
		`{"js":"const password = ` + "`${\\\\u{61}return/(/[}`]/.source.length)}PRIVATE_CANARY`;" + `"}`:                                                        `{"js":"const password = [REDACTED]"}`,
		"the token is not configured for this workspace":                                                                                                        "the token is [REDACTED] configured for this workspace",
		`echo "$(PASSWORD=prefix" private-tail" printenv PASSWORD)"`:                                                                                            `echo "$(PASSWORD=[REDACTED] printenv PASSWORD)"`,
		`echo "$(echo "ok"; PASSWORD=prefix" private-tail" printenv PASSWORD)"`:                                                                                 `echo "$(echo "ok"; PASSWORD=[REDACTED] printenv PASSWORD)"`,
		`echo "$(echo ")"; PASSWORD=prefix" private-tail" printenv PASSWORD)"`:                                                                                  `echo "$(echo ")"; PASSWORD=[REDACTED] printenv PASSWORD)"`,
		`echo "$(echo $((1+2)); PASSWORD=prefix" private-tail" printenv PASSWORD)"`:                                                                             `echo "$(echo $((1+2)); PASSWORD=[REDACTED] printenv PASSWORD)"`,
		`echo "$(case x in x) :;; esac; PASSWORD=prefix" private-tail" printenv PASSWORD)"`:                                                                     `echo "$(case x in x) :;; esac; PASSWORD=[REDACTED] printenv PASSWORD)"`,
		`echo "don't"; PASSWORD=prefix' private-tail' printenv PASSWORD`:                                                                                        `echo "don't"; PASSWORD=[REDACTED] printenv PASSWORD`,
		`echo "don't" pre'fix'; PASSWORD=prefix' private-tail' printenv PASSWORD`:                                                                               `echo "don't" pre'fix'; PASSWORD=[REDACTED] printenv PASSWORD`,
		`echo 'say "hi"'; PASSWORD=prefix" private-tail" printenv PASSWORD`:                                                                                     `echo 'say "hi"'; PASSWORD=[REDACTED] printenv PASSWORD`,
		"const password = `${(()=>{0\nfunction f() {}\n/[}}`]/.test(\"x\");return 0})()}" + value + "`;":                                                        "const password = `[REDACTED]`;",
		"const password = `${(()=>{0\nclass C {}\n/[}}`]/.test(\"x\");return 0})()}" + value + "`;":                                                             "const password = `[REDACTED]`;",
		"const password = `${(() => {for (const {x} of /[}}`]/.source) {} })()}" + value + "`;":                                                                 "const password = `[REDACTED]`;",
		"const password = `${(() => { switch (1) { case (() => { switch (1) { case 1: break; } return 1; })(): {} /[}}}`]/.test(\"x\"); } })()}" + value + "`;": "const password = `[REDACTED]`;",
		`PASSWORD=correct\ horse done`:                                                                                                                          `PASSWORD=[REDACTED] done`,
		`PASSWORD=correct\"horse done`:                                                                                                                          `PASSWORD=[REDACTED] done`,
		`PASSWORD=correct\'horse done`:                                                                                                                          `PASSWORD=[REDACTED] done`,
		`PASSWORD=prefix"secret suffix" done`:                                                                                                                   `PASSWORD=[REDACTED] done`,
		`PASSWORD=prefix'secret suffix' done`:                                                                                                                   `PASSWORD=[REDACTED] done`,
		`PASSWORD="prefix"'secret suffix'tail done`:                                                                                                             `PASSWORD=[REDACTED] done`,
		`PASSWORD=prefix";private-tail" done`:                                                                                                                   `PASSWORD=[REDACTED] done`,
		`PASSWORD="prefix"';private-tail' done`:                                                                                                                 `PASSWORD=[REDACTED] done`,
		`PASSWORD=pre'one' TOKEN=abc\\"two words"`:                                                                                                              `PASSWORD=[REDACTED] TOKEN=[REDACTED]`,
		`const password = "prefix\"; private-fragment; token="; // comment "`:                                                                                   `const password = "[REDACTED]"; // comment "`,
		`const password = "prefix\"; synthetic-private-tail; token="; const note = 'a"b';`:                                                                      `const password = "[REDACTED]"; const note = 'a"b';`,
		`const password = "prefix\"; synthetic-private-tail; token=" + foo("value"); // "`:                                                                      `const password = "[REDACTED]" + foo("value"); // "`,
		`const password = "prefix\"; synthetic-private-tail; token=" || foo("value"); // "`:                                                                     `const password = "[REDACTED]" || foo("value"); // "`,
		`const token = \"prefix\\\"private-tail`:                                                                                                                `const token = [REDACTED]`,
		`const token = \'prefix\\\'private-tail`:                                                                                                                `const token = [REDACTED]`,
		`{"command":"const token = \"prefix\\"}`:                                                                                                                `{"command":"const token = [REDACTED]"}`,
		`const token = \"prefix\\\\\" done`:                                                                                                                     `const token = \"[REDACTED]\" done`,
		`const token = \"prefix\\\\\\\"inside\" done`:                                                                                                           `const token = \"[REDACTED]\" done`,
		`password = "` + value + `"+suffix;`:                                                                                                                    `password = "[REDACTED]"+suffix;`,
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
	for input, want := range map[string]string{
		`--password="C:\keys\" --api-key="` + value + `"`:                                 `--password="[REDACTED]" --api-key="[REDACTED]"`,
		`$password = "C:\keys\"; $apiKey = "` + value + `"`:                               `$password = "[REDACTED]"; $apiKey = "[REDACTED]"`,
		`$password = "C:\keys\"; Write-Host ready; $apiKey = "` + value + `"`:             `$password = "[REDACTED]"; Write-Host ready; $apiKey = "[REDACTED]"`,
		`password = "prefix\" --token=x ` + value + `"`:                                   `password = "[REDACTED]"`,
		`PASSWORD='C:\keys\' API_KEY='` + value + `' cmd`:                                 `PASSWORD='[REDACTED]' API_KEY='[REDACTED]' cmd`,
		`PASSWORD='C:\keys\' client --api-key='` + value + `'`:                            `PASSWORD='[REDACTED]' client --api-key='[REDACTED]'`,
		`PASSWORD='C:\keys\'; API_KEY='` + value + `' cmd`:                                `PASSWORD='[REDACTED]'; API_KEY='[REDACTED]' cmd`,
		`PASSWORD='C:\keys\'; echo ready; API_KEY='` + value + `'`:                        `PASSWORD='[REDACTED]'; echo ready; API_KEY='[REDACTED]'`,
		`export PASSWORD='abc\'; echo ready`:                                              `export PASSWORD='[REDACTED]'; echo ready`,
		"password := `abc\\`; fmt.Println(\"ready\")":                                     "password := `[REDACTED]`; fmt.Println(\"ready\")",
		`PASSWORD='C:\keys\'; TOKEN=one; API_KEY='` + value + `'`:                         `PASSWORD='[REDACTED]'; TOKEN=[REDACTED] API_KEY='[REDACTED]'`,
		`PASSWORD='C:\keys\' && API_KEY='` + value + `'`:                                  `PASSWORD='[REDACTED]' && API_KEY='[REDACTED]'`,
		`PASSWORD='C:\keys\' || API_KEY='` + value + `'`:                                  `PASSWORD='[REDACTED]' || API_KEY='[REDACTED]'`,
		"PASSWORD='C:\\keys\\'\nAPI_KEY='" + value + "'":                                  "PASSWORD='[REDACTED]'\nAPI_KEY='[REDACTED]'",
		"password = `C:\\keys\\`; api_key = `" + value + "`":                              "password = `[REDACTED]`; api_key = `[REDACTED]`",
		"const password = `C:\\keys\\`; const apiKey = `" + value + "`":                   "const password = `[REDACTED]`; const apiKey = `[REDACTED]`",
		`map[string]string{"password": ` + "`C:\\keys\\`, \"api_key\": `" + value + "`}`": `map[string]string{"password": ` + "`[REDACTED]`, \"api_key\": `[REDACTED]`}`",
		"PASSWORD=first\\\n" + value + " done":                                            "PASSWORD=[REDACTED] done",
		"PASSWORD=first\\\r\n" + value + " done":                                          "PASSWORD=[REDACTED] done",
		"PASSWORD=first\fAPI_KEY=\"" + value + "\"":                                       "PASSWORD=[REDACTED]\fAPI_KEY=\"[REDACTED]\"",
		"PASSWORD=`hostname`" + value + " done":                                           "PASSWORD=[REDACTED] done",
		"PASSWORD=`hostname`," + value + " done":                                          "PASSWORD=[REDACTED] done",
		"PASSWORD=`hostname`]" + value + " done":                                          "PASSWORD=[REDACTED] done",
		"PASSWORD=`hostname`}" + value + " done":                                          "PASSWORD=[REDACTED] done",
		"PASSWORD=`hostname`,," + value + " done":                                         "PASSWORD=[REDACTED] done",
		"PASSWORD=`hostname`, done":                                                       "PASSWORD=`[REDACTED]`, done",
	} {
		if got := SensitiveText(input); got != want {
			t.Fatalf("SensitiveText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSensitiveTextKeepsSerializedJSONValid(t *testing.T) {
	value := "correct-horse-battery-staple"
	for _, source := range []string{
		"pocSecretRaw = `{\"apiVersion\":\"v1\",\"kind\":\"Secret\"}`",
		"pocSecretRaw := `{\"apiVersion\":\"v1\"}`",
		"password := `${ " + value + "`",
		"const token = \"" + value + "\"",
		"password: \"" + value + " tail\"",
		"client_secret=" + value + "\\",
		"token = `" + value,
		`password="correct horse ` + value,
		"password = `first " + value,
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
	input := "{\n  \"kind\": \"result\",\n  \"count\": 4096,\n  \"maxTokens\": 4096,\n  \"tokenizer\": \"cl100k_base\",\n  \"api_key_tokenizer\": \"" + value + "\",\n  \"tokenUsage\": {\"input_tokens\": 5, \"output_tokens\": 7},\n  \"pass\\u0077ord\": \"" + value + "\",\n  \"password\": \"" + value + "\",\n  \"my password\": \"" + value + "\",\n" +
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
	for _, key := range []string{"password", "my password", "pin_secret", "Authorization", "proxy-authorization", "secrets", "api_key_tokenizer"} {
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
	cases := []struct {
		name      string
		input     string
		want      string
		forbidden []string
	}{
		{
			name:      "array split PEM",
			input:     `{"kept":["first line","second line"],"lines":["prefix","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","suffix"],"count":[1,2]}`,
			want:      `{"kept":["first line","second line"],"lines":["prefix","[REDACTED]","[REDACTED]","[REDACTED]","suffix"],"count":[1,2]}`,
			forbidden: []string{body},
		},
		{
			name:      "object split PEM",
			input:     `{"ok":"kept","begin":"-----BEGIN RSA PRIVATE KEY-----","body":"` + body + `","end":"-----END RSA PRIVATE KEY-----","after":"also kept"}`,
			want:      `{"ok":"kept","begin":"[REDACTED]","[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","after":"also kept"}`,
			forbidden: []string{body, `"body"`},
		},
		{
			name:      "complete + incomplete PEM",
			input:     `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","between","-----BEGIN RSA PRIVATE KEY-----","second-private-body"]}`,
			want:      `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","between","[REDACTED]","[REDACTED]"]}`,
			forbidden: []string{body, "second-private-body"},
		},
		{
			name:      "PEM + natural language",
			input:     `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","unrelated","the token is ","violet-meadow-copper-kettle","tail"]}`,
			want:      `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","unrelated","the token is ","[REDACTED]","tail"]}`,
			forbidden: []string{body, "violet-meadow-copper-kettle"},
		},
		{
			name:      "PEM+prefix in one leaf, token in next",
			input:     `{"lines":["kept","-----BEGIN RSA PRIVATE KEY-----\n` + body + `\n-----END RSA PRIVATE KEY-----\nthe token is ","violet-meadow-copper-kettle","tail"]}`,
			want:      `{"lines":["kept","[REDACTED]","[REDACTED]","tail"]}`,
			forbidden: []string{body, "violet-meadow-copper-kettle"},
		},
		{
			name:      "contained PEM block inside single JSON string preserves surrounding text",
			input:     `{"threatModel":"Finding before\n-----BEGIN RSA PRIVATE KEY-----\n` + body + `\n-----END RSA PRIVATE KEY-----\nRemediation after.","other":"kept"}`,
			want:      `{"threatModel":"Finding before\n[REDACTED]\nRemediation after.","other":"kept"}`,
			forbidden: []string{body, "BEGIN RSA PRIVATE KEY"},
		},
		{
			name:      "contained PEM block alongside unrelated array elements preserves surrounding text",
			input:     `{"lines":["Finding before\n-----BEGIN RSA PRIVATE KEY-----\n` + body + `\n-----END RSA PRIVATE KEY-----\nRemediation after.","unrelated"]}`,
			want:      `{"lines":["Finding before\n[REDACTED]\nRemediation after.","unrelated"]}`,
			forbidden: []string{body, "BEGIN RSA PRIVATE KEY"},
		},
		{
			name:      "quoted assignment spanning PEM leaves",
			input:     `{"lines":["kept","password = \"-----BEGIN RSA PRIVATE KEY-----","` + body + `","-----END RSA PRIVATE KEY-----","violet-meadow-copper-kettle\"","tail"]}`,
			want:      `{"lines":["kept","[REDACTED]","[REDACTED]","[REDACTED]","[REDACTED]","tail"]}`,
			forbidden: []string{body, "violet-meadow-copper-kettle"},
		},
		{
			name:      "multiline quoted command",
			input:     `{"command":"export PASSWORD=\"first\nviolet-meadow-copper-kettle\n\""}`,
			want:      `{"command":"export PASSWORD=\"[REDACTED]\""}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "escaped quote + punctuation",
			input:     `{"command":"password = \"prefix\\\",violet-meadow-copper-kettle\""}`,
			want:      `{"command":"password = \"[REDACTED]\""}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "escaped backtick in template literal",
			input:     `{"command":"const password = ` + "`prefix\\\\`violet-meadow-copper-kettle`" + `"}`,
			want:      `{"command":"const password = ` + "`[REDACTED]`" + `"}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "semicolon and newline separated single-quoted shell assignments",
			input:     `{"a":"PASSWORD='C:\\keys\\'; API_KEY='violet-meadow-copper-kettle' cmd","b":"PASSWORD='C:\\keys\\'\nAPI_KEY='amber-orchard-silver-cup'"}`,
			want:      `{"a":"PASSWORD='[REDACTED]'; API_KEY='[REDACTED]' cmd","b":"PASSWORD='[REDACTED]'\nAPI_KEY='[REDACTED]'"}`,
			forbidden: []string{"violet-meadow-copper-kettle", "amber-orchard-silver-cup"},
		},
		{
			name:      "two disjoint split secrets preserve intervening field",
			input:     `{"first":["the token is ","violet-meadow-copper-kettle"],"severity":"critical","second":["the token is ","amber-orchard-silver-cup"]}`,
			want:      `{"first":["the token is ","[REDACTED]"],"severity":"critical","second":["the token is ","[REDACTED]"]}`,
			forbidden: []string{"violet-meadow-copper-kettle", "amber-orchard-silver-cup"},
		},
		{
			name:      "adjacent Go raw-string assignments and backslash-newline continuation",
			input:     `{"go":"password = ` + "`C:\\\\keys\\\\`; api_key = `violet-meadow-copper-kettle`" + `","go_const":"const password = ` + "`C:\\\\keys\\\\`; const apiKey = `violet-meadow-copper-kettle`" + `","sh_mid":"PASSWORD='C:\\keys\\'; echo ready; API_KEY='violet-meadow-copper-kettle'","sh":"PASSWORD=first\\\nprivate-tail done"}`,
			want:      `{"go":"password = ` + "`[REDACTED]`; api_key = `[REDACTED]`" + `","go_const":"const password = ` + "`[REDACTED]`; const apiKey = `[REDACTED]`" + `","sh_mid":"PASSWORD='[REDACTED]'; echo ready; API_KEY='[REDACTED]'","sh":"PASSWORD=[REDACTED] done"}`,
			forbidden: []string{"violet-meadow-copper-kettle", "private-tail"},
		},
		{
			name:      "repeated leaf value after split quoted credential",
			input:     `["password = \"prefix\\\"","violet-meadow-copper-kettle","suffix\"","violet-meadow-copper-kettle","tail"]`,
			want:      `["[REDACTED]","[REDACTED]","[REDACTED]","violet-meadow-copper-kettle","tail"]`,
			forbidden: nil,
		},
		{
			name:      "nested JS template, comma-separated Go map, intervening assignment, and form feed",
			input:     `{"js":"const password = ` + "`prefix${`violet-meadow-copper-kettle`}`" + `","go":"map[string]string{\"password\": ` + "`C:\\\\keys\\\\`, \\\"api_key\\\": `amber-orchard-silver-cup`" + `}","sh":"PASSWORD='C:\\keys\\'; TOKEN=one; API_KEY='violet-meadow-copper-kettle'","sh_and":"PASSWORD='C:\\keys\\' && API_KEY='amber-orchard-silver-cup'","ff":"PASSWORD=first\fAPI_KEY=\"amber-orchard-silver-cup\""}`,
			want:      `{"js":"const password = ` + "`[REDACTED]`" + `","go":"map[string]string{\"password\": ` + "`[REDACTED]`, \\\"api_key\\\": `[REDACTED]`" + `}","sh":"PASSWORD='[REDACTED]'; TOKEN=[REDACTED] API_KEY='[REDACTED]'","sh_and":"PASSWORD='[REDACTED]' && API_KEY='[REDACTED]'","ff":"PASSWORD=[REDACTED]\fAPI_KEY=\"[REDACTED]\""}`,
			forbidden: []string{"violet-meadow-copper-kettle", "amber-orchard-silver-cup"},
		},
		{
			name:      "credential in URL object key preserves non-secret object value",
			input:     `{"https://alice:synthetic-password@example.test/check":{"severity":"critical","description":"SQL injection"}}`,
			want:      `{"https://[REDACTED]@example.test/check":{"severity":"critical","description":"SQL injection"}}`,
			forbidden: []string{"synthetic-password"},
		},
		{
			name:      "distinct URL keys with different credentials remain distinct after redaction",
			input:     `{"https://alice:secret1@example.test/check":"finding-a","https://[REDACTED]@example.test/check (2)":"existing","https://bob:secret2@example.test/check":"finding-b","https://bob:secret2@example.test/check":"finding-b-dup","https://carol:secret3@example.test/check":"finding-c"}`,
			want:      `{"https://[REDACTED]@example.test/check":"finding-a","https://[REDACTED]@example.test/check (2)":"existing","https://[REDACTED]@example.test/check (3)":"finding-b","https://[REDACTED]@example.test/check (3)":"finding-b-dup","https://[REDACTED]@example.test/check (4)":"finding-c"}`,
			forbidden: []string{"secret1", "secret2", "secret3"},
		},
		{
			name:      "duplicate unredacted keys are preserved without renaming",
			input:     `{"a":"kept","a":"last"}`,
			want:      `{"a":"kept","a":"last"}`,
			forbidden: nil,
		},
		{
			name:      "escaped quote followed by CLI option stays redacted inside JSON command",
			input:     `{"command":"password = \"prefix\\\" --token=x violet-meadow-copper-kettle\""}`,
			want:      `{"command":"password = \"[REDACTED]\""}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "escaped-quoted assignment split across adjacent string leaves",
			input:     `{"parts":["const token = \\\"first","violet-meadow-copper-kettle\\\"","tail"]}`,
			want:      `{"parts":["[REDACTED]","[REDACTED]","tail"]}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "unterminated multiline backtick assignment in JSON command",
			input:     `{"command":"password = ` + "`first\\nviolet-meadow-copper-kettle\\n" + `"}`,
			want:      `{"command":"password = [REDACTED]"}`,
			forbidden: []string{"violet-meadow-copper-kettle"},
		},
		{
			name:      "Go raw string with apostrophe, escaped backtick option, and PowerShell paths in JSON",
			input:     `{"go":"password := ` + "`${don't} violet-meadow-copper-kettle`" + `","js":"const password = ` + "`first\\\\` --token=x amber-orchard-silver-cup`" + `","js_re":"const password = ` + "`${/[}`]/.source}violet-meadow-copper-kettle`;" + `","ps":"$password = \"C:\\keys\\\"; $apiKey = \"synthetic-second-credential\""}`,
			want:      `{"go":"password := ` + "`[REDACTED]`" + `","js":"const password = ` + "`[REDACTED]`" + `","js_re":"const password = ` + "`[REDACTED]`;" + `","ps":"$password = \"[REDACTED]\"; $apiKey = \"[REDACTED]\""}`,
			forbidden: []string{"violet-meadow-copper-kettle", "amber-orchard-silver-cup", "synthetic-second-credential"},
		},
		{
			name:      "unrelated object field after dangling TOKEN= or prose note stays unredacted",
			input:     `{"command":"TOKEN=","severity":"critical","note":"the token is ","status":"validated","description":"SQL injection"}`,
			want:      `{"command":"TOKEN=","severity":"critical","note":"the token is ","status":"validated","description":"SQL injection"}`,
			forbidden: nil,
		},
		{
			name:      "return regex in JS template and escaped quote with token= suffix in JSON",
			input:     `{"js_ret":"const password = ` + "`${(() => { return /[}`]/.source; })()}synthetic-private-tail`;" + `","js_esc":"const password = \"prefix\\\"; correct-horse-battery-staple-token=\";","js_esc_note":"const password = \"prefix\\\"; private-tail; token=\"; const note = \"a\\\"b\";","split_assign":["PASSWORD=","first-half","private-tail"," tail"]}`,
			want:      `{"js_ret":"const password = ` + "`[REDACTED]`;" + `","js_esc":"const password = \"[REDACTED]\";","js_esc_note":"const password = \"[REDACTED]\"; const note = \"a\\\"b\";","split_assign":["PASSWORD=","[REDACTED]","[REDACTED]"," tail"]}`,
			forbidden: []string{"synthetic-private-tail", "correct-horse-battery-staple", "private-tail", "first-half"},
		},
		{
			name:      "split well-known token and split cookie header across array elements",
			input:     `{"parts":["kept","ghp_abcdefghij","klmnopqrstuvwxyz0123"," tail"],"headers":["Cookie: sessionid=","first","violet-meadow-copper-kettle"],"chained":["Cookie: sid=first","second\npassword=third","fourth"],"escapedCont":["PASSWORD=first\\"," private-tail done"],"escapedCRLF":["PASSWORD=first\\","\r","\nfixture-tail"," done"],"escapedOpenQuote":["const ","token = \\","\"first synthetic-private-tail last\\\" done"],"shellConcat":["PASSWORD=prefix","\"secret suffix\"","private-tail-canary"," done"],"bearer":["Authorization: Bearer first-half","private-tail"],"cookieMid":["Cookie: sessionid=first-half","private-tail"],"urlMid":["https://example.test/a?sig=first-half","private-tail"],"assignMid":["PASSWORD=first-half","private-tail"," go test ./..."],"assignSpace":["PASSWORD=first-half","synthetic-private-tail and public"],"proseMid":["the token is first-half","private-tail"," go test ./..."],"Cookie: sid=example":{"severity":"critical"},"password.ghp_abcdefghijklmnopqrstuvwxyz0123":"synthetic-private-value","severity":"critical"}`,
			want:      `{"parts":["kept","[REDACTED]","[REDACTED]"," tail"],"headers":["[REDACTED]","[REDACTED]","[REDACTED]"],"chained":["[REDACTED]","[REDACTED]","[REDACTED]"],"escapedCont":["[REDACTED]","[REDACTED]"],"escapedCRLF":["[REDACTED]","[REDACTED]","[REDACTED]"," done"],"escapedOpenQuote":["const ","[REDACTED]","[REDACTED]"],"shellConcat":["[REDACTED]","[REDACTED]","[REDACTED]"," done"],"bearer":["[REDACTED]","[REDACTED]"],"cookieMid":["[REDACTED]","[REDACTED]"],"urlMid":["[REDACTED]","[REDACTED]"],"assignMid":["[REDACTED]","[REDACTED]"," go test ./..."],"assignSpace":["[REDACTED]","[REDACTED]"],"proseMid":["[REDACTED]","[REDACTED]"," go test ./..."],"Cookie: [REDACTED]":{"severity":"critical"},"password.[REDACTED]":"[REDACTED]","severity":"critical"}`,
			forbidden: []string{"ghp_abcdefghij", "klmnopqrstuvwxyz0123", "violet-meadow-copper-kettle", "first-half", "private-tail", "synthetic-private-tail", "third", "fourth", "sid=example", "fixture-tail", "private-tail-canary", "synthetic-private-value"},
		},
		{
			name:      "complete token in object field preserves metadata while adjacent array continuation is redacted",
			input:     `{"example":"ghp_abcdefghijklmnopqrstuvwxyz0123","severity":"critical","status":"validated","parts":["kept","ghp_abcdefghijklmnopqrstuvwxyz0123"," tail"],"steps":["export TOKEN=\"synthetic-value\"","go test ./..."],"lines":["export TOKEN=synthetic-value\n","go test ./..."]}`,
			want:      `{"example":"[REDACTED]","severity":"critical","status":"validated","parts":["kept","[REDACTED]"," tail"],"steps":["export TOKEN=\"[REDACTED]\"","go test ./..."],"lines":["export TOKEN=[REDACTED]\n","go test ./..."]}`,
			forbidden: []string{"ghp_abcdefghijklmnopqrstuvwxyz0123", "synthetic-value"},
		},
		{
			name:      "split token array followed by metadata preserves metadata",
			input:     `{"parts":["ghp_abcdefghij","klmnopqrstuvwxyz0123"],"severity":"critical","status":"validated"}`,
			want:      `{"parts":["[REDACTED]","[REDACTED]"],"severity":"critical","status":"validated"}`,
			forbidden: []string{"ghp_abcdefghij", "klmnopqrstuvwxyz0123"},
		},
		{
			name:      "split token fragments with alphabetic, numeric, and single-char suffixes",
			input:     `{"mixed":["ghp_abcdefghijklmnopqrstuvwxyz0123 and ghp_abcdefghij","klmnopqrstuvwxyz0123"],"longSplit":["ghp_abcdefghijklmnopqrst","uvwxyz0123456789"],"alpha":["ghp_abcdefghijklmnopqrst","uvwxyzabcdefghij"],"num":["ghp_abcdefghijklmnopqrst","9"],"single":["ghp_abcdefghijklmnopqrst","z"],"severity":"critical"}`,
			want:      `{"mixed":["[REDACTED]","[REDACTED]"],"longSplit":["[REDACTED]","[REDACTED]"],"alpha":["[REDACTED]","[REDACTED]"],"num":["[REDACTED]","[REDACTED]"],"single":["[REDACTED]","[REDACTED]"],"severity":"critical"}`,
			forbidden: []string{"ghp_abcdefghijklmnopqrstuvwxyz0123", "ghp_abcdefghij", "klmnopqrstuvwxyz0123", "ghp_abcdefghijklmnopqrst", "uvwxyz0123456789", "uvwxyzabcdefghij"},
		},
		{
			name:      "incomplete quoted assignment and escaped whitespace in JSON command",
			input:     `{"open":"password=\"correct horse battery","openEsc":"password=\"prefix\\\"private-tail","escaped":"PASSWORD=correct\\ horse done","shell":"PASSWORD=prefix\"secret suffix\" done","expr":"password = \"secret-value\"+suffix;","budget_tokens":2048,"api_key_tokens":987654321,"reset_tokens":123456,"tokenUsage":[5,7]}`,
			want:      `{"open":"password=[REDACTED]","openEsc":"password=[REDACTED]","escaped":"PASSWORD=[REDACTED] done","shell":"PASSWORD=[REDACTED] done","expr":"password = \"[REDACTED]\"+suffix;","budget_tokens":2048,"api_key_tokens":"[REDACTED]","reset_tokens":"[REDACTED]","tokenUsage":[5,7]}`,
			forbidden: []string{"correct horse battery", "private-tail", "horse", "secret suffix", "secret-value", "987654321", "123456"},
		},
		{
			name:      "PEM marker in object key masks payload through END marker while preserving trailing fields",
			input:     `{"-----BEGIN RSA PRIVATE KEY-----":"` + body + `","footer":"-----END RSA PRIVATE KEY-----","after":"kept"}`,
			want:      `{"[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","after":"kept"}`,
			forbidden: []string{body, "BEGIN RSA PRIVATE KEY"},
		},
		{
			name:      "PEM marker in object key with single value masks payload",
			input:     `{"-----BEGIN RSA PRIVATE KEY-----":"` + body + `"}`,
			want:      `{"[REDACTED]":"[REDACTED]"}`,
			forbidden: []string{body, "BEGIN RSA PRIVATE KEY"},
		},
		{
			name:      "PEM body stored as object key is masked through END key",
			input:     `{"-----BEGIN PRIVATE KEY-----":"","` + body + `":"","-----END PRIVATE KEY-----":"","after":"kept"}`,
			want:      `{"[REDACTED]":"","[REDACTED] (2)":"","[REDACTED] (3)":"","after":"kept"}`,
			forbidden: []string{body, "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "PEM BEGIN in value and body in subsequent object key are masked",
			input:     `{"head":"-----BEGIN PRIVATE KEY-----","` + body + `":"","footer":"-----END PRIVATE KEY-----","after":"kept"}`,
			want:      `{"head":"[REDACTED]","[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","after":"kept"}`,
			forbidden: []string{body, "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "PEM body key with non-empty value is also masked",
			input:     `{"head":"-----BEGIN PRIVATE KEY-----","` + body + `":"second-body","footer":"-----END PRIVATE KEY-----","after":"kept"}`,
			want:      `{"head":"[REDACTED]","[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","after":"kept"}`,
			forbidden: []string{body, "second-body", "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "multiline PEM body key with non-empty value is masked",
			input:     `{"head":"-----BEGIN PRIVATE KEY-----","` + body[:20] + `\n` + body[20:] + `":"second-body","footer":"-----END PRIVATE KEY-----","after":"kept"}`,
			want:      `{"head":"[REDACTED]","[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","after":"kept"}`,
			forbidden: []string{body[:20], body[20:], "second-body", "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "short PEM body key with non-empty value is masked",
			input:     `{"-----BEGIN PRIVATE KEY-----":"x","YWJj":"y","-----END PRIVATE KEY-----":"","after":"kept"}`,
			want:      `{"[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","[REDACTED] (3)":"","after":"kept"}`,
			forbidden: []string{"YWJj", "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "short PEM base64 key after value BEGIN is masked",
			input:     `{"head":"-----BEGIN PRIVATE KEY-----","QUJDRA==":"remaining-body","abcd":"tail-body","data":"more-body","body":"another-body","foot":"-----END PRIVATE KEY-----","after":"kept"}`,
			want:      `{"head":"[REDACTED]","[REDACTED]":"[REDACTED]","[REDACTED] (2)":"[REDACTED]","[REDACTED] (3)":"[REDACTED]","[REDACTED] (4)":"[REDACTED]","[REDACTED] (5)":"[REDACTED]","after":"kept"}`,
			forbidden: []string{"QUJDRA==", "abcd", "data", `"body"`, `"foot"`, "remaining-body", "tail-body", "more-body", "another-body", "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
		{
			name:      "split assignment across already-masked or independently redacted boundary leaf",
			input:     `{"masked":["PASSWORD","=first","private-tail"," done"],"inline":["pass","word = \"prefix ghp_abcdefghijklmnopqrstuvwxyz0123 ","private-tail\""," done"],"openQuoted":["password = \"prefix ","private-tail\""," done"],"escapedLeaf":["password=\"prefix\\","\"inside ","synthetic-private-tail\""],"splitSingleEsc":["password = 'prefix\\","' part-one ","private-tail' done"],"splitInnerHead":["p","assword = \"prefix\\\"; synthetic-private-canary; token=","\";"],"splitShellAdjQuoted":["PASSWORD","=\"prefix\"","'synthetic-private-canary' done"],"splitCookieMask":["Cookie: ","s","id=firstsynthetic-private-canary"],"splitArrowOp":[":api_key =","> \"first ","VIOLETMEADOWCOPPERKETTLE last\""],"splitSemiAssign":["PASSWORD='C:\\keys\\'; API_KEY=","'","violet-meadow-copper-kettle' cmd"],"splitRegexBT":["const password = ` + "`${/[}`" + `","]/.source}VIOLETMEADOWCOPPERKETTLE` + "`;" + `"],"splitDot":"const password = \"prefix\\\"; violet-meadow-copper-kettle; token=\".split('\"');","cookieSplitName":["Cookie: sid=first","second\npass","word=synthetic-private-tail"],"proseSplitPrefix":["the token ","is f","irstviolet-meadow-copper-kettle done"],"innerAssign":["p","assword = \"prefix token=x"," violet-meadow-copper-kettle\" done"],"nestedTemplate":["const password = ` + "`prefix$" + `","{` + "`first" + `"," violet-meadow-copper-kettle` + "`}` done" + `"],"shellNL":["PASSWORD=first\\\n","violet-meadow-copper-kettle"," done"],"shellCRLF":["PASSWORD=first\\\r\n","violet-meadow-copper-kettle"," done"],"shellQuotedSplit":["PASSWORD=","\"first\"","private-tail"," done"],"shellAdjacentQuoted":["PASSWORD=\"prefix\"","'synthetic-private-canary'"," done"],"shellAdjacentOpenQuote":["PASSWORD=\"prefix\"'","synthetic-private-canary' done"],"shellAdjacentMidQuote":["PASSWORD=prefix\"v","iolet-meadow-copper-kettle\" done"],"shellAdjacentWord":["PASSWORD=\"prefix\"","private-tail"," done"],"shellAdjacentWordSpace":["PASSWORD=\"prefix\"","private-tail done"],"shellRedactedAdjacent":["PASSWORD=\"[REDACTED]\"","private-tail-canary"," done"],"shellRedactedSplitName":["PASS","WORD=\"[REDACTED]\"","private-tail-canary"," done"],"splitAfterSemi":["password = \"prefix\"; to","ken=first","private-tail"," done"],"splitGoOp":["password :","= ","\"first syntheticCanaryXYZ last\""],"splitGoOpLeadSpace":["secret :","="," \"prefix violet-meadow-copper-kettle\" done"],"splitGoOpChunked":["password :","= \"first v","iolet-mead","ow-copper-","kettle las","t\" done"],"splitEscOp":["const token ","= \\","\"first syntheticCanaryXYZ last\\\""],"Cookie":"sid=violet-meadow-copper-kettle","Set-Cookie":"session=synthetic-private-tail","Authorization":"B\u0065arer opaque-private-value","Authorization:":"Bearer opaque-colon-auth","Txn-Token:":"opaque-txn-value","Proxy-Authorization":"B\u0061sic opaque-proxy-value","password ":"arbitrary-secret","ghp_abcdefghijklmnopqrstuvwxyz0123 password":"synthetic-private-password-value","splitEscNested":["const to","ken = \\\"prefix token=x"," private-tail\\\" done"],"splitEscNestedFour":["const to","ken = \\\"prefix token=x","y ","private-tail\\\" done"],"jsComment":"const password = ` + "`${(() => { if (true) /* ready */ /[}}`]/.test('x'); return ''; })()}violet-meadow-copper-kettle`;" + `","jsParenStr":"const password = ` + "`${(() => { if (\\\")\\\") /[}}`]/.test('x'); return ''; })()}violet-meadow-copper-kettle`;" + `","jsRegexParen":"const password = ` + "`${(()=>{if(/\\\\)/.test(x))/[}}`]/.test(x);return(1)})()}synthetic-private-tail`;" + `","jsForAwait":"const password = ` + "`${(async()=>{for/**/await(x/**/of/**/xs)/[}}`]/.test(x)})()}synthetic-private-tail`;" + `","jsForAwaitSpace":"const password = ` + "`${(async()=>{for await(const x of []) /[}}`]/.test(x);return 1})()}synthetic-private-canary`;" + `","jsIfFormFeed":"const password = ` + "`${(()=>{if\\f(x)/[}}`]/.test(x);return 1})()}synthetic-private-canary`;" + `","jsForAwaitSplit":["const password = ` + "`${(async()=>{for/**/await(x/**/of/**/xs)/[}}`]/.test(x)})()}" + `","synthetic-private-tail` + "`;" + `"],"jsSpread":"password = ` + "`prefix${String(.../[}`]/.source)}synthetic-private-tail`;" + `","jsSpreadSplit":["password = ` + "`prefix${String(.." + `","./[}` + "`" + `]/.source)}synthetic-private-tail` + "`;" + `"],"jsDebugger":"const password = ` + "`${(() => { debugger\\n/[}}`]/.test('x'); return 1; })()}SYNTHETICCANARY9XYZ`;" + `","jsDebuggerSplit":["const password = ` + "`${(() => { debugger\\n/[}`" + `","]/.test('x'); return 1; })()}SYNTHETICCANARY9XYZ` + "`;" + `"],"jsBreakNL":"const password = ` + "`${(() => { while (true) { break\\n/[}}`]/.test('x'); } })()}SYNTHETICCANARY9XYZ`;" + `","jsContinueLabel":"const password = ` + "`${(() => { outer: while (true) { continue outer\\n/[}}`]/.test('x'); } })()}SYNTHETICCANARY9XYZ`;" + `","jsBreakSplit":["const password = ` + "`${(() => { while (true) { break\\n/[}`" + `","]/.test('x'); } })()}SYNTHETICCANARY9XYZ` + "`;" + `"],"jsUnicodeNBSP":"const password = ` + "`${(() => { if\\u00a0(true) /[}}`]/.test('x'); })()}SYNTHETICCANARY9XYZ`;" + `","jsUnicodeLS":"const password = ` + "`${(() => { if(true)\\u2028/[}}`]/.test('x'); })()}SYNTHETICCANARY9XYZ`;" + `","jsUnicodeLSSplit":["const password = ` + "`${(() => { if(true)\\u2028/[}`" + `","]/.test('x'); })()}SYNTHETICCANARY9XYZ` + "`;" + `"],"jsObjDiv":"const password = ` + "`${{} / /[}`]/.source}synthetic-private-canary`;" + `","jsObjDivSplit":["const password = ` + "`${{} / /[}`" + `","]/.source}synthetic-private-canary` + "`;" + `"],"jsPropReturn":"const password = ` + "`${({return:1}).return/(/[}`]/.source.length)}SYNTHETICCANARY9XYZ`;" + `","jsPropReturnSplit":["const password = ` + "`${({return:1})." + `","return/(/[}` + "`" + `","]/.source.length)}SYNTHETICCANARY9XYZ` + "`;" + `"],"jsLabelBlock":"const password = ` + "`${(()=>{label:{}/[}}`]/.test(0);return(0)})()}synthetic-private-canary`;" + `","jsLabelBlockSplit":["const password = ` + "`${(()=>{label:{}/[}`" + `","]/.test(0);return(0)})()}synthetic-private-canary` + "`;" + `"],"jsPostfixInc":"const password = ` + "`${x++ / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsPostfixDec":"const password = ` + "`${x-- / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsPostfixIncSplit":["const password = ` + "`${x+" + `","+ / /[}` + "`" + `","]/.source}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsFuncExprDiv":"const password = ` + "`${function(){} / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsClassExprDiv":"const password = ` + "`${class{} / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsOfVarDiv":"const password = ` + "`${of / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsFuncExprSplit":["const password = ` + "`${function(){}" + `"," / /[}` + "`" + `","]/.source}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsUnicodeIdent":"const password = ` + "`${πreturn / /[}`]/.source}private-canary`;" + `","jsUnicodeIdentSplit":["const password = ` + "`${πreturn / /[}`" + `","]/.source}private-canary` + "`;" + `"],"jsUnicodeComb":"const password = ` + "`${x\\u0301return/(/[}`]/.source.length)}PRIVATE_CANARY`;" + `","jsUnicodeZWNJ":"const password = ` + "`${x\\u200creturn/(/[}`]/.source.length)}PRIVATE_CANARY`;" + `","jsUnicodeCombSplit":["const password = ` + "`${x\\u0301return/(/[}`" + `","]/.source.length)}PRIVATE_CANARY` + "`;" + `"],"jsNestedClass":"const password = ` + "`${class extends class {} {} / /[}`]/.source}PRIVATE_SUFFIX_CANARY`;" + `","jsNestedClassSplit":["const password = ` + "`${class extends class {} {}" + `"," / /[}` + "`" + `","]/.source}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsPrivateProp":"const password = ` + "`${this.#return/(/[}`]/.source.length)}private-tail`;" + `","jsPrivatePropSplit":["const password = ` + "`${this.#" + `","return/(/[}` + "`" + `","]/.source.length)}private-tail` + "`;" + `"],"jsPrefixIncNL":"const password = ` + "`${(()=>{let x=1;x\\n++/[}}`]/.lastIndex;return 0})()}PRIVATE_SUFFIX_CANARY`;" + `","jsPrefixIncBlockComment":"const password = ` + "`${(()=>{let x=1;x/*\\n*/++/[}}`]/.lastIndex;return 0})()}PRIVATE_SUFFIX_CANARY`;" + `","jsPrefixIncSplit":["const password = ` + "`${(()=>{let x=1;x\\n" + `","++/[}` + "`" + `","]/.lastIndex;return 0})()}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsForOfVar":"const password = ` + "`${(()=>{let of=1;for(of / /[}}`]/.source.length;;)break;return 0})()}PRIVATE_SUFFIX_CANARY`;" + `","jsForOfVarSplit":["const password = ` + "`${(()=>{let of=1;for(of" + `"," / /[}` + "`" + `","]/.source.length;;)break;return 0})()}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsForOfRegex":"const password = ` + "`${(()=>{for(const x of /[}}`]/.source)break;return 0})()}PRIVATE_SUFFIX_CANARY`;" + `","jsSwitchCaseBlock":"const password = ` + "`${(() => { switch (1) { case 1: {} /[}}}`]/.test('x'); } })()}SYNTHETIC_CASE_CANARY`;" + `","jsSwitchCaseSplit":["const password = ` + "`${(() => { switch (1) { case 1: {} /[}`" + `","}]/.test('x'); } })()}SYNTHETIC_CASE_CANARY` + "`;" + `"],"jsSwitchCaseOpt":"const password = ` + "`${(() => { switch (1) { case a?.b ?? 1: {} /[}}}`]/.test('x'); } })()}SYNTHETIC_CASE_CANARY`;" + `","jsExtendsRegex":"const password = ` + "`${class/**/extends/[}`]/.constructor{}}PRIVATE_SUFFIX_CANARY`;" + `","jsExtendsRegexSplit":["const password = ` + "`${class/**/extends/[}`" + `","]/.constructor{}}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"commaDecl":"const token=\"first-value\",password = \"second-private-value\";","shellEscQuote":"PASSWORD=\"first\\\"; private-tail-canary; TOKEN=\"last NOTE='\"'","shellWinEscQuote":"PASSWORD=\"C:\\keys\\\"; synthetic-private-canary; TOKEN=\" printf '\"'","shellSingleWinPath":"PASSWORD='C:\\keys\\' printf '%s\\n' ready","shellAdjPrintf":"PASSWORD=prefix\"synthetic-private-value\" printf '\"'","pemNum":["-----BEGIN PRIVATE KEY-----",12345678,"-----END PRIVATE KEY-----",9876],"dotenvArrow":"PASSWORD=>violet-meadow-copper-kettle","proseTwoPass":["the token is ","synthetic-private-value","public-tail"],"closed":["pass","word = \"ghp_abcdefghijklmnopqrstuvwxyz0123\"","unrelated"]}`,
			want:      `{"masked":["PASSWORD","[REDACTED]","[REDACTED]"," done"],"inline":["pass","[REDACTED]","[REDACTED]"," done"],"openQuoted":["[REDACTED]","[REDACTED]"," done"],"escapedLeaf":["[REDACTED]","[REDACTED]","[REDACTED]"],"splitSingleEsc":["[REDACTED]","[REDACTED]","[REDACTED]"],"splitInnerHead":["p","[REDACTED]","[REDACTED]"],"splitShellAdjQuoted":["PASSWORD","[REDACTED]","[REDACTED]"],"splitCookieMask":["Cookie:[REDACTED]","[REDACTED]","[REDACTED]"],"splitArrowOp":[":api_key =","[REDACTED]","[REDACTED]"],"splitSemiAssign":["PASSWORD='[REDACTED]'; API_KEY=","[REDACTED]","[REDACTED]"],"splitRegexBT":["[REDACTED]","[REDACTED]"],"splitDot":"const password = \"[REDACTED]\".split('\"');","cookieSplitName":["[REDACTED]","[REDACTED]","[REDACTED]"],"proseSplitPrefix":["the token ","[REDACTED]","[REDACTED]"],"innerAssign":["p","[REDACTED]","[REDACTED]"],"nestedTemplate":["[REDACTED]","[REDACTED]","[REDACTED]"],"shellNL":["[REDACTED]","[REDACTED]"," done"],"shellCRLF":["[REDACTED]","[REDACTED]"," done"],"shellQuotedSplit":["PASSWORD=","[REDACTED]","[REDACTED]"," done"],"shellAdjacentQuoted":["[REDACTED]","[REDACTED]"," done"],"shellAdjacentOpenQuote":["[REDACTED]","[REDACTED]"],"shellAdjacentMidQuote":["[REDACTED]","[REDACTED]"],"shellAdjacentWord":["[REDACTED]","[REDACTED]"," done"],"shellAdjacentWordSpace":["[REDACTED]","[REDACTED]"],"shellRedactedAdjacent":["[REDACTED]","[REDACTED]"," done"],"shellRedactedSplitName":["PASS","[REDACTED]","[REDACTED]"," done"],"splitAfterSemi":["password = \"[REDACTED]\"; to","[REDACTED]","[REDACTED]"," done"],"splitGoOp":["password :","[REDACTED]","[REDACTED]"],"splitGoOpLeadSpace":["secret :","[REDACTED]","[REDACTED]"],"splitGoOpChunked":["password :","[REDACTED]","[REDACTED]","[REDACTED]","[REDACTED]","[REDACTED]"],"splitEscOp":["const token ","[REDACTED]","[REDACTED]"],"Cookie":"[REDACTED]","Set-Cookie":"[REDACTED]","Authorization":"[REDACTED]","Authorization:":"[REDACTED]","Txn-Token:":"[REDACTED]","Proxy-Authorization":"[REDACTED]","password ":"[REDACTED]","[REDACTED] password":"[REDACTED]","splitEscNested":["const to","[REDACTED]","[REDACTED]"],"splitEscNestedFour":["const to","[REDACTED]","[REDACTED]","[REDACTED]"],"jsComment":"const password = ` + "`[REDACTED]`;" + `","jsParenStr":"const password = ` + "`[REDACTED]`;" + `","jsRegexParen":"const password = ` + "`[REDACTED]`;" + `","jsForAwait":"const password = ` + "`[REDACTED]`;" + `","jsForAwaitSpace":"const password = ` + "`[REDACTED]`;" + `","jsIfFormFeed":"const password = ` + "`[REDACTED]`;" + `","jsForAwaitSplit":["[REDACTED]","[REDACTED]"],"jsSpread":"password = ` + "`[REDACTED]`;" + `","jsSpreadSplit":["[REDACTED]","[REDACTED]"],"jsDebugger":"const password = ` + "`[REDACTED]`;" + `","jsDebuggerSplit":["[REDACTED]","[REDACTED]"],"jsBreakNL":"const password = ` + "`[REDACTED]`;" + `","jsContinueLabel":"const password = ` + "`[REDACTED]`;" + `","jsBreakSplit":["[REDACTED]","[REDACTED]"],"jsUnicodeNBSP":"const password = ` + "`[REDACTED]`;" + `","jsUnicodeLS":"const password = ` + "`[REDACTED]`;" + `","jsUnicodeLSSplit":["[REDACTED]","[REDACTED]"],"jsObjDiv":"const password = ` + "`[REDACTED]`;" + `","jsObjDivSplit":["[REDACTED]","[REDACTED]"],"jsPropReturn":"const password = ` + "`[REDACTED]`;" + `","jsPropReturnSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsLabelBlock":"const password = ` + "`[REDACTED]`;" + `","jsLabelBlockSplit":["[REDACTED]","[REDACTED]"],"jsPostfixInc":"const password = ` + "`[REDACTED]`;" + `","jsPostfixDec":"const password = ` + "`[REDACTED]`;" + `","jsPostfixIncSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsFuncExprDiv":"const password = ` + "`[REDACTED]`;" + `","jsClassExprDiv":"const password = ` + "`[REDACTED]`;" + `","jsOfVarDiv":"const password = ` + "`[REDACTED]`;" + `","jsFuncExprSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsUnicodeIdent":"const password = ` + "`[REDACTED]`;" + `","jsUnicodeIdentSplit":["[REDACTED]","[REDACTED]"],"jsUnicodeComb":"const password = ` + "`[REDACTED]`;" + `","jsUnicodeZWNJ":"const password = ` + "`[REDACTED]`;" + `","jsUnicodeCombSplit":["[REDACTED]","[REDACTED]"],"jsNestedClass":"const password = ` + "`[REDACTED]`;" + `","jsNestedClassSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsPrivateProp":"const password = ` + "`[REDACTED]`;" + `","jsPrivatePropSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsPrefixIncNL":"const password = ` + "`[REDACTED]`;" + `","jsPrefixIncBlockComment":"const password = ` + "`[REDACTED]`;" + `","jsPrefixIncSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsForOfVar":"const password = ` + "`[REDACTED]`;" + `","jsForOfVarSplit":["[REDACTED]","[REDACTED]","[REDACTED]"],"jsForOfRegex":"const password = ` + "`[REDACTED]`;" + `","jsSwitchCaseBlock":"const password = ` + "`[REDACTED]`;" + `","jsSwitchCaseSplit":["[REDACTED]","[REDACTED]"],"jsSwitchCaseOpt":"const password = ` + "`[REDACTED]`;" + `","jsExtendsRegex":"const password = ` + "`[REDACTED]`;" + `","jsExtendsRegexSplit":["[REDACTED]","[REDACTED]"],"commaDecl":"const token=\"[REDACTED]\",password = \"[REDACTED]\";","shellEscQuote":"PASSWORD=[REDACTED] NOTE='\"'","shellWinEscQuote":"PASSWORD=\"[REDACTED]\" printf '\"'","shellSingleWinPath":"PASSWORD='[REDACTED]' printf '%s\\n' ready","shellAdjPrintf":"PASSWORD=[REDACTED] printf '\"'","pemNum":["[REDACTED]","[REDACTED]","[REDACTED]",9876],"dotenvArrow":"PASSWORD=[REDACTED]","proseTwoPass":["the token is ","[REDACTED]","public-tail"],"closed":["pass","word = \"[REDACTED]\"","unrelated"]}`,
			forbidden: []string{"first", "private-tail", "private-tail-canary", "synthetic-private-tail", "synthetic-private-value", "synthetic-private-canary", "syntheticCanaryXYZ", "SYNTHETICCANARY9XYZ", "SYNTHETIC_CASE_CANARY", "PRIVATE_SUFFIX_CANARY", "PRIVATE_CANARY", "private-canary", "second-private-value", "arbitrary-secret", "synthetic-private-password-value", "opaque-private-value", "opaque-colon-auth", "opaque-txn-value", "opaque-proxy-value", "violet-meadow-copper-kettle", "VIOLETMEADOWCOPPERKETTLE", "ghp_abcdefghijklmnopqrstuvwxyz0123", "12345678", "part-one", "firstsynthetic-private-canary"},
		},
		{
			name:      "ASI function declaration, destructured for-of, nested switch, unfinished backtick, prose quotes, and multiword passphrase",
			input:     `{"jsASIFuncDecl":"const password = ` + "`${(()=>{0\\nfunction f() {}\\n/[}}`]/.test(\\\"x\\\");return 0})()}PRIVATE_SUFFIX_CANARY`;" + `","jsASIFuncDeclSplit":["const password = ` + "`${(()=>{0\\nfunction f() {}\\n/[}`" + `","]/.test(\\\"x\\\");return 0})()}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsForDestructOf":"const password = ` + "`${(() => {for (const {x} of /[}}`]/.source) {} })()}PRIVATE_SUFFIX_CANARY`;" + `","jsForDestructOfSplit":["const password = ` + "`${(() => {for (const {x} of /[}`" + `","]/.source) {} })()}PRIVATE_SUFFIX_CANARY` + "`;" + `"],"jsNestedSwitchCase":"const password = ` + "`${(() => { switch (1) { case (() => { switch (1) { case 1: break; } return 1; })(): {} /[}}}`]/.test(\\\"x\\\"); } })()}PRIVATE_CANARY_NESTED`;" + `","jsNestedSwitchCaseSplit":["const password = ` + "`${(() => { switch (1) { case (() => { switch (1) { case 1: break; } return 1; })(): {} /[}`" + `","}]/.test(\\\"x\\\"); } })()}PRIVATE_CANARY_NESTED` + "`;" + `"],"unterminatedBT":"password = ` + "`first private-tail-canary" + `","proseBacktick":"Use ` + "`API_KEY=example-value` with `curl`." + `","proseQuotes":"\"password=example-value\" and \"public-result\"","proseNote":"password is correct horse battery"}`,
			want:      `{"jsASIFuncDecl":"const password = ` + "`[REDACTED]`;" + `","jsASIFuncDeclSplit":["[REDACTED]","[REDACTED]"],"jsForDestructOf":"const password = ` + "`[REDACTED]`;" + `","jsForDestructOfSplit":["[REDACTED]","[REDACTED]"],"jsNestedSwitchCase":"const password = ` + "`[REDACTED]`;" + `","jsNestedSwitchCaseSplit":["[REDACTED]","[REDACTED]"],"unterminatedBT":"password = [REDACTED]","proseBacktick":"Use ` + "`API_KEY=[REDACTED]` with `curl`." + `","proseQuotes":"\"password=[REDACTED]\" and \"public-result\"","proseNote":"password is [REDACTED]"}`,
			forbidden: []string{"PRIVATE_SUFFIX_CANARY", "PRIVATE_CANARY_NESTED", "private-tail-canary", "example-value", "horse battery"},
		},
		{
			name:      "short PEM body key paired directly with END value is masked",
			input:     `{"head":"-----BEGIN PRIVATE KEY-----","abcd":"-----END PRIVATE KEY-----","after":"kept"}`,
			want:      `{"head":"[REDACTED]","[REDACTED]":"[REDACTED]","after":"kept"}`,
			forbidden: []string{"abcd", "BEGIN PRIVATE KEY", "END PRIVATE KEY"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := JSONDocument(tc.input, SensitiveText)
			if !ok || !json.Valid([]byte(got)) {
				t.Fatalf("JSONDocument(%s) = %s, %t, want valid JSON", tc.name, got, ok)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(got, secret) {
					t.Fatalf("JSONDocument(%s) leaked %q in %s", tc.name, secret, got)
				}
			}
			if got != tc.want {
				t.Fatalf("JSONDocument(%s) = %s, want %s", tc.name, got, tc.want)
			}
			if again, againOK := JSONDocument(got, SensitiveText); !againOK || again != got {
				t.Fatalf("JSONDocument(%s) second pass = %s, %t, want stable %s", tc.name, again, againOK, got)
			}
		})
	}
}

func TestJSONDocumentRejectsWhatItCannotRedactByValue(t *testing.T) {
	deep := strings.Repeat("[", maxJSONDocumentDepth+1) + strings.Repeat("]", maxJSONDocumentDepth+1)
	for _, input := range []string{"", "  ", `"password=x"`, "42", `Result: {"a":1}`, `{"a":1} trailing`, `{"a":`, `{"a":1}{"b":2}`} {
		if got, ok := JSONDocument(input, SensitiveText); ok || got != input {
			t.Fatalf("JSONDocument(%q) = %q, %t, want the input rejected unchanged", input, got, ok)
		}
	}
	deepSecret := strings.Repeat("[", maxJSONDocumentDepth) + `{"maxTokens":4096,"password":"secret"}` + strings.Repeat("]", maxJSONDocumentDepth)
	for _, input := range []string{deep, deepSecret} {
		got, ok := JSONDocument(input, SensitiveText)
		if !ok || !json.Valid([]byte(got)) || strings.Contains(got, "secret") || !strings.Contains(got, redactedValue) {
			t.Fatalf("JSONDocument(deep) = %q, %t, want valid redacted JSON", got, ok)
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
	if calls > 2 {
		t.Fatalf("JSONDocument() invoked redactText %d times on clean array of %d leaves, want <= 2", calls, len(items))
	}
	obj := make(map[string]any, 400)
	for i := range 400 {
		obj[fmt.Sprintf("field_%03d", i)] = fmt.Sprintf("value_%03d", i)
		obj[fmt.Sprintf("count_%03d", i)] = i
	}
	objRaw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	objCalls := 0
	objGot, objOK := JSONDocument(string(objRaw), func(s string) string {
		objCalls++
		return SensitiveText(s)
	})
	if !objOK || objGot != string(objRaw) {
		t.Fatalf("JSONDocument(clean object) = %q, %t, want unchanged", objGot, objOK)
	}
	if objCalls > 4 {
		t.Fatalf("JSONDocument() invoked redactText %d times on clean object with %d properties, want <= 4", objCalls, len(obj))
	}
}

func TestJSONDocumentRedactsExactCredentialSplitAcrossLeaves(t *testing.T) {
	credential := "orka-session-secret-0123456789abcdef"
	redactWithExact := func(s string) string {
		return SensitiveText(strings.ReplaceAll(s, credential, redactedValue))
	}
	input := `{"kept":"ok","parts":["` + credential[:16] + `","` + credential[16:] + `"],"after":"clean"}`
	got, ok := JSONDocumentWithExactValues(input, redactWithExact, []string{credential})
	if !ok || !json.Valid([]byte(got)) {
		t.Fatalf("JSONDocumentWithExactValues() = %s, %t, want valid JSON", got, ok)
	}
	if strings.Contains(got, credential[:16]) || strings.Contains(got, credential[16:]) {
		t.Fatalf("JSONDocumentWithExactValues() = %s, want both split credential leaves redacted", got)
	}
	want := `{"kept":"ok","parts":["[REDACTED]","[REDACTED]"],"after":"clean"}`
	if got != want {
		t.Fatalf("JSONDocumentWithExactValues() = %s, want %s", got, want)
	}
	contained := `{"kind":"result","text":"Important finding before ` + credential + ` and remediation after."}`
	containedGot, containedOK := JSONDocumentWithExactValues(contained, redactWithExact, []string{credential})
	if !containedOK || strings.Contains(containedGot, credential) {
		t.Fatalf("JSONDocumentWithExactValues(contained) = %s, %t, want credential redacted", containedGot, containedOK)
	}
	containedWant := `{"kind":"result","text":"Important finding before [REDACTED] and remediation after."}`
	if containedGot != containedWant {
		t.Fatalf("JSONDocumentWithExactValues(contained) = %s, want %s", containedGot, containedWant)
	}
	chained := `{"parts":["PASSWORD=first","` + credential[:16] + `","` + credential[16:] + `","private-tail"],"after":"clean"}`
	chainedGot, chainedOK := JSONDocumentWithExactValues(chained, redactWithExact, []string{credential})
	if !chainedOK || strings.Contains(chainedGot, "private-tail") || strings.Contains(chainedGot, credential[:16]) {
		t.Fatalf("JSONDocumentWithExactValues(chained) = %s, %t, want split assignment tail redacted", chainedGot, chainedOK)
	}
	chainedWant := `{"parts":["[REDACTED]","[REDACTED]","[REDACTED]","[REDACTED]"],"after":"clean"}`
	if chainedGot != chainedWant {
		t.Fatalf("JSONDocumentWithExactValues(chained) = %s, want %s", chainedGot, chainedWant)
	}
	headerThenNewline := `{"parts":["Cookie: sid=first","the token is ","private-tail","unrelated-after"]}`
	headerGot, headerOK := JSONDocumentWithExactValues(headerThenNewline, redactWithExact, []string{credential})
	headerWant := `{"parts":["[REDACTED]","[REDACTED]","[REDACTED]","unrelated-after"]}`
	if !headerOK || headerGot != headerWant {
		t.Fatalf("JSONDocumentWithExactValues(headerThenNewline) = %s, %t, want %s", headerGot, headerOK, headerWant)
	}
	overlapExact := "the token is private-tail"
	overlapGot, overlapOK := JSONDocumentWithExactValues(headerThenNewline, redactWithExact, []string{overlapExact})
	if !overlapOK || overlapGot != headerWant {
		t.Fatalf("JSONDocumentWithExactValues(overlapExact) = %s, %t, want %s", overlapGot, overlapOK, headerWant)
	}
	boundarySecret := `synthetic-credential-head-0123456789","tail-abcdef`
	boundaryDoc := `["synthetic-credential-head-0123456789","tail-abcdef"]`
	boundaryGot, boundaryOK := JSONDocumentWithExactValues(boundaryDoc, func(s string) string {
		return strings.ReplaceAll(SensitiveText(s), boundarySecret, "[REDACTED]")
	}, []string{boundarySecret})
	if !boundaryOK || !json.Valid([]byte(boundaryGot)) || strings.Contains(boundaryGot, boundarySecret) || boundaryGot != `"[REDACTED]"` {
		t.Fatalf("JSONDocumentWithExactValues(boundarySecret) = %s, %t, want %q", boundaryGot, boundaryOK, `"[REDACTED]"`)
	}
}

func TestSensitiveTextHandlesDeepUnfinishedNestedTemplatesLinearly(t *testing.T) {
	input := "password = `" + strings.Repeat("${`", 200) + "secret-tail"
	got := SensitiveText(input)
	if strings.Contains(got, "secret-tail") {
		t.Fatalf("SensitiveText() leaked unfinished nested template tail: %q", got)
	}
	if !HasOpenSensitiveAssignment(input) {
		t.Fatal("HasOpenSensitiveAssignment() = false, want true for unfinished nested template")
	}
	for _, open := range []string{
		`const token = \"prefix\\\"private-tail`,
		`const token = \'prefix\\\'private-tail`,
		"const password = `${(() => {\n<!-- } }`\nreturn 1; })()}",
		"const password = `${(() => {\n--> } }`\nreturn 1; })()}",
		"const password = `${class extends function() {} {} / /[}`]/.source}",
		"const password = `${(() => {for (using x of /[}}`]/.source) {} })()}",
		"const password = `${(() => { return\n{} /[}}`]/.test('x'); })()}",
		"const password = `${(() => { let x\n/[}}`]/.test(\"x\"); return 0; })()}",
	} {
		if !HasOpenSensitiveAssignment(open) {
			t.Fatalf("HasOpenSensitiveAssignment(%q) = false, want true", open)
		}
	}
	for _, closed := range []string{
		`const token = \"prefix\\\\\" done`,
		`const token = \'prefix\\\\\' done`,
		`const token = \"prefix\\\"inside\" done`,
	} {
		if HasOpenSensitiveAssignment(closed) {
			t.Fatalf("HasOpenSensitiveAssignment(%q) = true, want false", closed)
		}
	}
	longLine := strings.Repeat(`password = "a\"; token=" * 1; `, 6000)
	longRedacted := SensitiveText(longLine)
	if strings.Contains(longRedacted, `"a\"`) || !strings.Contains(longRedacted, `password = "[REDACTED]"`) {
		t.Fatalf("SensitiveText(longLine) failed to redact repeated escaped quotes")
	}
	mixedLine := strings.Repeat(`password = "a\"; token=" * 1; password = 'a\'; token=' * 1; `, 3000)
	mixedRedacted := SensitiveText(mixedLine)
	if strings.Contains(mixedRedacted, `"a\"`) || strings.Contains(mixedRedacted, `'a\'`) ||
		!strings.Contains(mixedRedacted, `password = "[REDACTED]"`) || !strings.Contains(mixedRedacted, `password = '[REDACTED]'`) {
		t.Fatalf("SensitiveText(mixedLine) failed to redact alternating quote types")
	}
	manySegments := "PASSWORD=prefix" + strings.Repeat(`"a"`, 6000) + " done"
	if got := SensitiveText(manySegments); got != "PASSWORD=[REDACTED] done" {
		t.Fatalf("SensitiveText(manySegments) = %q, want %q", got, "PASSWORD=[REDACTED] done")
	}
	manyInline := strings.Repeat("`API_KEY=\"secret\"` ", 6000)
	wantInline := strings.Repeat("`API_KEY=\"[REDACTED]\"` ", 6000)
	if got := SensitiveText(manyInline); got != wantInline {
		t.Fatalf("SensitiveText(manyInline) failed to preserve inline code spans linearly")
	}
	manyBacktickParts := make([]string, 0, 2002)
	manyBacktickParts = append(manyBacktickParts, "const password = `start")
	for range 2000 {
		manyBacktickParts = append(manyBacktickParts, "ab")
	}
	manyBacktickParts = append(manyBacktickParts, "tail-secret`")
	rawManyBacktick, err := json.Marshal(manyBacktickParts)
	if err != nil {
		t.Fatal(err)
	}
	gotManyBacktick, okManyBacktick := JSONDocument(string(rawManyBacktick), SensitiveText)
	if !okManyBacktick || strings.Contains(gotManyBacktick, "tail-secret") {
		t.Fatalf("JSONDocument(manyBacktickParts) failed to redact split backtick template linearly")
	}
	manyDivisions := "const password = `${" + strings.Repeat("1/", 10000) + "1}tail-secret`;"
	if got := SensitiveText(manyDivisions); got != "const password = `[REDACTED]`;" {
		t.Fatalf("SensitiveText(manyDivisions) = %q, want linearly redacted template", got)
	}
	manyShortBackticks := make([]string, 0, 6000)
	for range 2000 {
		manyShortBackticks = append(manyShortBackticks, "password = `", "value`", " ")
	}
	rawShortBackticks, err := json.Marshal(manyShortBackticks)
	if err != nil {
		t.Fatal(err)
	}
	gotShortBackticks, okShortBackticks := JSONDocument(string(rawShortBackticks), SensitiveText)
	if !okShortBackticks || strings.Contains(gotShortBackticks, "value") {
		t.Fatalf("JSONDocument(manyShortBackticks) failed to redact repeated short backtick splits linearly")
	}
	nestedUnquoted := "PASSWORD=prefix" + strings.Repeat("`${", 2000) + "`secret-tail"
	if got := SensitiveText(nestedUnquoted); got != "PASSWORD=[REDACTED]" {
		t.Fatalf("SensitiveText(nestedUnquoted) = %q, want %q", got, "PASSWORD=[REDACTED]")
	}
	manyProseTokens := strings.Repeat("token is x. ", 6000)
	wantProseTokens := strings.Repeat("token is [REDACTED] ", 6000)
	if got := SensitiveText(manyProseTokens); got != wantProseTokens {
		t.Fatalf("SensitiveText(manyProseTokens) failed to redact repeated natural-language tokens linearly")
	}
	scalarTokenUsage := `{"tokenUsage":1234,"token_usage":5678,"tokenStats":42}`
	gotScalarUsage, okScalarUsage := JSONDocument(scalarTokenUsage, SensitiveText)
	if !okScalarUsage || gotScalarUsage != `{"tokenUsage":1234,"token_usage":5678,"tokenStats":"[REDACTED]"}` {
		t.Fatalf("JSONDocument(scalarTokenUsage) = %s, %t, want scalar tokenUsage preserved", gotScalarUsage, okScalarUsage)
	}
	decoratedKeys := `{"cookieJar":"session=abc123","authorization_header":"opaque-auth","proxyAuthorizationHeader":"Basic xyz","set_cookie_values":["a=1"],"authorizationPolicy":"allow-admin"}`
	gotDecorated, okDecorated := JSONDocument(decoratedKeys, SensitiveText)
	wantDecorated := `{"cookieJar":"[REDACTED]","authorization_header":"[REDACTED]","proxyAuthorizationHeader":"[REDACTED]","set_cookie_values":"[REDACTED]","authorizationPolicy":"allow-admin"}`
	if !okDecorated || gotDecorated != wantDecorated {
		t.Fatalf("JSONDocument(decoratedKeys) = %s, %t, want %s", gotDecorated, okDecorated, wantDecorated)
	}
}

func TestJSONDocumentSplitJSTemplateEdges(t *testing.T) {
	splitJSRedactions := map[string]struct {
		parts  []string
		canary string
	}{
		"htmlOpenSplit": {
			parts:  []string{"const password = `${(() => {\n<!", "-- } }`\nreturn 1; })()}PRIVATE_HTML_OPEN`;"},
			canary: "PRIVATE_HTML_OPEN",
		},
		"htmlCloseSplit": {
			parts:  []string{"const password = `${(() => {\n-", "-> } }`\nreturn 1; })()}PRIVATE_HTML_CLOSE`;"},
			canary: "PRIVATE_HTML_CLOSE",
		},
		"classExtendsFuncSplit": {
			parts:  []string{"const password = `${class extends function() {} {} / /[}`", "]/.source}PRIVATE_CLASS_FUNC`;"},
			canary: "PRIVATE_CLASS_FUNC",
		},
		"escapedBacktickJS": {
			parts:  []string{"const password = `prefix\\`; PRIVATE_ESC_BT; token=`[\"toString\"](); const note = `public`;"},
			canary: "PRIVATE_ESC_BT",
		},
		"forUsingSplit": {
			parts:  []string{"const password = `${(() => {for (using x of /[}`", "`]/.source) {} })()}PRIVATE_USING_SPLIT`;"},
			canary: "PRIVATE_USING_SPLIT",
		},
		"forUsingBindingSplit": {
			parts:  []string{"const password = `${(() => {let using; for (using of /[}`", "`]/.source) {} })()}PRIVATE_USING_BIND_SPLIT`;"},
			canary: "PRIVATE_USING_BIND_SPLIT",
		},
		"forAwaitUsingSplit": {
			parts:  []string{"const password = `${(async () => {for (await using x of /[}`", "`]/.source) {} })()}PRIVATE_AWAIT_USING_SPLIT`;"},
			canary: "PRIVATE_AWAIT_USING_SPLIT",
		},
		"returnNewlineBlockSplit": {
			parts:  []string{"const password = `${(() => { return\n{} /[}`", "`]/.test('x'); })()}PRIVATE_RET_ASI_SPLIT`;"},
			canary: "PRIVATE_RET_ASI_SPLIT",
		},
		"letUninitASISplit": {
			parts:  []string{"const password = `${(() => { let x\n/[}`", "`]/.test(\"x\"); return 0; })()}SYNTHETIC_ASI_SPLIT`;"},
			canary: "SYNTHETIC_ASI_SPLIT",
		},
		"quotedIndexAfterEscQuote": {
			parts:  []string{`const password = "prefix\"; SYNTHETIC_IDX_CANARY; token="[0]; /"/.test("x");`},
			canary: "SYNTHETIC_IDX_CANARY",
		},
		"awaitIdentSplit": {
			parts:  []string{"const await=1;const password=`${await/(/[}`", "]/.source.length)}PRIVATE_AWAIT_IDENT`;"},
			canary: "PRIVATE_AWAIT_IDENT",
		},
		"yieldIdentSplit": {
			parts:  []string{"const yield=1;const password=`${yield/(/[}`", "]/.source.length)}PRIVATE_YIELD_IDENT`;"},
			canary: "PRIVATE_YIELD_IDENT",
		},
		"concatGoAssign": {
			parts:  []string{`password := "" + "PRIVATE_CONCAT_CANARY"; note := "ok"`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"unfinishedTemplateASI": {
			parts:  []string{"const password = `${(() => { let x\n/[}}`]/.test(\"x\"); return 0; })()}PRIVATE_UNFINISHED_CANARY"},
			canary: "PRIVATE_UNFINISHED_CANARY",
		},
		"unfinishedTemplateRegex": {
			parts:  []string{"const password = `${/[}`]/.source}PRIVATE_UNFINISHED_REGEX"},
			canary: "PRIVATE_UNFINISHED_REGEX",
		},
		"concatSplitBeforePlus": {
			parts:  []string{`password := "first" `, `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitAfterPlus": {
			parts:  []string{`password := "first" + `, `"PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitAfterPlusNewline": {
			parts:  []string{"password := \"first\" +\n", `"PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitEmptyFirst": {
			parts:  []string{`password := "" `, `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitMulti": {
			parts:  []string{`password := "a" `, `+ "b" `, `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitBacktick": {
			parts:  []string{"password := `first` ", "+ `PRIVATE_CONCAT_BT`;"},
			canary: "PRIVATE_CONCAT_BT",
		},
		"concatSplitAfterHead": {
			parts:  []string{`password := `, `"first" `, `+ "PRIVATE_CONCAT_HEAD";`},
			canary: "PRIVATE_CONCAT_HEAD",
		},
		"concatSplitRedactedFirst": {
			parts:  []string{`password := "[REDACTED]"`, `+ "PRIVATE_CONCAT_RED";`},
			canary: "PRIVATE_CONCAT_RED",
		},
		"compactJSDeclEscSingle": {
			parts:  []string{`const password='prefix\`, `' PRIVATE_COMPACT_JS';`},
			canary: "PRIVATE_COMPACT_JS",
		},
	}
	for name, tc := range splitJSRedactions {
		raw, err := json.Marshal(tc.parts)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := JSONDocument(string(raw), SensitiveText)
		if !ok || !json.Valid([]byte(got)) || strings.Contains(got, tc.canary) {
			t.Fatalf("JSONDocument(%s) = %s, %t, leaked %q", name, got, ok, tc.canary)
		}
	}

	embeddedEscapedJSON := `{"payload":"{\"pass\\u0077ord\":\"violet-meadow-copper-kettle\"}","status":"ok"}`
	gotEmbedded, okEmbedded := JSONDocument(embeddedEscapedJSON, SensitiveText)
	wantEmbedded := `{"payload":"{\"pass\\u0077ord\":\"[REDACTED]\"}","status":"ok"}`
	if !okEmbedded || !json.Valid([]byte(gotEmbedded)) || strings.Contains(gotEmbedded, "violet-meadow-copper-kettle") || gotEmbedded != wantEmbedded {
		t.Fatalf("JSONDocument(embeddedEscapedJSON) = %s, %t, want %s", gotEmbedded, okEmbedded, wantEmbedded)
	}
	embeddedEscapedKey := `{"{\"pass\\u0077ord\":\"violet-meadow-copper-kettle\"}":"ok","other":"clean"}`
	gotEmbeddedKey, okEmbeddedKey := JSONDocument(embeddedEscapedKey, SensitiveText)
	if !okEmbeddedKey || !json.Valid([]byte(gotEmbeddedKey)) || strings.Contains(gotEmbeddedKey, "violet-meadow-copper-kettle") {
		t.Fatalf("JSONDocument(embeddedEscapedKey) = %s, %t, want redacted valid JSON", gotEmbeddedKey, okEmbeddedKey)
	}

	numericSecret := "12345678901234567890"
	nums := make([]any, 0, 1001)
	for i := range 1000 {
		nums = append(nums, i)
	}
	nums = append(nums, json.Number(numericSecret))
	rawNums, err := json.Marshal(nums)
	if err != nil {
		t.Fatal(err)
	}
	redactCalls := 0
	countingRedactor := func(s string) string {
		redactCalls++
		return strings.ReplaceAll(SensitiveText(s), numericSecret, redactedValue)
	}
	gotNums, okNums := JSONDocumentWithExactValues(string(rawNums), countingRedactor, []string{numericSecret})
	if !okNums || !json.Valid([]byte(gotNums)) || strings.Contains(gotNums, numericSecret) {
		t.Fatalf("JSONDocumentWithExactValues(manyNums) = %s, %t, want redacted valid JSON", gotNums, okNums)
	}
	if redactCalls > 2 {
		t.Fatalf("JSONDocumentWithExactValues(manyNums) invoked redactText %d times, want <= 2", redactCalls)
	}
	splitNums := `[1234567890,1234567890,99]`
	gotSplitNums, okSplitNums := JSONDocumentWithExactValues(splitNums, countingRedactor, []string{numericSecret})
	wantSplitNums := `["[REDACTED]","[REDACTED]",99]`
	if !okSplitNums || !json.Valid([]byte(gotSplitNums)) || gotSplitNums != wantSplitNums {
		t.Fatalf("JSONDocumentWithExactValues(splitNums) = %s, %t, want %s", gotSplitNums, okSplitNums, wantSplitNums)
	}
	splitMixed := `["1234567890",1234567890,"ok"]`
	gotSplitMixed, okSplitMixed := JSONDocumentWithExactValues(splitMixed, countingRedactor, []string{numericSecret})
	wantSplitMixed := `["[REDACTED]","[REDACTED]","ok"]`
	if !okSplitMixed || !json.Valid([]byte(gotSplitMixed)) || gotSplitMixed != wantSplitMixed {
		t.Fatalf("JSONDocumentWithExactValues(splitMixed) = %s, %t, want %s", gotSplitMixed, okSplitMixed, wantSplitMixed)
	}
	splitKeyNum := `{"1234567890":1234567890,"keep":1}`
	gotSplitKeyNum, okSplitKeyNum := JSONDocumentWithExactValues(splitKeyNum, countingRedactor, []string{numericSecret})
	wantSplitKeyNum := `{"[REDACTED]":"[REDACTED]","keep":1}`
	if !okSplitKeyNum || !json.Valid([]byte(gotSplitKeyNum)) || gotSplitKeyNum != wantSplitKeyNum {
		t.Fatalf("JSONDocumentWithExactValues(splitKeyNum) = %s, %t, want %s", gotSplitKeyNum, okSplitKeyNum, wantSplitKeyNum)
	}
	manyProseBackticks := `He said "` + strings.Repeat("a", 20000) + ` password is head ` + strings.Repeat("`", 20000) + `"`
	wantProseBackticks := `He said "` + strings.Repeat("a", 20000) + ` password is [REDACTED]"`
	if got := SensitiveText(manyProseBackticks); got != wantProseBackticks {
		t.Fatalf("SensitiveText(manyProseBackticks) failed to redact quoted prose with many backticks linearly")
	}
}

func TestSensitiveTextNestedJSONAndAzureKeys(t *testing.T) {
	nestedJSONCases := map[string]string{
		`{"embedded":"{\"cookieJar\":\"arbitrary-secret\"}"}`:                                         `{"embedded":"{\"cookieJar\":\"[REDACTED]\"}"}`,
		`{"embedded":"{\"cookieJar\":\"arbitrary-secret\"}","status":"ok"}`:                           `{"embedded":"{\"cookieJar\":\"[REDACTED]\"}","status":"ok"}`,
		`"{\"cookieJar\":\"arbitrary-secret\"}"`:                                                      `"{\"cookieJar\":\"[REDACTED]\"}"`,
		`{"AccountKey":"arbitrary-secret","SharedAccessKey":"sak-secret","keep":1}`:                   `{"AccountKey":"[REDACTED]","SharedAccessKey":"[REDACTED]","keep":1}`,
		`{"SharedAccessSignature":"sas-secret","azure_account_key":"ak-secret"}`:                      `{"SharedAccessSignature":"[REDACTED]","azure_account_key":"[REDACTED]"}`,
		`{"embedded":"{\"AccountKey\":\"nested-account-secret\"}"}`:                                   `{"embedded":"{\"AccountKey\":\"[REDACTED]\"}"}`,
		`{"AccountKey":"","SharedAccessKey":null}`:                                                    `{"AccountKey":"","SharedAccessKey":null}`,
		`{"password":null,"api_key":"","token":null,"secret":"opaque-secret"}`:                        `{"password":null,"api_key":"","token":null,"secret":"[REDACTED]"}`,
		`{"tokenUsage":null,"tokenStats":null,"maxTokens":null,"passphrase":"violet-meadow"}`:         `{"tokenUsage":null,"tokenStats":null,"maxTokens":null,"passphrase":"[REDACTED]"}`,
		`passphrase=violet-meadow`:                                                                    `passphrase=[REDACTED]`,
		`passphrase is correct horse battery`:                                                         `passphrase is [REDACTED]`,
		`{"Authorization: Bearer ":"violet-meadow-copper-kettle","status":"ok"}`:                      `{"Authorization: Bearer ":"[REDACTED]","status":"ok"}`,
		`{"Authorization: Bearer ":["OPAQUE_CANARY_012345"],"status":"ok"}`:                           `{"Authorization: Bearer ":"[REDACTED]","status":"ok"}`,
		`{"Authorization: Basic ":{"token":"OPAQUE_CANARY_012345"},"status":"ok"}`:                    `{"Authorization: Basic ":"[REDACTED]","status":"ok"}`,
		`{"Cookie: sessionid=":["OPAQUE_CANARY_012345"],"status":"ok"}`:                               `{"Cookie: [REDACTED]":"[REDACTED]","status":"ok"}`,
		`{"Authorization: Bear":"er violet-meadow-copper-kettle","status":"ok"}`:                      `{"Authorization: Bear":"[REDACTED]","status":"ok"}`,
		`{"Proxy-Authorization: Bas":"ic opaque-basic-secret","status":"ok"}`:                         `{"Proxy-Authorization: Bas":"[REDACTED]","status":"ok"}`,
		`{"Proxy-Authorization: Basic ":"opaque-basic-secret"}`:                                       `{"Proxy-Authorization: Basic ":"[REDACTED]"}`,
		`{"Cookie: sessionid=":"opaque-cookie-secret","Cookie: sid=example":{"severity":"critical"}}`: `{"Cookie: [REDACTED]":"[REDACTED]","Cookie: [REDACTED] (2)":{"severity":"critical"}}`,
	}
	for input, want := range nestedJSONCases {
		if got := SensitiveText(input); got != want || SensitiveText(got) != got {
			t.Fatalf("SensitiveText(%s) = %s, want %s", input, got, want)
		}
	}
	eventGot := JSONDocumentMust(t, `{"Authorization: Bearer ":"violet-meadow-copper-kettle","status":"ok"}`, func(s string) string {
		if s == "Authorization: Bearer " {
			return "Authorization: [REDACTED]"
		}
		return SensitiveText(s)
	})
	if strings.Contains(eventGot, "violet-meadow-copper-kettle") || eventGot != `{"Authorization: [REDACTED]":"[REDACTED]","status":"ok"}` {
		t.Fatalf("JSONDocument(incomplete Authorization header key) = %s, want redacted value", eventGot)
	}
	splitEscapedConcatCases := map[string][]string{
		"beforePlus":             {`const token = \"prefix\" `, `+ \"PRIVATE_ESC_CONCAT\";`},
		"afterPlus":              {`const token = \"prefix\" + `, `\"PRIVATE_ESC_CONCAT\";`},
		"splitBackslash":         {`const token = \"prefix\" + \`, `"PRIVATE_ESC_CONCAT\";`},
		"splitOpenEscaped":       {`const token = \"pre`, `fix\" + \"PRIVATE_ESC_CONCAT\";`},
		"splitRedacted":          {`const token = \"[REDACTED]\"`, `+ \"PRIVATE_ESC_CONCAT\";`},
		"splitQuoteThenPlus":     {`password := "a`, `b"`, ` + "PRIVATE_ESC_CONCAT";`},
		"splitQuotePlusSame":     {`password := "a`, `b" + `, `"PRIVATE_ESC_CONCAT";`},
		"splitHeadQuotePlus":     {`password := `, `"a`, `b"`, ` + "PRIVATE_ESC_CONCAT";`},
		"splitHeadQuoteSamePl":   {`password := `, `"a`, `b" + `, `"PRIVATE_ESC_CONCAT";`},
		"splitSingleThenPlus":    {`const password = 'a`, `b'`, ` + 'PRIVATE_ESC_CONCAT';`},
		"splitNewlineBeforePl":   {"const password = \"head\"\n", `+ "PRIVATE_ESC_CONCAT";`},
		"splitCommentAfterPl":    {`password := "" + /* ann`, `otation */ "PRIVATE_ESC_CONCAT"`},
		"splitCommentBeforePl":   {`const password = "head" /* c`, ` */ + "PRIVATE_ESC_CONCAT";`},
		"splitLineCommentPl":     {"const password = \"head\" // note\n", `+ "PRIVATE_ESC_CONCAT";`},
		"splitConstDeclEscQuote": {`c`, `onst password='prefix\'`, ` PRIVATE_ESC_CONCAT';`},
		"splitDeclEscBackslash":  {`const token`, ` = \"prefix\" + \`, `"PRIVATE_ESC_CONCAT\";`},
		"splitDeclSlashComment":  {`const token`, ` = "prefix" /`, `* note */ + "PRIVATE_ESC_CONCAT";`},
		"splitDeclCommentEnd":    {`const token`, ` = "prefix" + /* note *`, `/ "PRIVATE_ESC_CONCAT";`},
	}
	for name, parts := range splitEscapedConcatCases {
		raw, err := json.Marshal(parts)
		if err != nil {
			t.Fatal(err)
		}
		got := JSONDocumentMust(t, string(raw), SensitiveText)
		if strings.Contains(got, "PRIVATE_ESC_CONCAT") {
			t.Fatalf("JSONDocument(%s) = %s, leaked escaped concatenated credential", name, got)
		}
	}
}

func TestJSONDocumentBoundedNestedStringEncoding(t *testing.T) {
	for name, tail := range map[string]string{"emptyTail": "", "nonEmptyTail": "x"} {
		v := `{"cookieJar":"arbitrary-secret"}`
		for range maxJSONEmbedDepth - 1 {
			encoded, err := json.Marshal([]string{v, tail})
			if err != nil {
				t.Fatal(err)
			}
			v = string(encoded)
		}
		calls := 0
		got, ok := JSONDocument(v, func(s string) string {
			calls++
			return SensitiveTextPlain(s)
		})
		if !ok || !json.Valid([]byte(got)) || strings.Contains(got, "arbitrary-secret") {
			t.Fatalf("JSONDocument(nested %s) = %s, %t, want redacted valid JSON", name, got, ok)
		}
		if calls > 64 {
			t.Fatalf("JSONDocument(nested %s) invoked redactText %d times across %d nested layers, want <= 64", name, calls, maxJSONEmbedDepth-1)
		}
	}
	deep := `{"cookieJar":"deep-secret"}`
	for range maxJSONEmbedDepth + 2 {
		encoded, err := json.Marshal([]string{deep, ""})
		if err != nil {
			t.Fatal(err)
		}
		deep = string(encoded)
	}
	gotDeep := SensitiveText(deep)
	if !json.Valid([]byte(gotDeep)) || strings.Contains(gotDeep, "deep-secret") {
		t.Fatalf("SensitiveText(over-deep nested JSON) leaked or produced invalid JSON")
	}
	manyEscapedBT := "const password = `" + strings.Repeat("\\`", 20000) + "PRIVATE_TAIL`"
	if got := SensitiveText(manyEscapedBT); got != "const password = `[REDACTED]`" {
		t.Fatalf("SensitiveText(manyEscapedBT) failed to redact escaped backtick template linearly")
	}
	manyRepeatedQuoted := strings.Repeat("password is 'tiny', ", 15000)
	wantRepeatedQuoted := strings.Repeat("password is '[REDACTED]', ", 15000)
	if got := SensitiveText(manyRepeatedQuoted); got != wantRepeatedQuoted {
		t.Fatalf("SensitiveText(manyRepeatedQuoted) failed to redact repeated quoted values linearly")
	}
	manyShortBackticks := strings.Repeat("password = `tiny`; ", 15000)
	wantShortBackticks := strings.Repeat("password = `[REDACTED]`; ", 15000)
	if got := SensitiveText(manyShortBackticks); got != wantShortBackticks {
		t.Fatalf("SensitiveText(manyShortBackticks) failed to redact repeated short backtick assignments linearly")
	}
	manyWinBackticks := strings.Repeat("password=`C:\\keys\\` ", 15000)
	wantWinBackticks := strings.Repeat("password=`[REDACTED]` ", 15000)
	if got := SensitiveText(manyWinBackticks); got != wantWinBackticks {
		t.Fatalf("SensitiveText(manyWinBackticks) failed to redact repeated backtick Windows-path assignments linearly")
	}
}

func JSONDocumentMust(t *testing.T, input string, redactText func(string) string) string {
	t.Helper()
	got, ok := JSONDocument(input, redactText)
	if !ok || !json.Valid([]byte(got)) {
		t.Fatalf("JSONDocument(%s) = %s, %t, want valid JSON", input, got, ok)
	}
	return got
}
