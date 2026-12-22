package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerificationProfileCatalog(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goProfile := verificationProfileFixture("go-v1", image)
	catalog, err := NewVerificationProfileCatalog([]VerificationProfile{goProfile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog failed: %v", err)
	}
	lookedUp, ok := catalog.Lookup("GO-V1")
	if !ok || lookedUp.Image != image {
		t.Fatalf("expected case-insensitive lookup, got ok=%v profile=%+v", ok, lookedUp)
	}
	for _, badImage := range []string{
		"ghcr.io/orka-agents/orka/verify-go:latest",
		"https://registry.example/repo@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	} {
		if _, err := NewVerificationProfileCatalog([]VerificationProfile{verificationProfileFixture("go-v1", badImage)}); err == nil {
			t.Fatalf("expected image %q to be rejected", badImage)
		}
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
	unsupported.Backend = "disposable_remote_vm"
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

	otherImage := "ghcr.io/orka-agents/orka/verify@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	if _, err := NewVerificationProfileCatalog([]VerificationProfile{
		goProfile,
		verificationProfileFixture("go-envtest-v1", otherImage),
		verificationProfileFixture("rust-v1", otherImage),
	}); err != nil {
		t.Fatalf("NewVerificationProfileCatalog(go+envtest+rust) failed: %v", err)
	}
}

func TestDefaultVerificationProfileCatalogFromEnv(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	t.Setenv(VerificationProfileCatalogEnvVar, `[{"name":"go-v1","language":"go","harness":"go-test","image":"`+image+`","command":"go test -json -mod=vendor ./...","supportsCgo":true}]`)
	catalog, err := DefaultVerificationProfileCatalogFromEnv()
	if err != nil {
		t.Fatalf("DefaultVerificationProfileCatalogFromEnv failed: %v", err)
	}
	if profile, ok := catalog.Lookup("go-v1"); !ok || profile.Image != image {
		t.Fatalf("unexpected catalog profile: %+v", profile)
	}
}

func TestVerificationProfileRejectsMismatchedHarness(t *testing.T) {
	image := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goProfile := verificationProfileFixture("go-v1", image)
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

func verificationProfileFixture(name, image string) VerificationProfile {
	profile := VerificationProfile{
		Name: name, Language: "go", Harness: PoCHarnessGoTest, Backend: VerificationBackendConfinedK8sJob,
		Image: image, Command: "go test -json -mod=vendor ./...", Platform: "linux/amd64",
	}
	switch name {
	case "go-envtest-v1":
		profile.Backend = VerificationBackendEnvtestK8sJob
	case "rust-v1":
		profile.Language, profile.Harness, profile.Command = "rust", PoCHarnessCargoTest, "cargo test --offline"
	}
	return profile
}
