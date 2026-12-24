package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateDependencyResolutionPolicy(t *testing.T) {
	valid := DependencyResolutionPolicy{
		Ecosystem:       DependencyEcosystemGoMod,
		MirrorURL:       "https://proxy.internal.example",
		ResolverImage:   "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		BundleClaimName: "tenant-deps-pvc",
	}
	if err := ValidateDependencyResolutionPolicy(valid); err != nil {
		t.Fatalf("expected valid policy, got %v", err)
	}

	invalidCases := []struct {
		name   string
		mutate func(*DependencyResolutionPolicy)
	}{
		{"unsupported ecosystem", func(p *DependencyResolutionPolicy) { p.Ecosystem = "npm" }},
		{"non-http mirror", func(p *DependencyResolutionPolicy) { p.MirrorURL = "file:///tmp/mirror" }},
		{"userinfo in mirror URL", func(p *DependencyResolutionPolicy) { p.MirrorURL = "https://" + "alice" + "@proxy.internal.example" }},
		{"comma proxy list in mirror URL", func(p *DependencyResolutionPolicy) { p.MirrorURL = "https://proxy.internal.example,direct" }},
		{"pipe proxy list in mirror URL", func(p *DependencyResolutionPolicy) { p.MirrorURL = "https://proxy.internal.example|direct" }},
		{"unpinned resolver image", func(p *DependencyResolutionPolicy) { p.ResolverImage = "ghcr.io/orka-agents/orka/verify-go:main" }},
		{"invalid pvc name", func(p *DependencyResolutionPolicy) { p.BundleClaimName = "Invalid_PVC" }},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.mutate(&p)
			if err := ValidateDependencyResolutionPolicy(p); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestHookFreeDependencyResolverScript(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goScript, err := BuildHookFreeDependencyResolverScript(DependencyEcosystemGoMod, "https://proxy.internal.example", DependencyBundleSubDir(digest))
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript(gomod) failed: %v", err)
	}
	for _, want := range []string{"test -f go.sum", "retry go mod download", "go mod verify", "GOTOOLCHAIN=local", "GOSUMDB=off"} {
		if !strings.Contains(goScript, want) {
			t.Fatalf("expected %q in gomod resolver script:\n%s", want, goScript)
		}
	}
	if strings.Contains(goScript, "go test") || strings.Contains(goScript, "go build") {
		t.Fatalf("gomod resolver script must stay hook-free:\n%s", goScript)
	}

	cargoScript, err := BuildHookFreeDependencyResolverScript(DependencyEcosystemCargoHome, "sparse+https://crates.internal.example/index/", DependencyBundleSubDir(digest))
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript(cargohome) failed: %v", err)
	}
	if !strings.Contains(cargoScript, "cargo fetch --locked") || !strings.Contains(cargoScript, "cargo vendor --locked --respect-source-config") || !strings.Contains(cargoScript, `replace-with = "orka-vendored"`) || !strings.Contains(cargoScript, `directory = "`+DependencyBundleMountPath+`/cargo/vendor"`) || !strings.Contains(cargoScript, "CARGO_NET_OFFLINE=false") || !strings.Contains(cargoScript, "[source.crates-io]") || !strings.Contains(cargoScript, `replace-with = "orka-mirror"`) || strings.Contains(cargoScript, "cargo build") || strings.Contains(cargoScript, "cargo test") {
		t.Fatalf("cargohome resolver script must stay hook-free, vendor dependencies via mirror, write vendored config.toml, configure Cargo source replacement, and enable mirror fetch:\n%s", cargoScript)
	}
	cargoEnv := OfflineDependencyBundleEnv(DependencyEcosystemCargoHome)
	wantCargoEnv := map[string]string{
		"CARGO_HOME":        DependencyBundleMountPath + "/cargo",
		"CARGO_NET_OFFLINE": "true",
		"CARGO_TARGET_DIR":  "/tmp/orka-cargo-target",
	}
	if len(cargoEnv) != len(wantCargoEnv) {
		t.Fatalf("OfflineDependencyBundleEnv(cargohome) = %+v, want %d vars", cargoEnv, len(wantCargoEnv))
	}
	for _, entry := range cargoEnv {
		if wantCargoEnv[entry.Name] != entry.Value {
			t.Fatalf("OfflineDependencyBundleEnv(cargohome) var %s = %q, want %q", entry.Name, entry.Value, wantCargoEnv[entry.Name])
		}
	}
}

func TestDependencyBundleIdentity(t *testing.T) {
	key := func(image string) string {
		return ComputeDependencyBundleKey("tenant", "scan", "revision", "pkg", DependencyEcosystemGoMod, "https://mirror.example", image)
	}
	if key("first") == key("second") {
		t.Fatal("different resolver images must not reuse a bundle")
	}
	if key("first") == "sha256:d7e488541a00e712d9cf1012e6c1e4522b99f26b423ca60ed55f875aa8b42d59" {
		t.Fatal("pre-vendoring bundle key must not be reused")
	}
}

func TestCargoResolverPublishesEmptyVendorDirectory(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	for name, contents := range map[string]string{
		"Cargo.toml": "[package]\nname = \"empty\"\nversion = \"0.1.0\"\n",
		"Cargo.lock": "version = 3\n",
		"cargo":      "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script, err := BuildHookFreeDependencyResolverScript(DependencyEcosystemCargoHome, "sparse+https://mirror.example/", "bundle")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, DependencyBundleMountPath, root))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("empty bundle publication: %v: %s", err, out)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "bundle/cargo/vendor")); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty vendor directory: %v, %v", entries, err)
	}
}

func TestResolverScriptRetriesDownloadsAndPrunesOldBundles(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	digest := "sha256:" + strings.Repeat("a", 64)
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "go.mod"), "module example.com/app\n")
	write(filepath.Join(dir, "go.sum"), "")
	write(filepath.Join(dir, "sleep"), "#!/bin/sh\nexit 0\n")
	write(filepath.Join(dir, "go"), "#!/bin/sh\nif [ \"$2\" = download ]; then echo x >> "+filepath.Join(dir, "calls")+"; [ \"$(wc -l < "+filepath.Join(dir, "calls")+")\" -ge 3 ]; fi\n")

	age := func(path string, days int) {
		t.Helper()
		then := time.Now().Add(-time.Duration(days)*24*time.Hour - time.Hour)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatal(err)
		}
	}
	bundles := filepath.Join(root, "bundles")
	for name, days := range map[string]int{"expired": DependencyBundleRetentionDays, "recent": DependencyBundleRetentionDays - 2} {
		marker := filepath.Join(bundles, name, ".orka-bundle-ready")
		write(marker, "")
		age(marker, days)
	}
	for name, days := range map[string]int{"dead.tmp.abc": 2, "live.tmp.abc": 0} {
		write(filepath.Join(bundles, name, "partial"), "")
		if days > 0 {
			age(filepath.Join(bundles, name), days)
		}
	}
	unrelated := filepath.Join(root, "unrelated", ".orka-bundle-ready")
	write(unrelated, "")
	age(unrelated, 100)

	script, err := BuildHookFreeDependencyResolverScript(DependencyEcosystemGoMod, "https://mirror.example", DependencyBundleSubDir(digest))
	if err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, DependencyBundleMountPath, root))
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("resolver script: %v: %s", err, out)
		}
	}
	run()
	marker := filepath.Join(root, DependencyBundleSubDir(digest), ".orka-bundle-ready")
	for path, want := range map[string]bool{
		marker:                                 true,
		filepath.Join(bundles, "recent"):       true,
		filepath.Join(bundles, "live.tmp.abc"): true,
		unrelated:                              true,
		filepath.Join(bundles, "expired"):      false,
		filepath.Join(bundles, "dead.tmp.abc"): false,
	} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s: exists = %v, want %v", path, err == nil, want)
		}
	}

	age(marker, DependencyBundleRetentionDays+1)
	run()
	info, err := os.Stat(marker)
	if err != nil || time.Since(info.ModTime()) > time.Hour {
		t.Fatalf("reusing a bundle must refresh its age: %v, %v", info, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || strings.Count(string(calls), "x") != 3 {
		t.Fatalf("download calls = %q, %v; want 3 for the first run and none for the reuse", calls, err)
	}
}

func TestPruneRestoresABundleRefreshedAfterSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		age      time.Duration
		replaced bool
		bundles  int
	}{
		"refreshed":              {time.Minute, false, 1},
		"refreshed and replaced": {time.Minute, true, 2},
		"expired":                {(DependencyBundleRetentionDays + 1) * 24 * time.Hour, false, 0},
		"expired and replaced":   {(DependencyBundleRetentionDays + 1) * 24 * time.Hour, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			bundle := filepath.Join(t.TempDir(), "bundle")
			marker := filepath.Join(bundle, ".orka-bundle-ready")
			if err := os.MkdirAll(bundle, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			then := time.Now().Add(-tc.age)
			if err := os.Chtimes(marker, then, then); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(bundle, time.Now().AddDate(0, -1, 0), time.Now().AddDate(0, -1, 0)); err != nil {
				t.Fatal(err)
			}
			concurrentSweep := "find '" + filepath.Dir(bundle) + "' -mindepth 1 -maxdepth 1 -name '*.tmp.*' -mtime +0 | grep . && exit 9"
			if tc.replaced {
				concurrentSweep += "\n  mkdir '" + bundle + "'; touch '" + marker + "'"
			}
			script := "set -eu\n" + strings.Replace(dependencyBundlePruneFunction, "|| return 0\n", "|| return 0\n  "+concurrentSweep+"\n", 1) +
				"\nprune_bundle '" + bundle + "'"
			if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
				t.Fatalf("prune_bundle: %v: %s", err, out)
			}
			if _, err := os.Stat(marker); (err == nil) != (tc.bundles > 0) {
				t.Fatalf("published bundle exists = %v, want %v", err == nil, tc.bundles > 0)
			}
			markers, err := filepath.Glob(filepath.Join(filepath.Dir(bundle), "*", ".orka-bundle-ready"))
			if err != nil || len(markers) != tc.bundles {
				t.Fatalf("bundles left = %v, %v, want %d", markers, err, tc.bundles)
			}
		})
	}
}
