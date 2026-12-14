package security

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/store"
)

func TestBuildVariantInvestigation(t *testing.T) {
	finding := &store.Finding{
		ID:        "fnd_abc123",
		Title:     "Missing namespace authorization check",
		Category:  "authz-bypass",
		RootCause: "Handler reads namespace from query without RBAC verification",
		FilePath:  "internal/api/security_handlers.go",
		Line:      120,
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "internal/api/security_handlers.go", StartLine: 118, EndLine: 130},
			{Kind: "file", Path: "internal/api/external_authorization.go", StartLine: 180, EndLine: 200},
		},
	}

	inv, ok := BuildVariantInvestigation(finding)
	if !ok {
		t.Fatal("expected BuildVariantInvestigation to succeed")
	}
	if !strings.HasPrefix(inv.Title, "Variant hunt:") {
		t.Fatalf("unexpected variant title: %q", inv.Title)
	}
	if !strings.Contains(inv.Question, "authz-bypass") || !strings.Contains(inv.Question, "internal/api/security_handlers.go:120") {
		t.Fatalf("variant question missing key context: %q", inv.Question)
	}
	if len(inv.Paths) != 2 {
		t.Fatalf("variant paths = %#v, want 2 deduplicated repo-relative paths", inv.Paths)
	}

	secretFinding := &store.Finding{
		ID:        "fnd_secret",
		Title:     "Leaked token",
		RootCause: "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abc123def456",
		FilePath:  "internal/api/auth.go",
	}
	if _, ok := BuildVariantInvestigation(secretFinding); ok {
		t.Fatal("expected BuildVariantInvestigation to reject credential-shaped text")
	}

	multilineSecretFinding := &store.Finding{
		ID:        "fnd_multiline_secret",
		Title:     "Config exposure",
		RootCause: "prose header\napiKey: |\n  super-secret-multiline-key-value-1234567890",
		FilePath:  "internal/api/config.go",
	}
	if _, ok := BuildVariantInvestigation(multilineSecretFinding); ok {
		t.Fatal("expected BuildVariantInvestigation to reject multiline YAML secret block before singleLine folding")
	}

	longFinding := &store.Finding{
		ID:        "fnd_long",
		Title:     strings.Repeat("A", 3000),
		Category:  strings.Repeat("B", 3000),
		RootCause: "UNIQUE_ROOT_CAUSE_MISSING_AUTHZ_CHECK",
		FilePath:  "internal/api/handler.go",
		Line:      42,
	}
	longInv, ok := BuildVariantInvestigation(longFinding)
	if !ok {
		t.Fatal("expected BuildVariantInvestigation to succeed for long title/category")
	}
	if !strings.Contains(longInv.Question, "UNIQUE_ROOT_CAUSE_MISSING_AUTHZ_CHECK") {
		t.Fatalf("expected root cause pattern to survive long title/category, got: %q", longInv.Question)
	}
	if !strings.Contains(longInv.Question, "internal/api/handler.go:42") {
		t.Fatalf("expected original instance location to survive long title/category, got: %q", longInv.Question)
	}
}

func TestDistillFindingRule(t *testing.T) {
	finding := &store.Finding{
		ID:        "fnd_xyz789",
		Title:     "Archive path traversal",
		Category:  "path-traversal",
		Severity:  "high",
		RootCause: "Untrusted tar entry path joined without containment check",
		FilePath:  "scripts/entry.py",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "scripts/entry.py", StartLine: 10, EndLine: 20, Role: "source", Symbol: "parse_input"},
			{Kind: "file", Path: "internal/archive/extract.go", StartLine: 42, EndLine: 50, Role: "sink", Symbol: "filepath.Join"},
		},
	}

	rule, err := DistillFindingRule(finding)
	if err != nil {
		t.Fatalf("DistillFindingRule() error = %v", err)
	}
	if rule.SinkSymbol != "filepath.Join" || !rule.CandidateOnly {
		t.Fatalf("SinkSymbol=%q CandidateOnly=%v, want filepath.Join + candidateOnly=true", rule.SinkSymbol, rule.CandidateOnly)
	}
	if !strings.Contains(rule.SemgrepYAML, "languages: [go]") || !strings.Contains(rule.SemgrepYAML, "candidatePattern: true") || !strings.Contains(rule.SemgrepYAML, "filepath.Join(...)") {
		t.Fatalf("unexpected Semgrep YAML:\n%s", rule.SemgrepYAML)
	}
	if !strings.Contains(rule.ScanPolicyHint, "Archive path traversal") {
		t.Fatalf("unexpected ScanPolicyHint: %q", rule.ScanPolicyHint)
	}

	sourceOnlyFinding := &store.Finding{
		ID:        "fnd_sourceonly",
		Title:     "Missing authz check",
		Category:  "authz",
		Severity:  "medium",
		RootCause: "Handler does not verify tenant ownership",
		FilePath:  "internal/api/handler.go",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "internal/api/handler.go", StartLine: 10, EndLine: 20, Role: "source", Symbol: "handleRequest"},
		},
	}
	sourceOnlyRule, err := DistillFindingRule(sourceOnlyFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(sourceOnly) error = %v", err)
	}
	if sourceOnlyRule.SemgrepYAML != "" || sourceOnlyRule.CandidateOnly {
		t.Fatalf("expected empty SemgrepYAML when only non-sink symbols exist, got:\n%s", sourceOnlyRule.SemgrepYAML)
	}
	if !strings.Contains(sourceOnlyRule.ScanPolicyHint, "Missing authz check") {
		t.Fatalf("unexpected ScanPolicyHint for source-only finding: %q", sourceOnlyRule.ScanPolicyHint)
	}

	secretCatFinding := &store.Finding{
		ID:       "fnd_secretcat",
		Title:    "Auth bypass",
		Category: "ghp_1234567890abcdefghijklmnopqrstuvwxyz",
		Severity: "high",
	}
	if _, err := DistillFindingRule(secretCatFinding); err == nil {
		t.Fatal("expected DistillFindingRule to reject credential-shaped category")
	}

	utf8Finding := &store.Finding{
		ID:        "fnd_utf8",
		Title:     strings.Repeat("界", 60),
		Category:  strings.Repeat("類", 60),
		Severity:  "high",
		RootCause: strings.Repeat("因", 60),
	}
	utf8Rule, err := DistillFindingRule(utf8Finding)
	if err != nil {
		t.Fatalf("DistillFindingRule(utf8) error = %v", err)
	}
	if !utf8.ValidString(utf8Rule.ScanPolicyHint) || !utf8.ValidString(utf8Rule.Category) {
		t.Fatalf("expected valid UTF-8 in distilled rule, got %#v", utf8Rule)
	}

	quotedLongFinding := &store.Finding{
		ID:        "fnd_quoted_long",
		Title:     strings.Repeat(`\"`, 80),
		Category:  strings.Repeat("category-", 20),
		Severity:  "high",
		RootCause: "UNIQUE_DISTILLED_ROOT_CAUSE_PATTERN",
	}
	quotedLongRule, err := DistillFindingRule(quotedLongFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(quotedLong) error = %v", err)
	}
	if !strings.Contains(quotedLongRule.ScanPolicyHint, "UNIQUE_DISTILLED_ROOT_CAUSE_PATTERN") {
		t.Fatalf("expected root-cause pattern to survive long quoted title and category in ScanPolicyHint, got %q", quotedLongRule.ScanPolicyHint)
	}

	identFinding := &store.Finding{
		ID:        "fnd_ident",
		Title:     "Missing authorizeKubernetesTaskCreate before creating a child Task",
		Category:  "authorization-bypass",
		Severity:  "high",
		RootCause: "Handler skips authorizeKubernetesTaskCreate when creating child Task",
		FilePath:  "internal/api/tasks.go",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "internal/api/tasks.go", StartLine: 50, EndLine: 60, Role: "sink", Symbol: "client.Create"},
		},
	}
	identRule, err := DistillFindingRule(identFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(ident) error = %v", err)
	}
	if !strings.Contains(identRule.ScanPolicyHint, "authorizeKubernetesTaskCreate") || !strings.Contains(identRule.SemgrepYAML, "authorizeKubernetesTaskCreate") {
		t.Fatalf("expected long code identifier to be preserved without redaction, got hint=%q yaml=%s", identRule.ScanPolicyHint, identRule.SemgrepYAML)
	}

	assertLanguageSpecificSinkDistillation(t)
	assertJSSinkSymbolDistillation(t)
}

func assertLanguageSpecificSinkDistillation(t *testing.T) {
	t.Helper()
	shellFinding := &store.Finding{
		ID:        "fnd_shell_eval",
		Title:     "Shell command injection",
		Category:  "command-injection",
		Severity:  "high",
		RootCause: "Untrusted input passed to shell eval",
		FilePath:  "scripts/deploy.sh",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "scripts/deploy.sh", StartLine: 12, EndLine: 14, Role: "sink", Symbol: "eval"},
		},
	}
	shellRule, err := DistillFindingRule(shellFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(shell) error = %v", err)
	}
	if shellRule.SemgrepYAML != "" || shellRule.CandidateOnly {
		t.Fatalf("expected shell sink to omit broken generic eval(...) Semgrep YAML while keeping policy hint, got %#v", shellRule)
	}
	if !strings.Contains(shellRule.ScanPolicyHint, "Untrusted input passed to shell eval") {
		t.Fatalf("expected shell policy hint to be retained, got %q", shellRule.ScanPolicyHint)
	}

	for _, ext := range []string{".mjs", ".cjs"} {
		jsFinding := &store.Finding{
			ID:        "fnd_js_" + ext[1:],
			Title:     "Unsafe dynamic execution",
			Category:  "code-injection",
			Severity:  "high",
			RootCause: "Untrusted expression evaluated",
			FilePath:  "web/worker" + ext,
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: "web/worker" + ext, StartLine: 5, EndLine: 8, Role: "sink", Symbol: "vm.runInNewContext"},
			},
		}
		jsRule, err := DistillFindingRule(jsFinding)
		if err != nil {
			t.Fatalf("DistillFindingRule(%s) error = %v", ext, err)
		}
		if !strings.Contains(jsRule.SemgrepYAML, "languages: [javascript]") {
			t.Fatalf("expected %s sink to use javascript Semgrep language, got:\n%s", ext, jsRule.SemgrepYAML)
		}
	}

	mixedSinkFinding := &store.Finding{
		ID:        "fnd_mixed_sink",
		Title:     "Command execution",
		Category:  "command-injection",
		Severity:  "high",
		RootCause: "Untrusted command passed to shell and Python subprocess",
		FilePath:  "scripts/a.sh",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "scripts/a.sh", StartLine: 5, EndLine: 7, Role: "sink", Symbol: "eval"},
			{Kind: "file", Path: "scripts/b.py", StartLine: 10, EndLine: 12, Role: "sink", Symbol: "subprocess.run"},
		},
	}
	mixedSinkRule, err := DistillFindingRule(mixedSinkFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(mixedSink) error = %v", err)
	}
	if mixedSinkRule.SinkSymbol != "subprocess.run" || !strings.Contains(mixedSinkRule.SemgrepYAML, "languages: [python]") {
		t.Fatalf("expected supported Python sink to be preferred over unsupported shell sink, got %#v", mixedSinkRule)
	}

	for _, sym := range []string{"std::fs::write", "std::process::Command::new", "std::os::unix::net::UnixStream::connect"} {
		rustFinding := &store.Finding{
			ID:        "fnd_rust_" + sanitizeName(sym),
			Title:     "Rust unsafe sink",
			Category:  "command-injection",
			Severity:  "high",
			RootCause: "Untrusted argument passed to Rust sink",
			FilePath:  "src/main.rs",
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: "src/main.rs", StartLine: 10, EndLine: 15, Role: "sink", Symbol: sym},
			},
		}
		rustRule, err := DistillFindingRule(rustFinding)
		if err != nil {
			t.Fatalf("DistillFindingRule(%s) error = %v", sym, err)
		}
		if rustRule.SinkSymbol != sym || !strings.Contains(rustRule.SemgrepYAML, "languages: [rust]") || !strings.Contains(rustRule.SemgrepYAML, sym+"(...)") {
			t.Fatalf("expected qualified Rust sink %q to emit rust Semgrep rule, got %#v", sym, rustRule)
		}
	}

	javaFinding := &store.Finding{
		ID:        "fnd_java_deep",
		Title:     "Arbitrary file write",
		Category:  "path-traversal",
		Severity:  "high",
		RootCause: "Untrusted path passed to Files.write",
		FilePath:  "src/Main.java",
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "src/Main.java", StartLine: 20, EndLine: 24, Role: "sink", Symbol: "java.nio.file.Files.write"},
		},
	}
	javaRule, err := DistillFindingRule(javaFinding)
	if err != nil {
		t.Fatalf("DistillFindingRule(java) error = %v", err)
	}
	if javaRule.SinkSymbol != "java.nio.file.Files.write" || !strings.Contains(javaRule.SemgrepYAML, "languages: [java]") || !strings.Contains(javaRule.SemgrepYAML, "java.nio.file.Files.write(...)") {
		t.Fatalf("expected deeply qualified Java sink to emit java Semgrep rule, got %#v", javaRule)
	}
}

func assertJSSinkSymbolDistillation(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		path string
		lang string
		sym  string
	}{
		{path: "web/app.js", lang: "javascript", sym: "$.globalEval"},
		{path: "web/view.ts", lang: "typescript", sym: "$element.html"},
	} {
		finding := &store.Finding{
			ID:        "fnd_js_dollar_" + tc.lang,
			Title:     "DOM XSS via dollar sink",
			Category:  "xss",
			Severity:  "high",
			RootCause: "Untrusted HTML passed to " + tc.sym,
			FilePath:  tc.path,
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: tc.path, StartLine: 10, EndLine: 12, Role: "sink", Symbol: tc.sym},
			},
		}
		rule, err := DistillFindingRule(finding)
		if err != nil {
			t.Fatalf("DistillFindingRule(%s) error = %v", tc.sym, err)
		}
		if rule.SinkSymbol != tc.sym || !strings.Contains(rule.SemgrepYAML, "languages: ["+tc.lang+"]") || !strings.Contains(rule.SemgrepYAML, tc.sym+"(...)") {
			t.Fatalf("expected JS/TS dollar sink %q to emit %s Semgrep rule, got %#v", tc.sym, tc.lang, rule)
		}
	}

	for _, meta := range []string{"$X.eval", "$FOO_BAR.html", "window.$SINK"} {
		finding := &store.Finding{
			ID:        "fnd_js_meta",
			Title:     "Metavar sink rejection",
			Category:  "xss",
			Severity:  "high",
			RootCause: "Metavariable should not be emitted as a literal sink",
			FilePath:  "web/app.js",
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: "web/app.js", StartLine: 10, EndLine: 12, Role: "sink", Symbol: meta},
			},
		}
		rule, err := DistillFindingRule(finding)
		if err != nil {
			t.Fatalf("DistillFindingRule(%s) error = %v", meta, err)
		}
		if rule.SinkSymbol != "" || rule.SemgrepYAML != "" {
			t.Fatalf("expected Semgrep metavariable-shaped symbol %q to be rejected, got %#v", meta, rule)
		}
	}
}
