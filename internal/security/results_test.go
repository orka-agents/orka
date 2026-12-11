package security

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestParseThreatModelResultRequiresExactEnvelopeAndBinding(t *testing.T) {
	expected := AgentResultBinding{
		RepositoryScan: "vekil",
		ScanID:         "scan_123",
		PolicyDigest:   "sha256:policy",
	}
	result := ThreatModelResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindThreatModel,
		RepositoryScan: expected.RepositoryScan,
		ScanID:         expected.ScanID,
		PolicyDigest:   expected.PolicyDigest,
		ThreatModel:    "# Threat Model\n\nTrusted boundaries.",
	}
	data := mustMarshalSecurityResult(t, result)
	got, err := ParseThreatModelResult(data, expected)
	if err != nil {
		t.Fatalf("ParseThreatModelResult() error = %v", err)
	}
	if got != result.ThreatModel {
		t.Fatalf("ParseThreatModelResult() = %q, want %q", got, result.ThreatModel)
	}

	result.ScanID = "scan_stale"
	if _, err := ParseThreatModelResult(mustMarshalSecurityResult(t, result), expected); err == nil || !strings.Contains(err.Error(), "scanId") {
		t.Fatalf("ParseThreatModelResult(stale) error = %v, want scan binding rejection", err)
	}
	if _, err := ParseThreatModelResult(append(data, []byte(` {}`)...), expected); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("ParseThreatModelResult(trailing) error = %v, want trailing JSON rejection", err)
	}
}

func TestParseThreatModelResultAcceptsOneFencedDocument(t *testing.T) {
	expected := AgentResultBinding{RepositoryScan: "vekil", ScanID: "scan_123", PolicyDigest: "sha256:policy"}
	result := ThreatModelResultEnvelope{
		SchemaVersion: AgentResultSchemaVersion, Kind: AgentResultKindThreatModel,
		RepositoryScan: expected.RepositoryScan, ScanID: expected.ScanID, PolicyDigest: expected.PolicyDigest,
		ThreatModel: "# Threat Model\n\nRun it:\n\n```sh\nmake test\n```\n\nTrusted boundaries.",
	}
	data := string(mustMarshalSecurityResult(t, result))
	for name, fenced := range map[string]string{
		"json label": "```json\n" + data + "\n```",
		"no label":   "```\n" + data + "\n```",
		"upper case": "\n```JSON \n" + data + "\n```\n",
	} {
		got, err := ParseThreatModelResult([]byte(fenced), expected)
		if err != nil || got != result.ThreatModel {
			t.Fatalf("%s: ParseThreatModelResult() = %q, %v, want the fenced document accepted", name, got, err)
		}
	}
	for name, rejected := range map[string]string{
		"prose before fence": "Here is the result:\n```json\n" + data + "\n```",
		"prose after fence":  "```json\n" + data + "\n```\nDone.",
		"other label":        "```yaml\n" + data + "\n```",
		"two documents":      "```json\n" + data + "\n" + data + "\n```",
		"unclosed fence":     "```json\n" + data,
		"empty fence":        "```json\n```",
		"prose in fence":     "```json\nResult: " + data + "\n```",
	} {
		if got, err := ParseThreatModelResult([]byte(rejected), expected); err == nil {
			t.Fatalf("%s: ParseThreatModelResult() = %q, want it rejected", name, got)
		}
	}
}

func TestParseThreatModelResultRedactsCredentials(t *testing.T) {
	expected := AgentResultBinding{RepositoryScan: "repo", ScanID: "scan_123", PolicyDigest: "sha256:policy"}
	token := "ghp_" + strings.Repeat("a", 36)
	value := strings.Repeat("b", 32)
	const prefix = "# Threat model\n\nCredential handling in `config/auth.go:12`.\n\n"
	tests := []struct {
		name, content, want string
	}{
		{name: "token", content: "Found `" + token + "`.", want: "Found `[REDACTED]`."},
		{name: "assignment", content: "```\nAPI_KEY=\"" + value + "\"\n```", want: "```\nAPI_KEY=\"[REDACTED]\"\n```"},
		{name: "inline assignment", content: "Environment assignment `API_KEY=\"" + value + "\"`.", want: "Environment assignment `API_KEY=\"[REDACTED]\"`."},
		{name: "bearer header", content: "Authorization: Bearer " + value, want: "Authorization: [REDACTED]"},
		{name: "transaction header", content: "Txn-Token: " + value, want: "Txn-Token: [REDACTED]"},
		{name: "URL credentials", content: "https://user:" + value + "@example.test/repo", want: "https://[REDACTED]@example.test/repo"},
		{name: "signed URL", content: "https://example.test/file?sig=" + value + "&page=1", want: "https://example.test/file?sig=[REDACTED]&page=1"},
		{name: "prose", content: "The token is " + value, want: "The token is [REDACTED]"},
		{name: "NUL", content: token[:2] + "\x00" + token[2:], want: "[REDACTED]"},
		{name: "escape", content: token[:2] + "\x1b" + token[2:], want: "[REDACTED]"},
		{name: "delete", content: token[:2] + "\x7f" + token[2:], want: "[REDACTED]"},
		{name: "C1 control", content: token[:2] + "\u0085" + token[2:], want: "[REDACTED]"},
		{name: "zero-width space", content: token[:2] + "\u200b" + token[2:], want: "[REDACTED]"},
		{name: "zero-width joiner", content: token[:2] + "\u200d" + token[2:], want: "[REDACTED]"},
		{name: "directional override", content: token[:2] + "\u202e" + token[2:], want: "[REDACTED]"},
		{
			name:    "ordinary markdown",
			content: "Credentials come from Kubernetes Secrets.\n\n## 認証\n\n```go\n\tloadCredentials()\n```\n\n- Rotate keys regularly.",
			want:    "Credentials come from Kubernetes Secrets.\n\n## 認証\n\n```go\n\tloadCredentials()\n```\n\n- Rotate keys regularly.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ThreatModelResultEnvelope{
				SchemaVersion: AgentResultSchemaVersion, Kind: AgentResultKindThreatModel,
				RepositoryScan: expected.RepositoryScan, ScanID: expected.ScanID, PolicyDigest: expected.PolicyDigest,
				ThreatModel: prefix + tt.content,
			}
			got, err := ParseThreatModelResult(mustMarshalSecurityResult(t, result), expected)
			if err != nil {
				t.Fatalf("ParseThreatModelResult() error = %v", err)
			}
			if got != prefix+tt.want {
				t.Fatal("threat model did not redact the credential while preserving surrounding markdown")
			}
			result.ThreatModel = got
			again, err := ParseThreatModelResult(mustMarshalSecurityResult(t, result), expected)
			if err != nil || again != got {
				t.Fatalf("sanitized threat model is not stable on reprocessing: %v", err)
			}
		})
	}
}

func TestParseThreatModelResultValidatesSanitizedContent(t *testing.T) {
	tests := []struct {
		name, content, wantError string
	}{
		{name: "empty", content: " \n\t", wantError: "threatModel is required"},
		{name: "only invisible runes", content: "\x00\u200b", wantError: "threatModel is required"},
		{name: "missing heading", content: "Trusted boundaries.", wantError: "beginning with a heading"},
		{name: "transcript", content: "# Model\n<tool_call>read</tool_call>", wantError: "tool transcript"},
		{name: "hidden transcript", content: "# Model\n<tool_\u200bcall>read</tool_\u200bcall>", wantError: "tool transcript"},
		{name: "oversized before stripping", content: "# " + strings.Repeat("a", maxThreatModelBytes-2) + "\x00", wantError: "threatModel exceeds"},
		{name: "oversized after redaction", content: "# Model\n" + strings.Repeat("pwd=x\n", maxThreatModelBytes/10), wantError: "threatModel exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ThreatModelResultEnvelope{
				SchemaVersion: AgentResultSchemaVersion, Kind: AgentResultKindThreatModel,
				ThreatModel: tt.content,
			}
			got, err := ParseThreatModelResult(mustMarshalSecurityResult(t, result), AgentResultBinding{})
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || got != "" {
				t.Fatalf("ParseThreatModelResult() error = %v, want %q and no content", err, tt.wantError)
			}
		})
	}
}

func TestParseFindingsResultRequiresExactRepositoryAndContext(t *testing.T) {
	repository := FindingsV2Repository{
		RepoURL: "https://github.com/sozercan/vekil",
		Branch:  "main",
		HeadSHA: "0123456789abcdef",
	}
	expected := FindingsResultExpectation{
		Binding: AgentResultBinding{
			RepositoryScan: "vekil",
			ScanID:         "scan_123",
			PolicyDigest:   "sha256:policy",
			ContextDigest:  "sha256:context",
		},
		SliceID:    "slice_api",
		Mode:       "initial",
		Repository: repository,
	}
	result := FindingsResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindFindings,
		RepositoryScan: expected.Binding.RepositoryScan,
		ScanID:         expected.Binding.ScanID,
		SliceID:        expected.SliceID,
		PolicyDigest:   expected.Binding.PolicyDigest,
		ContextDigest:  expected.Binding.ContextDigest,
		Findings: FindingsV2Artifact{
			SchemaVersion: SchemaVersionFindingsV2,
			Repository:    repository,
			Scan:          FindingsV2Scan{Mode: expected.Mode, SliceID: expected.SliceID, Summary: "reviewed"},
			Findings: []FindingsV2Finding{{
				Title:       "Authorization bypass",
				Category:    "authz",
				Severity:    "high",
				Confidence:  "high",
				Summary:     "A trusted boundary is bypassed.",
				Remediation: "Enforce authorization.",
				Evidence: []FindingsV2EvidenceRef{{
					Path:      "internal/api/server.go",
					StartLine: 10,
					EndLine:   12,
				}},
			}},
		},
	}
	if _, err := ParseFindingsResult(mustMarshalSecurityResult(t, result), expected); err != nil {
		t.Fatalf("ParseFindingsResult() error = %v", err)
	}

	result.ContextDigest = "sha256:stale"
	if _, err := ParseFindingsResult(mustMarshalSecurityResult(t, result), expected); err == nil || !strings.Contains(err.Error(), "contextDigest") {
		t.Fatalf("ParseFindingsResult(stale context) error = %v, want context rejection", err)
	}
	result.ContextDigest = expected.Binding.ContextDigest
	result.Findings.Repository.HeadSHA = "different"
	if _, err := ParseFindingsResult(mustMarshalSecurityResult(t, result), expected); err == nil || !strings.Contains(err.Error(), "repository identity") {
		t.Fatalf("ParseFindingsResult(repository mismatch) error = %v, want repository rejection", err)
	}
}

func TestParseValidationResultRestrictsEvidenceToAcceptedFinding(t *testing.T) {
	finding := &store.Finding{
		ID: "fnd_123",
		Evidence: []store.FindingEvidenceRef{{
			Kind:      "file",
			Path:      "internal/api/server.go",
			StartLine: 10,
			EndLine:   20,
		}},
	}
	expected := ValidationResultExpectation{
		Binding: AgentResultBinding{RepositoryScan: "vekil", ScanID: "scan_123", PolicyDigest: "sha256:policy"},
		Finding: finding,
	}
	result := ValidationResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindValidation,
		RepositoryScan: expected.Binding.RepositoryScan,
		ScanID:         expected.Binding.ScanID,
		FindingID:      finding.ID,
		PolicyDigest:   expected.Binding.PolicyDigest,
		Validation: ValidationArtifact{
			Version:   1,
			FindingID: finding.ID,
			Status:    "validated",
			Summary:   "Confirmed.",
			Evidence: ValidationArtifactEvidenceRefs{{
				Kind:      "file",
				Path:      "internal/api/server.go",
				StartLine: 12,
				EndLine:   15,
			}},
		},
	}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, result), expected); err != nil {
		t.Fatalf("ParseValidationResult() error = %v", err)
	}

	for name, ref := range map[string]store.FindingEvidenceRef{
		"out of range": {Kind: "file", Path: "internal/api/server.go", StartLine: 1, EndLine: 15},
		"artifact":     {Kind: "artifact", Name: "transcript.txt"},
	} {
		result.Validation.Evidence = ValidationArtifactEvidenceRefs{ref}
		artifact, err := ParseValidationResult(mustMarshalSecurityResult(t, result), expected)
		if err != nil {
			t.Fatalf("ParseValidationResult(%s) error = %v", name, err)
		}
		if artifact.Status != "validated" || len(artifact.Evidence) != 0 {
			t.Fatalf("ParseValidationResult(%s) = %#v, want verdict without the evidence", name, artifact)
		}
	}
}

func TestParseValidationResultKeepsStructuredReproductionAsText(t *testing.T) {
	finding := &store.Finding{ID: "fnd_1", ScanRunID: "scan_123"}
	expected := ValidationResultExpectation{
		Binding: AgentResultBinding{RepositoryScan: "vekil", ScanID: "scan_123", PolicyDigest: "sha256:policy"},
		Finding: finding,
	}
	data := []byte(`{"schemaVersion":1,"kind":"orka.security.validation.v1","repositoryScan":"vekil","scanId":"scan_123","findingId":"fnd_1","policyDigest":"sha256:policy",` +
		`"validation":{"version":1,"finding_id":"fnd_1","status":"validated","summary":"Confirmed.","reproduction":{"steps":["create","apply"]},"attack_path_analysis":["a","b"]}}`)
	artifact, err := ParseValidationResult(data, expected)
	if err != nil {
		t.Fatalf("ParseValidationResult() error = %v", err)
	}
	if artifact.Reproduction != `{"steps":["create","apply"]}` || artifact.AttackPathAnalysis != `["a","b"]` {
		t.Fatalf("structured text = %q / %q", artifact.Reproduction, artifact.AttackPathAnalysis)
	}
}

func TestParseTrustedReviewContextManifestBindsExactPrompt(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "api", "server.go"), []byte("package api\n\nfunc Serve() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	slice := store.ReviewSlice{
		ID:         "slice_api",
		Title:      "API",
		Kind:       "package",
		OwnedFiles: []store.ReviewSliceFile{{Path: "internal/api/server.go"}},
	}
	prompt, manifest, err := BuildReviewContext(root, slice, ReviewContextOptions{})
	if err != nil {
		t.Fatalf("BuildReviewContext() error = %v", err)
	}
	if manifest.Prompt != prompt {
		t.Fatal("manifest prompt does not match generated prompt")
	}
	data := mustMarshalSecurityResult(t, manifest)
	parsed, digest, err := ParseTrustedReviewContextManifest(data)
	if err != nil {
		t.Fatalf("ParseTrustedReviewContextManifest() error = %v", err)
	}
	if parsed.Prompt != prompt || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("trusted context prompt/digest = %q/%q", parsed.Prompt, digest)
	}

	manifest.PromptBytes++
	if _, _, err := ParseTrustedReviewContextManifest(mustMarshalSecurityResult(t, manifest)); err == nil || !strings.Contains(err.Error(), "promptBytes") {
		t.Fatalf("ParseTrustedReviewContextManifest(tampered) error = %v, want prompt binding rejection", err)
	}
}

func TestHarnessV2SecurityPromptsRequireTerminalJSONWithoutArtifacts(t *testing.T) {
	scan := &corev1alpha1.RepositoryScan{}
	scan.Name = "vekil"
	scan.Spec.RepoURL = "https://github.com/sozercan/vekil"
	scan.Spec.Branch = "main"
	binding := AgentResultBinding{RepositoryScan: scan.Name, ScanID: "scan_123", PolicyDigest: "sha256:policy", ContextDigest: "sha256:context"}
	manifest := ReviewContextManifest{SchemaVersion: SchemaVersionReviewContext, SliceID: "slice_api", Prompt: "bounded context\n", PromptBytes: len("bounded context\n"), ApproximateTokens: 4}
	slice := store.ReviewSlice{ID: "slice_api", Title: "API", Kind: "package"}
	finding := &store.Finding{ID: "fnd_123", Title: "Finding", Severity: "high", Confidence: "high"}

	prompts := []string{
		BuildThreatModelResultPrompt(scan, "initial", "", "", "", binding),
		BuildReviewResultPrompt(scan, "initial", "", "", "", slice, binding, manifest, FindingsV2Repository{RepoURL: scan.Spec.RepoURL, Branch: "main"}),
		BuildValidationResultPrompt(scan, finding, binding),
	}
	for i, prompt := range prompts {
		if !strings.Contains(prompt, "Return exactly one JSON object") {
			t.Fatalf("prompt[%d] missing terminal JSON contract:\n%s", i, prompt)
		}
		if strings.Contains(prompt, "REQUIRED_SECURITY_ARTIFACTS") || strings.Contains(prompt, "Write these artifacts") {
			t.Fatalf("prompt[%d] retained artifact contract:\n%s", i, prompt)
		}
	}
}

func mustMarshalSecurityResult(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return data
}

const testPatchFindingID = "fnd_1"

func TestParsePatchResultAcceptsIdentityBoundEnvelope(t *testing.T) {
	t.Parallel()
	data := []byte(`{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"Escaped the redirect parameter.","changedFiles":["./routes/index.js","routes/index.js","views/login.hbs"],"testsRun":[{"command":"npm test","exitCode":0}],"risk":"LOW"}`)
	got, err := ParsePatchResult(data, PatchResultExpectation{RepositoryScan: "kaset", FindingID: testPatchFindingID})
	if err != nil {
		t.Fatalf("ParsePatchResult() error = %v", err)
	}
	if got.SchemaVersion != SchemaVersionPatchSummary || got.FindingID != testPatchFindingID || got.Risk != "low" || len(got.TestsRun) != 1 {
		t.Fatalf("summary = %#v", got)
	}
	if len(got.ChangedFiles) != 2 || got.ChangedFiles[0] != "routes/index.js" || got.ChangedFiles[1] != "views/login.hbs" {
		t.Fatalf("changedFiles = %#v, want deduplicated normalized paths", got.ChangedFiles)
	}
}

func TestParsePatchResultNormalizesInvisibleRunes(t *testing.T) {
	t.Parallel()
	data := []byte(`{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"Escaped\u200b redirect parameter.","changedFiles":["routes/\u200bindex.js"],"testsRun":[{"command":"npm\u200b test","exitCode":0}],"risk":"low"}`)
	got, err := ParsePatchResult(data, PatchResultExpectation{RepositoryScan: "kaset", FindingID: testPatchFindingID})
	if err != nil {
		t.Fatalf("ParsePatchResult() error = %v", err)
	}
	if got.Summary != "Escaped redirect parameter." || got.ChangedFiles[0] != "routes/index.js" || got.TestsRun[0].Command != "npm test" {
		t.Fatalf("normalized summary = %#v", got)
	}
}

func TestParsePatchResultRejectsInvalidEnvelopes(t *testing.T) {
	t.Parallel()
	expected := PatchResultExpectation{RepositoryScan: "kaset", FindingID: testPatchFindingID}
	cases := map[string]string{
		"wrong kind":                          `{"schemaVersion":1,"kind":"orka.security.findings.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"risk":"low"}`,
		"wrong finding":                       `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_2","summary":"s","changedFiles":["a.go"],"risk":"low"}`,
		"wrong scan":                          `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"other","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"risk":"low"}`,
		"unknown field":                       `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"risk":"low","diff":"x"}`,
		"no changed files":                    `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":[],"risk":"low"}`,
		"failing test run":                    `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"go test ./...","exitCode":1}],"risk":"low"}`,
		"missing test exit code":              `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"go test ./..."}],"risk":"low"}`,
		"null test exit code":                 `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"go test ./...","exitCode":null}],"risk":"low"}`,
		"unsafe path":                         `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["../etc/passwd"],"risk":"low"}`,
		"bad risk":                            `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"risk":"critical"}`,
		"tool transcript":                     `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"<tool_call>rm</tool_call>","changedFiles":["a.go"],"risk":"low"}`,
		"markdown fence":                      "```json\n{\"schemaVersion\":1}\n```",
		"empty":                               ``,
		"credential summary":                  `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"Removed api_key=0123456789abcdef0123 from config","changedFiles":["a.go"],"risk":"low"}`,
		"credential summary with format rune": `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"Removed password=short\u200bcorrect-horse-battery-staple","changedFiles":["a.go"],"risk":"low"}`,
		"credential test command":             `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"AUTH_TOKEN=0123456789abcdef0123 npm test","exitCode":0}],"risk":"low"}`,
		"credential test command with format rune": `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"PASSWORD=short\u200bcorrect-horse-battery-staple npm test","exitCode":0}],"risk":"low"}`,
		"credential-shaped path":                   `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["cfg/api_key=0123456789abcdef0123.txt"],"risk":"low"}`,
		"credential-shaped path with format rune":  `{"schemaVersion":1,"kind":"orka.security.patch.v1","repositoryScan":"kaset","findingId":"fnd_1","summary":"s","changedFiles":["cfg/password=short\u200bcorrect-horse-battery-staple.txt"],"risk":"low"}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParsePatchResult([]byte(payload), expected); err == nil {
				t.Fatalf("ParsePatchResult() accepted %s", name)
			}
		})
	}
}

func TestPatchSummaryArtifactUnmarshalRejectsMissingOrNullExitCode(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"missing exitCode": `{"schemaVersion":1,"findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"go test ./..."}],"risk":"low"}`,
		"null exitCode":    `{"schemaVersion":1,"findingId":"fnd_1","summary":"s","changedFiles":["a.go"],"testsRun":[{"command":"go test ./...","exitCode":null}],"risk":"low"}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var summary PatchSummaryArtifact
			if err := json.Unmarshal([]byte(payload), &summary); err == nil {
				t.Fatalf("json.Unmarshal(PatchSummaryArtifact) accepted %s", name)
			}
		})
	}
}

func TestNormalizePatchSummaryArtifactRejectsAgentControllerVerification(t *testing.T) {
	t.Parallel()
	_, err := NormalizePatchSummaryArtifact(PatchSummaryArtifact{
		SchemaVersion: SchemaVersionPatchSummary,
		FindingID:     testPatchFindingID,
		Summary:       "Fix",
		ChangedFiles:  []string{"a.go"},
		ControllerVerification: &PatchControllerVerification{
			Status: "verified",
		},
		Risk: "low",
	})
	if err == nil {
		t.Fatal("NormalizePatchSummaryArtifact() accepted agent-supplied controllerVerification")
	}
}

func TestParsePatchResultRejectsGenericCredentialAssignments(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"AWS_SECRET_ACCESS_KEY", "DATABASE_SECRET", "SERVICE_CREDENTIALS"} {
		for _, field := range []string{"summary", "test command"} {
			t.Run(name+"/"+field, func(t *testing.T) {
				payload := map[string]any{
					"schemaVersion": 1, "kind": "orka.security.patch.v1", "repositoryScan": "kaset",
					"findingId": testPatchFindingID, "summary": "Removed the credential.", "changedFiles": []string{"config.yml"}, "risk": "low",
				}
				assignment := name + "=" + strings.Repeat("0a1b2c3d", 5)
				if field == "summary" {
					payload["summary"] = "Removed " + assignment + " from config."
				} else {
					payload["testsRun"] = []map[string]any{{"command": assignment + " npm test", "exitCode": 0}}
				}
				_, err := ParsePatchResult(mustMarshalSecurityResult(t, payload), PatchResultExpectation{RepositoryScan: "kaset", FindingID: testPatchFindingID})
				if err == nil {
					t.Fatal("patch result accepted a credential assignment")
				}
			})
		}
	}
}

func TestParseSecurityResultsRejectPromptPlaceholders(t *testing.T) {
	t.Parallel()
	binding := AgentResultBinding{
		RepositoryScan: "vekil",
		ScanID:         "scan_123",
		PolicyDigest:   "sha256:policy",
		ContextDigest:  "sha256:context",
	}
	repo := FindingsV2Repository{
		RepoURL: "https://github.com/sozercan/vekil",
		Branch:  "main",
		HeadSHA: strings.Repeat("a", 40),
	}

	threatPayload := ThreatModelResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindThreatModel,
		RepositoryScan: binding.RepositoryScan,
		ScanID:         binding.ScanID,
		PolicyDigest:   binding.PolicyDigest,
		ThreatModel:    "# Threat Model\n\n...",
	}
	if _, err := ParseThreatModelResult(mustMarshalSecurityResult(t, threatPayload), AgentResultBinding{
		RepositoryScan: binding.RepositoryScan, ScanID: binding.ScanID, PolicyDigest: binding.PolicyDigest,
	}); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("ParseThreatModelResult(placeholder) error = %v, want placeholder rejection", err)
	}

	threatPayload.ThreatModel = "# Threat Model\n\n…"
	if _, err := ParseThreatModelResult(mustMarshalSecurityResult(t, threatPayload), AgentResultBinding{
		RepositoryScan: binding.RepositoryScan, ScanID: binding.ScanID, PolicyDigest: binding.PolicyDigest,
	}); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("ParseThreatModelResult(unicode ellipsis placeholder) error = %v, want placeholder rejection", err)
	}

	findingsPayload := FindingsResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindFindings,
		RepositoryScan: binding.RepositoryScan,
		ScanID:         binding.ScanID,
		SliceID:        "slice_api",
		PolicyDigest:   binding.PolicyDigest,
		ContextDigest:  binding.ContextDigest,
		Findings: FindingsV2Artifact{
			SchemaVersion: SchemaVersionFindingsV2,
			Repository:    repo,
			Scan:          FindingsV2Scan{Mode: "initial", SliceID: "slice_api", Summary: "..."},
			Findings:      []FindingsV2Finding{},
		},
	}
	if _, err := ParseFindingsResult(mustMarshalSecurityResult(t, findingsPayload), FindingsResultExpectation{
		Binding: binding, SliceID: "slice_api", Mode: "initial", Repository: repo,
	}); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("ParseFindingsResult(placeholder summary) error = %v, want placeholder rejection", err)
	}

	validationPayload := ValidationResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindValidation,
		RepositoryScan: binding.RepositoryScan,
		ScanID:         binding.ScanID,
		FindingID:      "fnd_1",
		PolicyDigest:   binding.PolicyDigest,
		Validation: ValidationArtifact{
			Version:   1,
			FindingID: "fnd_1",
			Status:    "validated",
			Summary:   "...",
		},
	}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, validationPayload), ValidationResultExpectation{
		Binding: AgentResultBinding{
			RepositoryScan: binding.RepositoryScan, ScanID: binding.ScanID, PolicyDigest: binding.PolicyDigest,
		},
		Finding: &store.Finding{ID: "fnd_1"},
	}); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("ParseValidationResult(placeholder summary) error = %v, want placeholder rejection", err)
	}
}

func TestReviewResultIsInconclusive(t *testing.T) {
	t.Parallel()
	if !ReviewResultIsInconclusive(FindingsV2Artifact{Findings: []FindingsV2Finding{}}) {
		t.Fatal("empty zero-finding review should be inconclusive")
	}
	if !ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{Summary: "..."},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("placeholder-summary zero-finding review should be inconclusive")
	}
	if !ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{Summary: "...", ReviewedFiles: []string{"..."}},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("placeholder-only reviewedFiles should be inconclusive")
	}
	if !ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{ResolvedQuestions: []FindingsV2ResolvedQuestion{{Question: "Is auth enforced?", Resolution: ""}}},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("unanswered resolvedQuestions should be inconclusive")
	}
	if ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{ResolvedQuestions: []FindingsV2ResolvedQuestion{{Question: "Is auth enforced?", Resolution: "Yes, middleware checks token on line 42."}}},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("substantively answered resolvedQuestions should not be inconclusive")
	}
	if ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{Summary: "Checked auth middleware; no bypass found.", ReviewedFiles: []string{"internal/api/auth.go"}},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("substantive zero-finding review with reviewedFiles should not be inconclusive")
	}
	if ReviewResultIsInconclusive(FindingsV2Artifact{
		Scan:     FindingsV2Scan{Summary: "No vulnerabilities found in slice."},
		Findings: []FindingsV2Finding{},
	}) {
		t.Fatal("substantive zero-finding review with real summary should not be inconclusive")
	}
}

func TestValidateFindingsV2StructuredThreatModelFields(t *testing.T) {
	t.Parallel()
	manifest := ReviewContextManifest{
		SchemaVersion: SchemaVersionReviewContext,
		SliceID:       "slice_api",
		IncludedFiles: []ReviewContextIncludedFile{{
			Path:               "internal/api/server.go",
			Role:               "owned",
			Readable:           true,
			IncludedLineRanges: []ReviewContextLineRange{{StartLine: 1, EndLine: 50}},
		}},
	}
	base := FindingsV2Artifact{
		SchemaVersion: SchemaVersionFindingsV2,
		Repository:    FindingsV2Repository{RepoURL: "https://github.com/example/repo", Branch: "main"},
		Scan:          FindingsV2Scan{Mode: "initial", SliceID: "slice_api", Summary: "Reviewed API slice."},
		Findings: []FindingsV2Finding{{
			Title:         "Authorization bypass",
			Category:      "authz",
			Attacker:      "unauthenticated internet client",
			TrustBoundary: "public HTTP API to admin endpoint",
			BrokenControl: "missing RBAC check in handler",
			Severity:      "high",
			Confidence:    "high",
			Summary:       "Admin handler lacks authorization.",
			Remediation:   "Enforce RBAC middleware.",
			Evidence:      []FindingsV2EvidenceRef{{Path: "internal/api/server.go", StartLine: 10, EndLine: 15}},
		}},
	}
	res := ValidateFindingsV2(base, manifest, FindingValidationOptions{Namespace: "default", RepositoryScan: "repo", ScanRunID: "scan_1"})
	if len(res.Accepted) != 1 || len(res.Dropped) != 0 {
		t.Fatalf("ValidateFindingsV2(valid structured fields) = accepted:%d dropped:%d, want 1/0", len(res.Accepted), len(res.Dropped))
	}
	for _, want := range []string{"Attacker: unauthenticated internet client", "Trust boundary: public HTTP API to admin endpoint", "Broken control: missing RBAC check in handler"} {
		if !strings.Contains(res.Accepted[0].RootCause, want) {
			t.Fatalf("RootCause = %q, want %q", res.Accepted[0].RootCause, want)
		}
	}

	placeholder := base
	placeholder.Findings = []FindingsV2Finding{base.Findings[0]}
	placeholder.Findings[0].Attacker = "..."
	res = ValidateFindingsV2(placeholder, manifest, FindingValidationOptions{Namespace: "default", RepositoryScan: "repo", ScanRunID: "scan_1"})
	if len(res.Accepted) != 0 || len(res.Dropped) != 1 || !strings.Contains(res.Dropped[0].Reason, "attacker is a prompt placeholder") {
		t.Fatalf("ValidateFindingsV2(placeholder attacker) = accepted:%d dropped:%#v, want placeholder drop", len(res.Accepted), res.Dropped)
	}
}

func TestParseValidationResultAttackTraceCounterevidenceAndGitHistory(t *testing.T) {
	t.Parallel()
	expected := AgentResultBinding{
		RepositoryScan: "orka",
		ScanID:         "scan_1",
		PolicyDigest:   "sha256:policy",
	}
	finding := &store.Finding{
		ID:       "finding_1",
		FilePath: "internal/api/handler.go",
		Line:     42,
		Evidence: []store.FindingEvidenceRef{{
			Kind:      fileLocationKind,
			Path:      "internal/api/handler.go",
			StartLine: 30,
			EndLine:   60,
		}},
	}
	validEnvelope := ValidationResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindValidation,
		RepositoryScan: expected.RepositoryScan,
		ScanID:         expected.ScanID,
		FindingID:      finding.ID,
		PolicyDigest:   expected.PolicyDigest,
		Validation: ValidationArtifact{
			Version:   1,
			FindingID: finding.ID,
			Status:    validationStatusValidated,
			Summary:   "Confirmed unauthenticated handler reaches privileged store write.",
			AttackTrace: &ValidationAttackTrace{
				EntryPoint: "POST /api/v1/admin/reset",
				Hops: []ValidationTraceHop{
					{Role: "entry", Path: "internal/api/router.go", Line: 18, Symbol: "registerRoutes", Note: "route registered without auth middleware"},
					{Role: "sink", Path: "internal/api/handler.go", Line: 42, Symbol: "resetState", Note: "writes directly to store"},
				},
				Sink: "store.ResetAll",
			},
			CounterevidenceChecks: []string{
				"Checked router middleware chain in internal/api/router.go:10-25; route is outside auth group.",
			},
			GitHistoryCheck: &ValidationGitHistoryCheck{
				Verdict:   GitHistoryVerdictPresent,
				CommitSHA: "0123456789abcdef0123456789abcdef01234567",
				Summary:   "No recent commit added auth middleware to /api/v1/admin/reset.",
			},
		},
	}

	expectation := ValidationResultExpectation{
		Binding: expected,
		Finding: finding,
	}

	got, err := ParseValidationResult(mustMarshalSecurityResult(t, validEnvelope), expectation)
	if err != nil {
		t.Fatalf("ParseValidationResult(valid) error = %v", err)
	}
	if got.AttackTrace == nil || len(got.AttackTrace.Hops) != 2 || got.AttackTrace.Sink != "store.ResetAll" {
		t.Fatalf("AttackTrace = %#v, want populated 2-hop trace", got.AttackTrace)
	}
	if len(got.CounterevidenceChecks) != 1 {
		t.Fatalf("CounterevidenceChecks = %#v, want 1 entry", got.CounterevidenceChecks)
	}
	if got.GitHistoryCheck == nil || got.GitHistoryCheck.Verdict != GitHistoryVerdictPresent {
		t.Fatalf("GitHistoryCheck = %#v, want verdict=present", got.GitHistoryCheck)
	}

	badPath := validEnvelope
	badPath.Validation.AttackTrace = &ValidationAttackTrace{
		EntryPoint: "POST /api/v1/admin/reset",
		Hops:       []ValidationTraceHop{{Path: "../etc/passwd", Line: 1}},
		Sink:       "store.ResetAll",
	}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, badPath), expectation); err == nil || !strings.Contains(err.Error(), "safe repo-relative path") {
		t.Fatalf("ParseValidationResult(bad hop path) error = %v, want safe path error", err)
	}

	contradictory := validEnvelope
	contradictory.Validation.GitHistoryCheck = &ValidationGitHistoryCheck{
		Verdict: GitHistoryVerdictAlreadyFixed,
		Summary: "Fixed in recent commit.",
	}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, contradictory), expectation); err == nil || !strings.Contains(err.Error(), "cannot be combined with status=validated") {
		t.Fatalf("ParseValidationResult(already_fixed+validated) error = %v, want contradiction error", err)
	}

	alreadyFixedFailed := contradictory
	alreadyFixedFailed.Validation.Status = validationStatusFailed
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, alreadyFixedFailed), expectation); err != nil {
		t.Fatalf("ParseValidationResult(already_fixed+failed) error = %v, want nil", err)
	}

	badVerdict := validEnvelope
	badVerdict.Validation.GitHistoryCheck = &ValidationGitHistoryCheck{Verdict: "bogus"}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, badVerdict), expectation); err == nil || !strings.Contains(err.Error(), "unsupported validation.git_history_check.verdict") {
		t.Fatalf("ParseValidationResult(bad verdict) error = %v, want unsupported verdict error", err)
	}

	nulPath := validEnvelope
	nulPath.Validation.AttackTrace = &ValidationAttackTrace{
		EntryPoint: "POST /api/v1/admin/reset",
		Hops:       []ValidationTraceHop{{Path: "internal/\x00handler.go", Line: 1}},
		Sink:       "store.ResetAll",
	}
	if _, err := ParseValidationResult(mustMarshalSecurityResult(t, nulPath), expectation); err == nil || !strings.Contains(err.Error(), "is not valid text") {
		t.Fatalf("ParseValidationResult(nul hop path) error = %v, want invalid text error", err)
	}

	for _, malformed := range []string{`{"guard":"none"}`, `42`, `[{"guard":"none"}]`, `[null]`, `["checked guard", null]`} {
		rawBad := strings.Replace(
			string(mustMarshalSecurityResult(t, validEnvelope)),
			`"counterevidence_checked":["Checked router middleware chain in internal/api/router.go:10-25; route is outside auth group."]`,
			`"counterevidence_checked":`+malformed,
			1,
		)
		if _, err := ParseValidationResult([]byte(rawBad), expectation); err == nil || !strings.Contains(err.Error(), "validation.counterevidence_checked must be a list of strings") {
			t.Fatalf("ParseValidationResult(malformed counterevidence_checked=%s) error = %v, want list-of-strings error", malformed, err)
		}
	}
}

func TestParseValidationResultStructuredAttackTraceEndpointsAndCounterevidence(t *testing.T) {
	t.Parallel()
	expected := AgentResultBinding{
		RepositoryScan: "orka",
		ScanID:         "scan_1",
		PolicyDigest:   "sha256:policy",
	}
	finding := &store.Finding{
		ID:       "finding_1",
		FilePath: "internal/api/handler.go",
		Line:     42,
		Evidence: []store.FindingEvidenceRef{{
			Kind:      fileLocationKind,
			Path:      "internal/api/handler.go",
			StartLine: 30,
			EndLine:   60,
		}},
	}
	validEnvelope := ValidationResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindValidation,
		RepositoryScan: expected.RepositoryScan,
		ScanID:         expected.ScanID,
		FindingID:      finding.ID,
		PolicyDigest:   expected.PolicyDigest,
		Validation: ValidationArtifact{
			Version:   1,
			FindingID: finding.ID,
			Status:    validationStatusValidated,
			Summary:   "Confirmed unauthenticated handler reaches privileged store write.",
			AttackTrace: &ValidationAttackTrace{
				EntryPoint: "POST /api/v1/admin/reset",
				Hops: []ValidationTraceHop{
					{Role: "entry", Path: "internal/api/router.go", Line: 18, Symbol: "registerRoutes", Note: "route registered without auth middleware"},
					{Role: "sink", Path: "internal/api/handler.go", Line: 42, Symbol: "resetState", Note: "writes directly to store"},
				},
				Sink: "store.ResetAll",
			},
			CounterevidenceChecks: []string{
				"Checked router middleware chain in internal/api/router.go:10-25; route is outside auth group.",
			},
		},
	}
	expectation := ValidationResultExpectation{
		Binding: expected,
		Finding: finding,
	}
	baseJSON := string(mustMarshalSecurityResult(t, validEnvelope))

	structuredTraceJSON := strings.Replace(
		baseJSON,
		`"entry_point":"POST /api/v1/admin/reset"`,
		`"entry_point":{"path":"internal/api/router.go","line":18,"symbol":"registerRoutes","note":"unauthenticated admin endpoint"}`,
		1,
	)
	structuredTraceJSON = strings.Replace(
		structuredTraceJSON,
		`"sink":"store.ResetAll"`,
		`"sink":{"path":"internal/api/handler.go","line":42,"symbol":"resetState","note":"writes directly to store"}`,
		1,
	)
	structuredTraceJSON = strings.Replace(
		structuredTraceJSON,
		`"counterevidence_checked":["Checked router middleware chain in internal/api/router.go:10-25; route is outside auth group."]`,
		`"counterevidence_checked":[{"path":"internal/api/router.go","line":10,"symbol":"middleware","note":"route is outside auth group"}]`,
		1,
	)
	structuredGot, err := ParseValidationResult([]byte(structuredTraceJSON), expectation)
	if err != nil {
		t.Fatalf("ParseValidationResult(structured trace endpoints & counterevidence) error = %v", err)
	}
	if structuredGot.AttackTrace == nil ||
		!strings.Contains(structuredGot.AttackTrace.EntryPoint, "internal/api/router.go:18") ||
		!strings.Contains(structuredGot.AttackTrace.Sink, "internal/api/handler.go:42") {
		t.Fatalf("structured AttackTrace = %#v, want formatted entry_point and sink", structuredGot.AttackTrace)
	}
	if len(structuredGot.CounterevidenceChecks) != 1 || !strings.Contains(structuredGot.CounterevidenceChecks[0], "internal/api/router.go:10") {
		t.Fatalf("structured CounterevidenceChecks = %#v, want formatted trace hop string", structuredGot.CounterevidenceChecks)
	}

	zeroLineEndpointJSON := strings.Replace(
		baseJSON,
		`"entry_point":"POST /api/v1/admin/reset"`,
		`"entry_point":{"path":"internal/api/router.go","line":0,"symbol":"registerRoutes"}`,
		1,
	)
	if _, err := ParseValidationResult([]byte(zeroLineEndpointJSON), expectation); err != nil {
		t.Fatalf("ParseValidationResult(zero line endpoint) error = %v, want nil", err)
	}

	invalidCases := []struct {
		name    string
		old     string
		replace string
		wantErr string
	}{
		{
			name:    "bad endpoint object",
			old:     `"entry_point":"POST /api/v1/admin/reset"`,
			replace: `"entry_point":{"unexpected":"value"}`,
			wantErr: "validation.attack_trace.entry_point",
		},
		{
			name:    "negative line endpoint",
			old:     `"entry_point":"POST /api/v1/admin/reset"`,
			replace: `"entry_point":{"path":"internal/api/router.go","line":-1}`,
			wantErr: "validation.attack_trace.entry_point.line must be non-negative",
		},
		{
			name:    "unsafe sink path",
			old:     `"sink":"store.ResetAll"`,
			replace: `"sink":{"path":"../secrets.go","line":5}`,
			wantErr: "validation.attack_trace.sink.path must be a safe repo-relative path",
		},
		{
			name:    "negative line counterevidence",
			old:     `"counterevidence_checked":["Checked router middleware chain in internal/api/router.go:10-25; route is outside auth group."]`,
			replace: `"counterevidence_checked":[{"path":"internal/api/router.go","line":-1,"note":"invalid line"}]`,
			wantErr: "validation.counterevidence_checked.line must be non-negative",
		},
	}
	for _, tc := range invalidCases {
		raw := strings.Replace(baseJSON, tc.old, tc.replace, 1)
		if _, err := ParseValidationResult([]byte(raw), expectation); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("ParseValidationResult(%s) error = %v, want %q", tc.name, err, tc.wantErr)
		}
	}

	refutedJSON := strings.Replace(baseJSON, `"status":"validated"`, `"status":"refuted"`, 1)
	refutedJSON = strings.Replace(refutedJSON, `"line":18`, `"line":"18"`, 1)
	refutedJSON = strings.Replace(refutedJSON, `"line":42`, `"line":"42-48"`, 1)
	refutedGot, err := ParseValidationResult([]byte(refutedJSON), expectation)
	if err != nil {
		t.Fatalf("ParseValidationResult(refuted + stringified hop lines) error = %v", err)
	}
	if refutedGot.Status != "failed" {
		t.Fatalf("refutedGot.Status = %q, want failed", refutedGot.Status)
	}
	if refutedGot.AttackTrace == nil || len(refutedGot.AttackTrace.Hops) != 2 ||
		refutedGot.AttackTrace.Hops[0].Line != 18 || refutedGot.AttackTrace.Hops[1].Line != 42 {
		t.Fatalf("refutedGot.AttackTrace = %#v, want parsed lines 18 and 42", refutedGot.AttackTrace)
	}
	longPoC := &ValidationPoC{
		Harness:        PoCHarnessShell,
		Command:        "sh -c '" + strings.Repeat("a", 5000) + "'",
		ControlCommand: "sh -c 'true'",
	}
	if err := ValidateValidationPoC(longPoC); err != nil {
		t.Fatalf("ValidateValidationPoC(5000-byte command) error = %v, want nil under %d-byte limit", err, maxPoCCommandBytes)
	}
	tooLongPoC := &ValidationPoC{
		Harness:        PoCHarnessShell,
		Command:        "sh -c '" + strings.Repeat("a", maxPoCCommandBytes+1) + "'",
		ControlCommand: "sh -c 'true'",
	}
	if err := ValidateValidationPoC(tooLongPoC); err == nil {
		t.Fatalf("ValidateValidationPoC(>%d bytes) error = nil, want size limit error", maxPoCCommandBytes)
	}
}
