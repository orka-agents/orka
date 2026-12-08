package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerificationProfileCatalogAndGoV1Template(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goProfile, err := BuiltinVerificationProfileTemplate(VerificationProfileGoV1, image)
	if err != nil {
		t.Fatalf("BuiltinVerificationProfileTemplate failed: %v", err)
	}
	if goProfile.Backend != VerificationBackendConfinedK8sJob || goProfile.Harness != PoCHarnessGoTest || !goProfile.SupportsCGO {
		t.Fatalf("unexpected go-v1 profile: %+v", goProfile)
	}
	catalog, err := NewVerificationProfileCatalog([]VerificationProfile{goProfile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog failed: %v", err)
	}
	lookedUp, ok := catalog.Lookup("GO-V1")
	if !ok || lookedUp.Image != image {
		t.Fatalf("expected case-insensitive lookup, got ok=%v profile=%+v", ok, lookedUp)
	}
	summary := catalog.CapabilitiesSummary(VerificationProfileGoV1)
	for _, want := range []string{"profile=go-v1", "language=go", "harness=go-test", "cgo=true", "offline_deps=required"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("expected %q in summary %q", want, summary)
		}
	}

	if _, err := BuiltinVerificationProfileTemplate(VerificationProfileGoV1, "ghcr.io/orka-agents/orka/verify-go:latest"); err == nil {
		t.Fatal("expected unpinned image tag to be rejected")
	}
	if _, err := BuiltinVerificationProfileTemplate(VerificationProfileGoV1, "https://registry.example/repo@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"); err == nil {
		t.Fatal("expected URL-prefixed invalid OCI reference to be rejected")
	}
	if _, err := NewVerificationProfileCatalog([]VerificationProfile{goProfile, goProfile}); err == nil {
		t.Fatal("expected duplicate profile name to fail")
	}
	badHarness := goProfile
	badHarness.Name = "typo-harness"
	badHarness.Harness = "go_test"
	if _, err := NewVerificationProfileCatalog([]VerificationProfile{badHarness}); err == nil {
		t.Fatal("expected unsupported profile harness to be rejected")
	}
	unsupported := goProfile
	unsupported.Name = "remote-v1"
	unsupported.Backend = VerificationBackendDisposableRemote
	if _, err := NewVerificationProfileCatalog([]VerificationProfile{unsupported}); err == nil {
		t.Fatal("expected unsupported disposable_remote_vm backend to be rejected")
	}
	for _, badName := range []string{"go_v1", "-go", strings.Repeat("a", 129)} {
		invalidName := goProfile
		invalidName.Name = badName
		if _, err := NewVerificationProfileCatalog([]VerificationProfile{invalidName}); err == nil {
			t.Fatalf("expected invalid profile name %q to be rejected", badName)
		}
	}
	for _, badPlatform := range []string{"linux/amd64x", "darwin/arm64", "windows/amd64", "linux"} {
		invalidPlatform := goProfile
		invalidPlatform.Platform = badPlatform
		if _, err := NewVerificationProfileCatalog([]VerificationProfile{invalidPlatform}); err == nil {
			t.Fatalf("expected unsupported platform %q to be rejected", badPlatform)
		}
	}

	envtestImage := "ghcr.io/orka-agents/orka/verify-go-envtest@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	envtestProfile, err := BuiltinVerificationProfileTemplate(VerificationProfileGoEnvtestV1, envtestImage)
	if err != nil {
		t.Fatalf("BuiltinVerificationProfileTemplate(go-envtest-v1) failed: %v", err)
	}
	if envtestProfile.Backend != VerificationBackendEnvtestK8sJob || envtestProfile.Harness != PoCHarnessGoTest || !envtestProfile.SupportsCGO {
		t.Fatalf("unexpected go-envtest-v1 profile: %+v", envtestProfile)
	}
	envtestCatalog, err := NewVerificationProfileCatalog([]VerificationProfile{goProfile, envtestProfile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog(go+envtest) failed: %v", err)
	}
	envtestSummary := envtestCatalog.CapabilitiesSummary(VerificationProfileGoEnvtestV1)
	for _, want := range []string{"profile=go-envtest-v1", "backend=envtest_k8s_job", "envtest", "k8s-apiserver", "etcd"} {
		if !strings.Contains(envtestSummary, want) {
			t.Fatalf("expected %q in go-envtest-v1 summary %q", want, envtestSummary)
		}
	}

	rustImage := "ghcr.io/orka-agents/orka/verify-rust@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rustProfile, err := BuiltinVerificationProfileTemplate(VerificationProfileRustV1, rustImage)
	if err != nil {
		t.Fatalf("BuiltinVerificationProfileTemplate(rust-v1) failed: %v", err)
	}
	if rustProfile.Language != "rust" || rustProfile.Harness != PoCHarnessCargoTest || rustProfile.Command != "cargo test --offline" {
		t.Fatalf("unexpected rust-v1 profile: %+v", rustProfile)
	}
}

func TestDefaultVerificationProfileCatalogFromEnv(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	t.Setenv(VerificationProfileCatalogEnvVar, `[{"name":"go-v1","language":"go","harness":"go-test","image":"`+image+`","command":"go test -json -mod=vendor ./...","supportsCgo":true}]`)
	catalog, err := DefaultVerificationProfileCatalogFromEnv()
	if err != nil {
		t.Fatalf("DefaultVerificationProfileCatalogFromEnv failed: %v", err)
	}
	if got := catalog.Names(); len(got) != 1 || got[0] != "go-v1" {
		t.Fatalf("unexpected catalog names: %v", got)
	}
}

func TestVerificationProfileRejectsMismatchedHarness(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goProfile, err := BuiltinVerificationProfileTemplate(VerificationProfileGoV1, image)
	if err != nil {
		t.Fatalf("BuiltinVerificationProfileTemplate failed: %v", err)
	}
	for _, harness := range []string{PoCHarnessShell, PoCHarnessPytest} {
		mismatched := goProfile
		mismatched.Name = "mismatched-" + harness
		mismatched.Harness = harness
		if _, err := NewVerificationProfileCatalog([]VerificationProfile{mismatched}); err == nil {
			t.Fatalf("expected mismatched harness %q for go test command to be rejected", harness)
		}
	}
	multiHarness := goProfile
	multiHarness.Name = "multi-harness"
	multiHarness.Command = "pytest -q; go test -json -mod=vendor ./..."
	if _, err := NewVerificationProfileCatalog([]VerificationProfile{multiHarness}); err == nil {
		t.Fatal("expected multi-harness profile command to be rejected")
	}
}

func TestDetectVerificationProfileInSubPath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "services", "api"), 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "services", "api", "go.mod"), []byte("module example.com/api\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod failed: %v", err)
	}
	det, err := DetectVerificationProfileInSubPath(root, "services/api")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath failed: %v", err)
	}
	if det.Ambiguous || det.Profile != VerificationProfileGoV1 {
		t.Fatalf("expected unambiguous go-v1 detection, got %+v", det)
	}

	if err := os.MkdirAll(filepath.Join(root, "services", "worker"), 0o755); err != nil {
		t.Fatalf("mkdir worker failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "services", "worker", "go.mod"), []byte("module example.com/worker\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write worker go.mod failed: %v", err)
	}
	ambiguous, err := DetectVerificationProfileInSubPath(root, "services")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath ambiguous failed: %v", err)
	}
	if !ambiguous.Ambiguous || ambiguous.Profile != "" || len(ambiguous.MatchedRoots) != 2 {
		t.Fatalf("expected multi-root ambiguity, got %+v", ambiguous)
	}

	nestedRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(nestedRoot, "go.mod"), []byte("module example.com/root\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(nestedRoot, "services", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedRoot, "services", "api", "go.mod"), []byte("module example.com/root/services/api\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedAmbiguous, err := DetectVerificationProfileInSubPath(nestedRoot, "")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath nested failed: %v", err)
	}
	if !nestedAmbiguous.Ambiguous || nestedAmbiguous.Profile != "" || len(nestedAmbiguous.MatchedRoots) != 2 {
		t.Fatalf("expected root + deeply nested services/api/go.mod to be marked ambiguous, got %+v", nestedAmbiguous)
	}

	emptyDir := t.TempDir()
	none, err := DetectVerificationProfileInSubPath(emptyDir, "")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath empty failed: %v", err)
	}
	if none.Profile != "" || none.Ambiguous || none.Reason == "" {
		t.Fatalf("expected empty detection reason without sh fallback, got %+v", none)
	}
}

func TestDetectVerificationProfileRustAndMixedManifests(t *testing.T) {
	rustDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rustDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rustDet, err := DetectVerificationProfileInSubPath(rustDir, "")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath(rust) failed: %v", err)
	}
	if rustDet.Ambiguous || rustDet.Profile != VerificationProfileRustV1 {
		t.Fatalf("expected rust-v1 detection, got %+v", rustDet)
	}

	if err := os.WriteFile(filepath.Join(rustDir, "go.mod"), []byte("module example.com/mixed\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mixedDet, err := DetectVerificationProfileInSubPath(rustDir, "")
	if err != nil {
		t.Fatalf("DetectVerificationProfileInSubPath(mixed) failed: %v", err)
	}
	if !mixedDet.Ambiguous || mixedDet.Profile != "" {
		t.Fatalf("expected ambiguity when both Cargo.toml and go.mod exist, got %+v", mixedDet)
	}
}

func TestGoV1FixtureOfflineExecutionClassification(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	dir := t.TempDir()
	writeFixture := func(t *testing.T, rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(t, "go.mod", "module example.com/fixture\n\ngo 1.24\n")
	writeFixture(t, "vendor/modules.txt", "# explicit\n")
	writeFixture(t, "auth.go", "package fixture\n\nfunc IsAuthorized(role string) bool { return role == \"admin\" }\n")
	writeFixture(t, "auth_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestIsAuthorized(t *testing.T) {\n\tif IsAuthorized(\"guest\") {\n\t\tt.Fatal(\"guest must not be authorized\")\n\t}\n}\n")

	runOfflineGoTest := func(t *testing.T) VerificationExitAssessment {
		t.Helper()
		cmd := exec.Command("go", "test", "-json", "-mod=vendor", "./...")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
		out, err := cmd.CombinedOutput()
		code := 0
		succeeded := true
		if err != nil {
			succeeded = false
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				t.Fatalf("run go test: %v", err)
			}
		}
		return ClassifyVerificationExit(VerificationExitInput{
			Harness:   PoCHarnessGoTest,
			Command:   "go test -json -mod=vendor ./...",
			Succeeded: succeeded,
			ExitCode:  &code,
			Stdout:    string(out),
		})
	}

	pass := runOfflineGoTest(t)
	if pass.Classification != VerificationFailureClassPassed || pass.TestsExecuted == nil || *pass.TestsExecuted != 1 || pass.TestsFailed == nil || *pass.TestsFailed != 0 {
		t.Fatalf("expected passing fixture classification, got %+v", pass)
	}

	writeFixture(t, "auth.go", "package fixture\n\nfunc IsAuthorized(role string) bool { return true }\n")
	fail := runOfflineGoTest(t)
	if fail.Classification != VerificationFailureClassAssertionFailed || !fail.ValidAssertionProof || fail.TestsFailed == nil || *fail.TestsFailed != 1 {
		t.Fatalf("expected assertion_failed fixture classification, got %+v", fail)
	}

	writeFixture(t, "auth.go", "package fixture\n\nimport _ \"example.com/missing/pkg\"\n\nfunc IsAuthorized(role string) bool { return false }\n")
	missing := runOfflineGoTest(t)
	if missing.Classification != VerificationFailureClassMissingDeps || missing.ValidAssertionProof {
		t.Fatalf("expected missing_dependencies fixture classification, got %+v", missing)
	}
}
