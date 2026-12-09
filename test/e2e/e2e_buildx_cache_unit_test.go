//go:build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestE2EBuildxLocalCommandColdAndWarmCache(t *testing.T) {
	cacheSrc := t.TempDir()
	cacheDest := t.TempDir()
	build := e2eImageBuild{
		image: managerImage,
		args:  []string{"make", "docker-build", "IMG=" + managerImage},
	}
	scope := sanitizeDockerName(managerImage)

	cold := e2eBuildxLocalCommand(build, cacheSrc, cacheDest)
	if slices.Contains(cold, "--cache-from") {
		t.Fatalf("cold cache must not pass --cache-from when index.json is absent: %v", cold)
	}
	wantDest := "type=local,dest=" + filepath.Join(cacheDest, scope) + ",mode=min,compression=zstd"
	if !slices.Contains(cold, wantDest) {
		t.Fatalf("cold cache missing per-scope --cache-to %q: %v", wantDest, cold)
	}

	acpBuild := e2eImageBuild{
		image: acpCodexRuntimeImage,
		args:  []string{"make", "docker-build-acp-codex-runtime", "ACP_CODEX_RUNTIME_IMG=" + acpCodexRuntimeImage},
	}
	acpArgs := e2eBuildxLocalCommand(acpBuild, cacheSrc, cacheDest)
	if slices.Contains(acpArgs, "--cache-to") {
		t.Fatalf("large ACP runtime image must not export local cache: %v", acpArgs)
	}

	scopeSrc := filepath.Join(cacheSrc, scope)
	if err := os.MkdirAll(scopeSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scopeSrc, "index.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	warm := e2eBuildxLocalCommand(build, cacheSrc, "")
	wantSrc := "type=local,src=" + scopeSrc
	if !slices.Contains(warm, wantSrc) {
		t.Fatalf("warm cache missing per-scope --cache-from %q: %v", wantSrc, warm)
	}
	if slices.Contains(warm, "--cache-to") {
		t.Fatalf("read-only cache must not pass --cache-to: %v", warm)
	}
}
