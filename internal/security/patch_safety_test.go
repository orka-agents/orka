package security

import (
	"strings"
	"testing"
)

func TestCheckSecurityPatchDiffSafety(t *testing.T) {
	t.Parallel()

	cleanDiff := `diff --git a/internal/api/handler.go b/internal/api/handler.go
--- a/internal/api/handler.go
+++ b/internal/api/handler.go
@@ -10,1 +10,3 @@
+if !authorized(ctx) {
+	return errForbidden
+}
`
	if got := CheckSecurityPatchDiffSafety(cleanDiff); len(got) != 0 {
		t.Fatalf("CheckSecurityPatchDiffSafety(clean) = %#v, want 0 violations", got)
	}

	unsafeShellDiff := `diff --git a/internal/api/handler.go b/internal/api/handler.go
--- a/internal/api/handler.go
+++ b/internal/api/handler.go
@@ -10,1 +10,2 @@
+cmd := exec.Command("sh", "-c", userInput)
`
	got := CheckSecurityPatchDiffSafety(unsafeShellDiff)
	if len(got) != 1 || got[0].Rule != "shell-exec-wrapper" || got[0].Path != "internal/api/handler.go" {
		t.Fatalf("CheckSecurityPatchDiffSafety(shell) = %#v, want shell-exec-wrapper", got)
	}
	if msg := FormatPatchSafetyFailure(got); !strings.Contains(msg, "internal/api/handler.go") || !strings.Contains(msg, "shell-exec-wrapper") {
		t.Fatalf("FormatPatchSafetyFailure() = %q", msg)
	}

	secretReadDiff := `diff --git a/pkg/loader.py b/pkg/loader.py
--- a/pkg/loader.py
+++ b/pkg/loader.py
@@ -1,1 +1,2 @@
+data = open("/var/run/secrets/kubernetes.io/serviceaccount/token").read()
`
	got = CheckSecurityPatchDiffSafety(secretReadDiff)
	if len(got) != 1 || got[0].Rule != "sensitive-host-path" {
		t.Fatalf("CheckSecurityPatchDiffSafety(secret path) = %#v, want sensitive-host-path", got)
	}

	testFileDiff := `diff --git a/internal/api/handler_test.go b/internal/api/handler_test.go
--- a/internal/api/handler_test.go
+++ b/internal/api/handler_test.go
@@ -1,1 +1,2 @@
+cmd := exec.Command("sh", "-c", "echo test")
`
	if got := CheckSecurityPatchDiffSafety(testFileDiff); len(got) != 0 {
		t.Fatalf("CheckSecurityPatchDiffSafety(test file) = %#v, want 0 violations", got)
	}

	nonTestGoPrefixDiff := `diff --git a/internal/api/test_helpers.go b/internal/api/test_helpers.go
--- a/internal/api/test_helpers.go
+++ b/internal/api/test_helpers.go
@@ -1,1 +1,2 @@
+cmd := exec.Command("sh", "-c", userInput)
`
	if got := CheckSecurityPatchDiffSafety(nonTestGoPrefixDiff); len(got) != 1 || got[0].Rule != "shell-exec-wrapper" {
		t.Fatalf("CheckSecurityPatchDiffSafety(test_helpers.go) = %#v, want shell-exec-wrapper violation", got)
	}

	removedLineDiff := `diff --git a/internal/api/handler.go b/internal/api/handler.go
--- a/internal/api/handler.go
+++ b/internal/api/handler.go
@@ -10,2 +10,1 @@
-cmd := exec.Command("sh", "-c", userInput)
+cmd := exec.Command("git", "status")
`
	if got := CheckSecurityPatchDiffSafety(removedLineDiff); len(got) != 0 {
		t.Fatalf("CheckSecurityPatchDiffSafety(removed unsafe line) = %#v, want 0 violations", got)
	}
}

func TestParsePatchResultReattackChecks(t *testing.T) {
	t.Parallel()
	expected := PatchResultExpectation{RepositoryScan: "orka", FindingID: "fnd_1"}
	valid := PatchResultEnvelope{
		SchemaVersion:  AgentResultSchemaVersion,
		Kind:           AgentResultKindPatch,
		RepositoryScan: expected.RepositoryScan,
		FindingID:      expected.FindingID,
		Summary:        "Enforced canonical path containment before opening workspace files.",
		ChangedFiles:   []string{"internal/api/files.go"},
		Risk:           "low",
		ReattackChecks: []PatchReattackCheck{
			{Variant: "dotdot traversal ../secret", Outcome: "blocked", Note: "rejected by SafeRepoPath"},
			{Variant: "encoded traversal %2e%2e/secret", Outcome: "blocked", Note: "decoded before containment check"},
			{Variant: "symlink escape", Outcome: "blocked", Note: "EvalSymlinks stays within root"},
			{Variant: "normal file internal/api/files.go", Outcome: "control_passed", Note: "benign read succeeds"},
		},
	}
	got, err := ParsePatchResult(mustMarshalSecurityResult(t, valid), expected)
	if err != nil {
		t.Fatalf("ParsePatchResult(valid reattack) error = %v", err)
	}
	if len(got.ReattackChecks) != 4 {
		t.Fatalf("ReattackChecks len = %d, want 4", len(got.ReattackChecks))
	}

	bypassed := valid
	bypassed.ReattackChecks = []PatchReattackCheck{
		{Variant: "double-encoded traversal", Outcome: "bypassed", Note: "still escaped"},
	}
	if _, err := ParsePatchResult(mustMarshalSecurityResult(t, bypassed), expected); err == nil || !strings.Contains(err.Error(), "outcome=bypassed") {
		t.Fatalf("ParsePatchResult(bypassed) error = %v, want bypassed rejection", err)
	}

	badOutcome := valid
	badOutcome.ReattackChecks = []PatchReattackCheck{
		{Variant: "variant", Outcome: "unknown"},
	}
	if _, err := ParsePatchResult(mustMarshalSecurityResult(t, badOutcome), expected); err == nil || !strings.Contains(err.Error(), "must be blocked or control_passed") {
		t.Fatalf("ParsePatchResult(bad outcome) error = %v, want outcome error", err)
	}
}
