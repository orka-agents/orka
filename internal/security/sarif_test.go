package security

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

func TestBuildSARIFLogAndGate(t *testing.T) {
	findings := []store.Finding{
		{
			ID:               "fnd_1",
			Fingerprint:      "fp_1",
			Title:            "Path traversal in archive extract",
			Category:         "path-traversal",
			Summary:          "Archive entry escapes target dir",
			Severity:         "high",
			Confidence:       "high",
			State:            "open",
			ValidationStatus: "validated",
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: "src/a#b/my handler%20.go", StartLine: 1, EndLine: 2, Role: "entrypoint"},
				{Kind: "file", Path: "internal/archive/extract.go", StartLine: 40, EndLine: 55, Role: "root_control"},
			},
		},
		{
			ID:               "fnd_2",
			Fingerprint:      "fp_2",
			Title:            "Dismissed noise",
			Category:         "logging",
			Summary:          "False positive",
			Severity:         "critical",
			Confidence:       "low",
			State:            "false_positive",
			ValidationStatus: "failed",
			FilePath:         "internal/api/log.go",
			Line:             12,
		},
	}

	sarif := BuildSARIFLog(findings)
	if sarif.Version != SARIFVersion || len(sarif.Runs) != 1 || len(sarif.Runs[0].Results) != 2 {
		t.Fatalf("unexpected SARIF log: %#v", sarif)
	}
	if sarif.Runs[0].Results[0].Level != "error" || !strings.HasPrefix(sarif.Runs[0].Results[0].RuleID, "orka/path-traversal-") || !strings.HasSuffix(sarif.Runs[0].Results[0].RuleID, "/high") {
		t.Fatalf("unexpected first SARIF result: %#v", sarif.Runs[0].Results[0])
	}
	if sarif.Runs[0].Results[0].Properties["category"] != "path-traversal" {
		t.Fatalf("expected original category in result properties, got %#v", sarif.Runs[0].Results[0].Properties)
	}
	if got := sarif.Runs[0].Tool.Driver.Rules[0].Properties["security-severity"]; got != "8.0" {
		t.Fatalf("expected security-severity 8.0 on high rule, got %#v", got)
	}
	if got := sarif.Runs[0].Tool.Driver.Rules[1].Properties["security-severity"]; got != "9.5" {
		t.Fatalf("expected security-severity 9.5 on critical rule, got %#v", got)
	}
	collisionSarif := BuildSARIFLog([]store.Finding{
		{ID: "c1", Title: "Bypass A", Category: "auth bypass", Severity: "high", State: "open"},
		{ID: "c2", Title: "Bypass B", Category: "auth/bypass", Severity: "high", State: "open"},
		{ID: "c3", Title: "Bypass C", Category: "auth bypass", Severity: "low", State: "open"},
	})
	if len(collisionSarif.Runs[0].Tool.Driver.Rules) != 3 {
		t.Fatalf("expected 3 distinct SARIF rules for colliding categories and distinct severities, got %#v", collisionSarif.Runs[0].Tool.Driver.Rules)
	}
	if collisionSarif.Runs[0].Results[0].RuleID == collisionSarif.Runs[0].Results[1].RuleID {
		t.Fatalf("expected distinct ruleIds for 'auth bypass' and 'auth/bypass', got %q", collisionSarif.Runs[0].Results[0].RuleID)
	}
	if collisionSarif.Runs[0].Results[0].RuleID == collisionSarif.Runs[0].Results[2].RuleID {
		t.Fatalf("expected distinct ruleIds for different severities in same category, got %q", collisionSarif.Runs[0].Results[0].RuleID)
	}
	assertSARIFSecretRedaction(t)
	if len(sarif.Runs[0].Results[0].Locations) != 1 ||
		sarif.Runs[0].Results[0].Locations[0].PhysicalLocation.ArtifactLocation.URI != "internal/archive/extract.go" ||
		sarif.Runs[0].Results[0].Locations[0].PhysicalLocation.Region.StartLine != 40 {
		t.Fatalf("expected root_control evidence as primary SARIF location, got: %#v", sarif.Runs[0].Results[0].Locations)
	}
	if len(sarif.Runs[0].Results[0].RelatedLocations) != 1 ||
		sarif.Runs[0].Results[0].RelatedLocations[0].PhysicalLocation.ArtifactLocation.URI != "src/a%23b/my%20handler%2520.go" ||
		sarif.Runs[0].Results[0].RelatedLocations[0].ID != 1 {
		t.Fatalf("expected auxiliary evidence in relatedLocations with encoded URI, got: %#v", sarif.Runs[0].Results[0].RelatedLocations)
	}

	gateHigh := EvaluateFindingsGate(findings, "high")
	if gateHigh.Passed || gateHigh.State != GateStateFailed || gateHigh.MatchedCount != 1 || gateHigh.TotalOpen != 1 {
		t.Fatalf("EvaluateFindingsGate(high) = %#v, want fail with 1 matched open finding", gateHigh)
	}
	gateCritical := EvaluateFindingsGate(findings, "critical")
	if !gateCritical.Passed || gateCritical.State != GateStateClean || gateCritical.MatchedCount != 0 {
		t.Fatalf("EvaluateFindingsGate(critical) = %#v, want pass (dismissed critical excluded)", gateCritical)
	}
	assertGateRunStates(t)
}

func assertGateRunStates(t *testing.T) {
	t.Helper()
	gateNoRunNoCommit := EvaluateFindingsGateForRun(nil, "high", GateScanContext{})
	if gateNoRunNoCommit.Passed || gateNoRunNoCommit.State != GateStateNotEvaluated {
		t.Fatalf("EvaluateFindingsGateForRun(no run, no commit) = %#v, want not_evaluated", gateNoRunNoCommit)
	}
	gateNotEval := EvaluateFindingsGateForRun(nil, "high", GateScanContext{RequestedCommit: "1111111111111111111111111111111111111111"})
	if gateNotEval.Passed || gateNotEval.State != GateStateNotEvaluated {
		t.Fatalf("EvaluateFindingsGateForRun(no run) = %#v, want not_evaluated", gateNotEval)
	}
	gateIncomplete := EvaluateFindingsGateForRun(nil, "high", GateScanContext{
		RequestedCommit: "1111111111111111111111111111111111111111",
		LatestRun:       &store.ScanRun{Phase: "running", HeadCommit: "1111111111111111111111111111111111111111"},
	})
	if gateIncomplete.Passed || gateIncomplete.State != GateStateIncomplete {
		t.Fatalf("EvaluateFindingsGateForRun(running) = %#v, want incomplete", gateIncomplete)
	}
	gatePartialSlices := EvaluateFindingsGateForRun(nil, "high", GateScanContext{
		RequestedCommit: "1111111111111111111111111111111111111111",
		LatestRun: &store.ScanRun{
			Phase:              "succeeded",
			HeadCommit:         "1111111111111111111111111111111111111111",
			SliceCount:         4,
			ReviewedSliceCount: 2,
			SkippedSliceCount:  1,
		},
	})
	if gatePartialSlices.Passed || gatePartialSlices.State != GateStateIncomplete {
		t.Fatalf("EvaluateFindingsGateForRun(partial slices) = %#v, want incomplete", gatePartialSlices)
	}
	gateWrongSHA := EvaluateFindingsGateForRun(nil, "high", GateScanContext{
		RequestedCommit: "2222222222222222222222222222222222222222",
		LatestRun:       &store.ScanRun{Phase: "succeeded", HeadCommit: "1111111111111111111111111111111111111111"},
	})
	if gateWrongSHA.Passed || gateWrongSHA.State != GateStateNotEvaluated {
		t.Fatalf("EvaluateFindingsGateForRun(mismatch sha) = %#v, want not_evaluated", gateWrongSHA)
	}
	gateWrongSHAWithFindings := EvaluateFindingsGateForRun([]store.Finding{{ID: "f1", Severity: "high", State: "open"}}, "high", GateScanContext{
		RequestedCommit: "2222222222222222222222222222222222222222",
		LatestRun:       &store.ScanRun{Phase: "succeeded", HeadCommit: "1111111111111111111111111111111111111111"},
	})
	if gateWrongSHAWithFindings.Passed || gateWrongSHAWithFindings.State != GateStateNotEvaluated {
		t.Fatalf("EvaluateFindingsGateForRun(mismatch sha with findings) = %#v, want not_evaluated", gateWrongSHAWithFindings)
	}
	gateCapped := EvaluateFindingsGateForRun(nil, "high", GateScanContext{
		RequestedCommit: "1111111111111111111111111111111111111111",
		LatestRun:       &store.ScanRun{Phase: "succeeded", HeadCommit: "1111111111111111111111111111111111111111", SliceCount: 2, ReviewedSliceCount: 2},
		CappedFindings:  true,
	})
	if gateCapped.Passed || gateCapped.State != GateStateIncomplete {
		t.Fatalf("EvaluateFindingsGateForRun(capped) = %#v, want incomplete", gateCapped)
	}
	gateClean := EvaluateFindingsGateForRun(nil, "high", GateScanContext{
		RequestedCommit: "1111111111111111111111111111111111111111",
		LatestRun:       &store.ScanRun{Phase: "succeeded", HeadCommit: "1111111111111111111111111111111111111111", SliceCount: 2, ReviewedSliceCount: 2},
	})
	if !gateClean.Passed || gateClean.State != GateStateClean {
		t.Fatalf("EvaluateFindingsGateForRun(matching succeeded) = %#v, want clean", gateClean)
	}
}

func assertSARIFSecretRedaction(t *testing.T) {
	t.Helper()
	secretSarif := BuildSARIFLog([]store.Finding{
		{
			ID:       "s1",
			Title:    "Leaked token ghp_1234567890abcdefghijklmnopqrstuvwxyz and -----BEGIN PGP PRIVATE KEY BLOCK-----\nlQOYBGpgpsecretunclosed9876543210",
			Summary:  "Found Authorization: Bearer sk-proj-abcdefghijklmnopqrstuvwxyz0123456789 and -----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecretkeymaterial1234567890\n-----END RSA PRIVATE KEY----- and -----BEGIN PGP PRIVATE KEY BLOCK-----\nlQOYBGpgpsecretclosed1234567890\n-----END PGP PRIVATE KEY BLOCK----- in logs",
			Category: "secret-leak ghp_abcdef0123456789abcdef0123456789abcd",
			Severity: "high",
			State:    "open",
			FilePath: "secrets/ghp_9999999999abcdefghijklmnopqrstuvwxyz.txt",
			Evidence: []store.FindingEvidenceRef{
				{Kind: "file", Path: "fixtures/ghp_8888888888abcdefghijklmnopqrstuvwxyz.json", StartLine: 1, EndLine: 2},
			},
		},
	})
	rawSecretSARIF, err := json.Marshal(secretSarif)
	if err != nil {
		t.Fatalf("json.Marshal(secretSarif) error = %v", err)
	}
	serialized := string(rawSecretSARIF)
	for _, forbidden := range []string{
		"ghp_1234567890",
		"sk-proj-abcdef",
		"ghp_abcdef012345",
		"ghp_9999999999",
		"ghp_8888888888",
		"MIIEowIBAAKCAQEAsecretkeymaterial",
		"BEGIN RSA PRIVATE KEY",
		"BEGIN PGP PRIVATE KEY BLOCK",
		"lQOYBGpgpsecretclosed1234567890",
		"lQOYBGpgpsecretunclosed9876543210",
	} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("expected serialized SARIF log to redact or omit %q, got %s", forbidden, serialized)
		}
	}
}

func TestBuildDismissedFindingsFeedback(t *testing.T) {
	findings := []store.Finding{
		{Title: "Open issue", Category: "auth", State: "open", FilePath: "internal/api/auth.go"},
		{Title: "Known safe pattern", Category: "xss", State: "false_positive", FilePath: "ui/src/view.tsx"},
		{Title: "Accepted operational risk", Category: "dos", State: "wont_fix", FilePath: "internal/api/rate.go"},
		{Title: "Suppressed noisy pattern", Category: "logging", State: "suppressed", FilePath: "internal/api/log.go"},
	}
	feedback := BuildDismissedFindingsFeedback(findings)
	if !strings.Contains(feedback, "Known safe pattern") || !strings.Contains(feedback, "Accepted operational risk") || !strings.Contains(feedback, "Suppressed noisy pattern") {
		t.Fatalf("feedback missing dismissed/suppressed items:\n%s", feedback)
	}
	if strings.Contains(feedback, "Open issue") {
		t.Fatalf("feedback must not include open findings:\n%s", feedback)
	}
}

func TestScannerEvalPrecisionRecallScoring(t *testing.T) {
	corpus := []struct {
		name    string
		finding *store.Finding
		wantTP  bool
	}{
		{name: "tp_path_traversal", wantTP: true, finding: evalFinding("Archive path traversal", "internal/archive/extract.go", "Attacker-controlled archive path crosses filesystem trust boundary to privileged write sink.")},
		{name: "tp_auth_bypass", wantTP: true, finding: evalFinding("API auth bypass", "internal/api/auth.go", "Attacker-controlled request bypasses server-side authorization and exposes tenant data.")},
		{name: "tp_secret_leak", wantTP: true, finding: evalFinding("TxToken secret logging", "internal/api/token.go", "Raw TxToken credential is logged and persisted.")},
		{name: "fp_docs_only", wantTP: false, finding: evalFinding("Docs-only rate limit", "docs/security.md", "Documentation says rate limiting is missing.")},
		{name: "fp_generic_dos", wantTP: false, finding: evalFinding("Generic DoS", "internal/api/server.go", "Generic denial of service due to memory exhaustion.")},
		{name: "fp_client_auth", wantTP: false, finding: evalFinding("Client auth missing", "ui/src/App.tsx", "Client-side authorization check is missing.")},
	}

	var tp, fp, fn int
	for _, tc := range corpus {
		res := FilterFindings([]*store.Finding{tc.finding})
		kept := len(res.Kept) == 1
		switch {
		case tc.wantTP && kept:
			tp++
		case tc.wantTP && !kept:
			fn++
		case !tc.wantTP && kept:
			fp++
		}
	}
	precision := float64(tp) / float64(tp+fp)
	recall := float64(tp) / float64(tp+fn)
	if precision < 1.0 || recall < 1.0 {
		t.Fatalf("scanner eval corpus precision=%.2f recall=%.2f (tp=%d fp=%d fn=%d), want 1.00/1.00", precision, recall, tp, fp, fn)
	}
}
