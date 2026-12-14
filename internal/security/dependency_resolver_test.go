package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

func TestComputeLockfileDigestAndHookFreeScript(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ComputeLockfileDigest(DependencyEcosystemGoMod, dir, ""); err == nil {
		t.Fatal("expected missing go.sum to fail lockfile digest")
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), []byte("example.com/dep v1.0.0 h1:abc=\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, files, err := ComputeLockfileDigest(DependencyEcosystemGoMod, dir, "")
	if err != nil {
		t.Fatalf("ComputeLockfileDigest failed: %v", err)
	}
	if !strings.HasPrefix(digest, "sha256:") || len(files) != 2 {
		t.Fatalf("unexpected digest=%q files=%v", digest, files)
	}

	goScript, err := BuildHookFreeDependencyResolverScript(DependencyEcosystemGoMod, "https://proxy.internal.example", DependencyBundleSubDir(digest))
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript(gomod) failed: %v", err)
	}
	for _, want := range []string{"test -f go.sum", "go mod download -json", "go mod verify", "GOTOOLCHAIN=local", "GOSUMDB=off"} {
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
	if !strings.Contains(cargoScript, "cargo fetch --locked") || !strings.Contains(cargoScript, "cargo vendor --locked --respect-source-config") || !strings.Contains(cargoScript, `replace-with = "orka-vendored"`) || !strings.Contains(cargoScript, `directory = "`+DependencyBundleMountPath+`/cargo/vendor"`) || !strings.Contains(cargoScript, "CARGO_NET_OFFLINE=false") || !strings.Contains(cargoScript, "[source.crates-io]") || !strings.Contains(cargoScript, `replace-with = "orka-mirror"`) || !strings.Contains(cargoScript, ".cargo/config.toml") || strings.Contains(cargoScript, "cargo build") || strings.Contains(cargoScript, "cargo test") {
		t.Fatalf("cargohome resolver script must stay hook-free, vendor dependencies via mirror, write vendored config.toml, configure Cargo source replacement, enable mirror fetch, and reject repo .cargo config:\n%s", cargoScript)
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

func TestCargoResolverScriptRejectsEscapedCargoLockSources(t *testing.T) {
	script, err := BuildHookFreeDependencyResolverScript(
		DependencyEcosystemCargoHome,
		"sparse+https://crates.internal.example/index/",
		DependencyBundleSubDir("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
	)
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript failed: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapedLock := "version = 3\n\n[[package]]\nname = \"evil\"\nversion = \"0.1.0\"\n\"sour\\u0063e\" = \"\\u0067it\\u002bhttps://outside.example/dep#abc\"\n"
	if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(escapedLock), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("expected resolver script to reject escaped Cargo.lock source, got success:\n%s", string(out))
	}
	if !strings.Contains(string(out), "escaped characters in Cargo.lock are disallowed") {
		t.Fatalf("unexpected resolver rejection output:\n%s", string(out))
	}

	staleDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(staleDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n\n[dependencies]\nevil = { git = \"https://outside.example/evil.git\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleCmd := exec.Command("sh", "-c", script)
	staleCmd.Dir = staleDir
	staleOut, staleErr := staleCmd.CombinedOutput()
	if staleErr == nil {
		t.Fatalf("expected resolver script to reject git dependency in Cargo.toml even with clean Cargo.lock, got success:\n%s", string(staleOut))
	}
	if !strings.Contains(string(staleOut), "git or alternate registry dependencies in Cargo.toml are disallowed") {
		t.Fatalf("unexpected stale-lockfile rejection output:\n%s", string(staleOut))
	}

	quotedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(quotedDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n\n[dependencies]\nevil = { \"git\" = \"https://outside.example/evil.git\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quotedDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	quotedCmd := exec.Command("sh", "-c", script)
	quotedCmd.Dir = quotedDir
	quotedOut, quotedErr := quotedCmd.CombinedOutput()
	if quotedErr == nil {
		t.Fatalf("expected resolver script to reject quoted git key in Cargo.toml, got success:\n%s", string(quotedOut))
	}
	if !strings.Contains(string(quotedOut), "git or alternate registry dependencies in Cargo.toml are disallowed") {
		t.Fatalf("unexpected quoted-key rejection output:\n%s", string(quotedOut))
	}

	escapeDir := t.TempDir()
	appDir := filepath.Join(escapeDir, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Cargo.toml"), []byte("[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[dependencies]\nshared = { path = \"../shared\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"app\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeCmd := exec.Command("sh", "-c", script)
	escapeCmd.Dir = appDir
	escapeOut, escapeErr := escapeCmd.CombinedOutput()
	if escapeErr == nil {
		t.Fatalf("expected resolver script to reject escaping path dependency in Cargo.toml, got success:\n%s", string(escapeOut))
	}
	if !strings.Contains(string(escapeOut), "escaping path dependency in Cargo.toml is disallowed") {
		t.Fatalf("unexpected escaping-path rejection output:\n%s", string(escapeOut))
	}

	for _, tc := range []struct {
		name string
		expr string
	}{
		{"triple single quoted path", "'''../shared'''"},
		{"triple double quoted path", "\"\"\"../shared\"\"\""},
	} {
		tripleDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tripleDir, "Cargo.toml"), []byte("[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[dependencies]\nshared = { path = "+tc.expr+" }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tripleDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"app\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		tripleCmd := exec.Command("sh", "-c", script)
		tripleCmd.Dir = tripleDir
		tripleOut, tripleErr := tripleCmd.CombinedOutput()
		if tripleErr == nil {
			t.Fatalf("expected resolver script to reject %s, got success:\n%s", tc.name, string(tripleOut))
		}
	}

	wsRoot := t.TempDir()
	memberDir := filepath.Join(wsRoot, "crates", "member")
	if err := os.MkdirAll(memberDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "Cargo.toml"), []byte("[workspace]\nmembers = [\"crates/member\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"evil\"\nversion = \"0.1.0\"\nsource = \"git+https://outside.example/evil.git#abc\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memberDir, "Cargo.toml"), []byte("[package]\nname = \"member\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memberDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"member\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsCmd := exec.Command("sh", "-c", script)
	wsCmd.Dir = memberDir
	wsOut, wsErr := wsCmd.CombinedOutput()
	if wsErr == nil {
		t.Fatalf("expected resolver script to reject Cargo workspace member subPath with ancestor Cargo.toml/Cargo.lock, got success:\n%s", string(wsOut))
	}
	if !strings.Contains(string(wsOut), "ancestor Cargo workspace manifest/lockfile outside subPath is disallowed") {
		t.Fatalf("unexpected workspace-subPath rejection output:\n%s", string(wsOut))
	}
}

func TestCargoResolverScriptRejectsWorkspaceEscapesAndMultiBatchManifestEscapes(t *testing.T) {
	script, err := BuildHookFreeDependencyResolverScript(
		DependencyEcosystemCargoHome,
		"sparse+https://crates.internal.example/index/",
		DependencyBundleSubDir("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
	)
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript failed: %v", err)
	}

	siblingParent := t.TempDir()
	siblingApp := filepath.Join(siblingParent, "app")
	if err := os.MkdirAll(siblingApp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingApp, "Cargo.toml"), []byte("[package]\nname = \"app\"\nversion = \"0.1.0\"\nworkspace = \"../shared\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingApp, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"app\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	siblingCmd := exec.Command("sh", "-c", script)
	siblingCmd.Dir = siblingApp
	siblingOut, siblingErr := siblingCmd.CombinedOutput()
	if siblingErr == nil {
		t.Fatalf("expected resolver script to reject explicit [package] workspace override, got success:\n%s", string(siblingOut))
	}
	if !strings.Contains(string(siblingOut), "explicit workspace path override in Cargo.toml is disallowed") {
		t.Fatalf("unexpected explicit-workspace rejection output:\n%s", string(siblingOut))
	}

	for _, tc := range []struct {
		name     string
		manifest string
		wantMsg  string
	}{
		{"single-line escaping member", "[workspace]\nmembers = [\"../outside\"]\n", "escaping workspace member or path reference in Cargo.toml is disallowed"},
		{"multiline triple-double escaping member", "[workspace]\nmembers = [\"\"\"\n../outside\"\"\"]\n", "multiline string literals in Cargo.toml are disallowed"},
		{"multiline hash-prefixed escaping member", "[workspace]\nmembers = [\"\"\"\n#ignored/../../outside\"\"\"]\n", "multiline string literals in Cargo.toml are disallowed"},
		{"multiline triple-single absolute member", "[workspace]\nmembers = ['''\n/etc/outside''']\n", "multiline string literals in Cargo.toml are disallowed"},
		{"double-slash absolute member", "[workspace]\nmembers = [\"//workspace/shared\"]\n", "escaping workspace member or path reference in Cargo.toml is disallowed"},
	} {
		escapeMemberDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(escapeMemberDir, "Cargo.toml"), []byte(tc.manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(escapeMemberDir, "Cargo.lock"), []byte("version = 3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		escapeMemberCmd := exec.Command("sh", "-c", script)
		escapeMemberCmd.Dir = escapeMemberDir
		escapeMemberOut, escapeMemberErr := escapeMemberCmd.CombinedOutput()
		if escapeMemberErr == nil {
			t.Fatalf("expected resolver script to reject %s, got success:\n%s", tc.name, string(escapeMemberOut))
		}
		if !strings.Contains(string(escapeMemberOut), tc.wantMsg) {
			t.Fatalf("unexpected escaping-member rejection output for %s:\n%s", tc.name, string(escapeMemberOut))
		}
	}

	batchDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(batchDir, "Cargo.toml"), []byte("[package]\nname = \"root\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batchDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"root\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapedSubDir := filepath.Join(batchDir, "a_escaped")
	if err := os.MkdirAll(escapedSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(escapedSubDir, "Cargo.toml"), []byte("[package]\nname = \"evil\"\nversion = \"0.1.0\"\n\n[dependencies]\nfoo = { \"g\\u0069t\" = \"https://outside.example/repo.git\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanSubDir := filepath.Join(batchDir, "z_clean")
	if err := os.MkdirAll(cleanSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cleanSubDir, "Cargo.toml"), []byte("[package]\nname = \"clean\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	batchScript := strings.ReplaceAll(script, "-exec grep -l '\\\\' {} +", "-exec grep -l '\\\\' {} ';'")
	batchCmd := exec.Command("sh", "-c", batchScript)
	batchCmd.Dir = batchDir
	batchOut, batchErr := batchCmd.CombinedOutput()
	if batchErr == nil {
		t.Fatalf("expected resolver script to reject escaped Cargo.toml across multiple exec batches, got success:\n%s", string(batchOut))
	}
	if !strings.Contains(string(batchOut), "escaped characters in Cargo.toml are disallowed") {
		t.Fatalf("unexpected multi-batch escaped-manifest rejection output:\n%s", string(batchOut))
	}
}

func TestCargoResolverScriptSymlinkGuardAllowsWorkerArtifactsLinkOnly(t *testing.T) {
	bundleParent := t.TempDir()
	bundleDir := filepath.Join(bundleParent, "bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, ".orka-bundle-ready"), []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := BuildHookFreeDependencyResolverScript(
		DependencyEcosystemCargoHome,
		"sparse+https://crates.internal.example/index/",
		DependencyBundleSubDir("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
	)
	if err != nil {
		t.Fatalf("BuildHookFreeDependencyResolverScript failed: %v", err)
	}
	script = strings.ReplaceAll(
		script,
		DependencyBundleMountPath+"/"+DependencyBundleSubDir("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
		bundleDir,
	)

	allowedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(allowedDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowedDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/artifacts", filepath.Join(allowedDir, ".orka-artifacts")); err != nil {
		t.Fatal(err)
	}
	allowedCmd := exec.Command("sh", "-c", script)
	allowedCmd.Dir = allowedDir
	if out, runErr := allowedCmd.CombinedOutput(); runErr != nil {
		t.Fatalf("expected worker-owned .orka-artifacts -> /tmp/artifacts symlink to pass guard, got error %v:\n%s", runErr, string(out))
	}

	for _, tc := range []struct {
		name   string
		link   string
		target string
	}{
		{"wrong target on .orka-artifacts", ".orka-artifacts", "/etc"},
		{"repo symlink at root", "evil-link", "/tmp/artifacts"},
		{"nested .orka-artifacts symlink", filepath.Join("sub", ".orka-artifacts"), "/tmp/artifacts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(badDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(badDir, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			linkPath := filepath.Join(badDir, tc.link)
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, linkPath); err != nil {
				t.Fatal(err)
			}
			badCmd := exec.Command("sh", "-c", script)
			badCmd.Dir = badDir
			out, runErr := badCmd.CombinedOutput()
			if runErr == nil {
				t.Fatalf("expected symlink %s -> %s to be rejected, got success:\n%s", tc.link, tc.target, string(out))
			}
			if !strings.Contains(string(out), "symlinks inside Cargo workspace are disallowed") {
				t.Fatalf("unexpected symlink rejection output:\n%s", string(out))
			}
		})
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
