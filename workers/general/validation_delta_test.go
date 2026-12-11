package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

func TestApplyWorkspaceDeltaInitDownloadsVerifiesAndApplies(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "app.go"), []byte("package app\nconst ok = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := workspacedelta.CaptureContext(ctx, src, workspacedelta.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "app.go"), []byte("package app\nconst ok = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	built, err := workspacedelta.BuildWithLimitsContext(
		ctx,
		before,
		src,
		workspacedelta.IntentWrite,
		workspacedelta.BuildLimits{},
	)
	if err != nil {
		t.Fatal(err)
	}

	wantPath, err := artifactcap.ObjectPath(built.ArtifactDigest)
	if err != nil {
		t.Fatal(err)
	}
	const wantCapability = "cap-token-123"
	const wantReqDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != wantPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get(artifactcap.CapabilityHeader) != wantCapability ||
			r.Header.Get(artifactcap.RequestDigestHeader) != wantReqDigest ||
			r.Header.Get(artifactcap.MediaTypeHeader) != artifactcap.MediaTypeWorkspaceDelta {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", artifactcap.MediaTypeWorkspaceDelta)
		w.Header().Set("Content-Length", strconv.Itoa(len(built.Artifact)))
		w.Header().Set(artifactcap.ObjectDigestHeader, built.ArtifactDigest)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(built.Artifact)
	}))
	defer server.Close()

	capFile := filepath.Join(t.TempDir(), "cap")
	if err := os.WriteFile(capFile, []byte(wantCapability), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(applyDeltaArtifactAPIURLEnv, server.URL)
	t.Setenv(applyDeltaObjectDigestEnv, built.ArtifactDigest)
	t.Setenv(applyDeltaRequestDigestEnv, wantReqDigest)
	t.Setenv(applyDeltaContentLengthEnv, strconv.Itoa(len(built.Artifact)))
	t.Setenv(applyDeltaCapabilityFileEnv, capFile)
	t.Setenv(applyDeltaRelativeRootEnv, "")

	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "app.go"), []byte("package app\nconst ok = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyWorkspaceDeltaInit(ctx, []string{dst}); err != nil {
		t.Fatalf("applyWorkspaceDeltaInit() error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "app.go"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "package app\nconst ok = true\n" {
		t.Fatalf("app.go = %q, want updated content", string(got))
	}
}

func TestApplyWorkspaceDeltaInitFailsUnavailableOnDigestMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", artifactcap.MediaTypeWorkspaceDelta)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("corrupt"))
	}))
	defer server.Close()

	capFile := filepath.Join(t.TempDir(), "cap")
	if err := os.WriteFile(capFile, []byte("cap"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(applyDeltaArtifactAPIURLEnv, server.URL)
	t.Setenv(applyDeltaObjectDigestEnv, "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	t.Setenv(applyDeltaRequestDigestEnv, "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	t.Setenv(applyDeltaContentLengthEnv, "7")
	t.Setenv(applyDeltaCapabilityFileEnv, capFile)

	err := applyWorkspaceDeltaInit(context.Background(), []string{t.TempDir()})
	if err == nil {
		t.Fatal("expected error on digest mismatch")
	}
	if code := generalWorkerExitCode(err); code != 125 {
		t.Fatalf("generalWorkerExitCode() = %d, want 125", code)
	}
}

func TestRefreshWorkspaceGitIndexUsesLiteralPathspecs(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	if _, err := runDeltaGitCommand(ctx, repo, nil, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg*"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg-other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg*", "only.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg-other", "keep.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runDeltaGitCommand(ctx, repo, nil, "add", "."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	err := refreshWorkspaceGitIndex(ctx, repo, "pkg*", workspacedelta.ApplyResult{
		Deletions: []string{"pkg*/only.txt"},
	})
	if err == nil {
		t.Fatal("expected literal subpath pkg* with no remaining tracked files to fail despite pkg-other")
	}

	quotedName := `"fix.go"`
	if err := refreshWorkspaceGitIndex(ctx, repo, "", workspacedelta.ApplyResult{
		Upserts: []workspacedelta.AppliedIndexEntry{{
			Path:    quotedName,
			GitMode: "100644",
			Content: []byte("package fix\n"),
		}},
	}); err != nil {
		t.Fatalf("refreshWorkspaceGitIndex(quoted path) error = %v", err)
	}
	listed, err := runDeltaGitCommand(ctx, repo, nil, "ls-files", "-z")
	if err != nil {
		t.Fatalf("git ls-files -z: %v", err)
	}
	found := slices.Contains(strings.Split(listed, "\x00"), quotedName)
	if !found {
		t.Fatalf("expected literal quoted path %q in git index, got %q", quotedName, listed)
	}
}

func TestApplyWorkspaceDeltaInitRejectsSymlinkChainEscape(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "x", "y", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "x", "y", "secret.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := workspacedelta.CaptureContext(ctx, src, workspacedelta.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("x/y/a/../secret.txt", filepath.Join(src, "b")); err != nil {
		t.Fatal(err)
	}
	built, err := workspacedelta.BuildWithLimitsContext(
		ctx, before, src, workspacedelta.IntentWrite, workspacedelta.BuildLimits{},
	)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(built.Artifact)))
		w.Header().Set(artifactcap.ObjectDigestHeader, built.ArtifactDigest)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(built.Artifact)
	}))
	defer server.Close()
	capFile := filepath.Join(t.TempDir(), "cap")
	if err := os.WriteFile(capFile, []byte("cap-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(applyDeltaArtifactAPIURLEnv, server.URL)
	t.Setenv(applyDeltaObjectDigestEnv, built.ArtifactDigest)
	t.Setenv(applyDeltaRequestDigestEnv, "sha256:"+strings.Repeat("a", 64))
	t.Setenv(applyDeltaContentLengthEnv, strconv.Itoa(len(built.Artifact)))
	t.Setenv(applyDeltaCapabilityFileEnv, capFile)
	t.Setenv(applyDeltaRelativeRootEnv, "")

	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "secret.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(parent, "checkout")
	if err := os.MkdirAll(filepath.Join(dst, "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../..", filepath.Join(dst, "x", "y", "a")); err != nil {
		t.Fatal(err)
	}
	err = applyWorkspaceDeltaInit(ctx, []string{dst})
	if !errors.Is(err, errValidationDeltaUnavailable) || !errors.Is(err, workspacedelta.ErrUnsafeSymlink) {
		t.Fatalf("applyWorkspaceDeltaInit(symlink chain) error = %v, want an unavailable unsafe-symlink rejection", err)
	}
	if generalWorkerExitCode(err) != workerenv.RepositoryValidationUnavailableExitCode {
		t.Fatalf("exit code = %d, want the validation-unavailable exit code", generalWorkerExitCode(err))
	}
}
