//go:build linux

package patchverification

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/workspacedelta"
	"github.com/stretchr/testify/require"
)

func TestFullCheckoutPreparationHandlesLargeRepoAndAppliesWorkspaceDelta(t *testing.T) {
	repository := t.TempDir()
	sourceFixtureGit(t, repository, nil, "init", "--quiet")
	largePayload := strings.Repeat("package scalers\n", 40_000)
	require.Greater(t, len(largePayload), MaxPublicSourceArchiveBytes)
	sourceFixtureWrite(t, filepath.Join(repository, "pkg/scalers/large.go"), largePayload, 0600)
	sourceFixtureWrite(t, filepath.Join(repository, "pkg/scalers/parser.go"), "package scalers\nconst key = \"wrongKey\"\n", 0600)
	sourceFixtureGit(t, repository, nil, "add", ".")
	sourceFixtureGit(t, repository, nil, "commit", "--quiet", "-m", "initial large repo")
	commit := strings.TrimSpace(string(sourceFixtureGit(t, repository, nil, "rev-parse", "HEAD")))
	tree := strings.TrimSpace(string(sourceFixtureGit(t, repository, nil, "rev-parse", "HEAD^{tree}")))

	buildFile := FrozenFile{Path: "build.sh", Content: []byte("#!/bin/sh\necho built > /work/shared/status\n"), Executable: true}
	buildFile.Digest = Digest(buildFile.Content)
	runFile := FrozenFile{Path: "run.sh", Content: []byte("#!/bin/sh\nexec /work/shared/pkg.test \"$@\"\n"), Executable: true}
	runFile.Digest = Digest(runFile.Content)

	patch := []byte("diff --git a/pkg/scalers/parser.go b/pkg/scalers/parser.go\n--- a/pkg/scalers/parser.go\n+++ b/pkg/scalers/parser.go\n@@ -1,2 +1,2 @@\n package scalers\n-const key = \"wrongKey\"\n+const key = \"rightKey\"\n")
	input := PreparationInput{
		Version: PreparationProtocolVersion, ID: "full-checkout-run", Namespace: "default",
		ParentTaskName: "parent", ParentTaskUID: "parent-uid", TaskUID: "prepare-uid",
		Patch: patch,
		Manifest: Manifest{
			Version: SchemaVersion, Action: VerifyPatch, Problem: "wrong diagnostic key",
			Scope:           []string{"azure monitor diagnostic key and controls"},
			DeclaredChanges: []DeclaredChange{{Kind: "source", Paths: []string{"pkg/scalers/parser.go"}, Description: "fix diagnostic key"}},
			Files:           []FrozenFile{buildFile, runFile},
			Sources: Sources{
				Repository: "https://github.com/example/keda",
				Original:   SourceIdentity{Commit: commit, Tree: tree},
			},
			Environment: Environment{
				Image: "example/tool@" + Digest(nil), ImageID: Digest(nil), Platform: "linux/amd64",
				Profile:             Offline,
				BuildCommand:        []string{"/checks/build.sh"},
				BuildTimeoutSeconds: 120,
				Dependencies: map[string]string{
					"orka.kubernetes.policy":    KubernetesPolicyVersion,
					FullCheckoutPolicyKey:       FullCheckoutPolicy,
					PreparationPolicyKey:        PreparationPolicy,
					PreparationConfigurationKey: Digest([]byte("operator-config")),
				},
			},
			Checks: []Check{
				{
					ID: "repro", Kind: Reproduction, Command: []string{"/checks/run.sh", "repro"},
					Healthy:        Expectation{ExitCode: 0, Stdout: "rightKey\n"},
					Failure:        Expectation{ExitCode: 1, Stdout: "wrongKey\n"},
					TimeoutSeconds: 15,
				},
				{
					ID: "control", Kind: Normal, Command: []string{"/checks/run.sh", "control"},
					Healthy:        Expectation{ExitCode: 0, Stdout: "ok\n"},
					Failure:        Expectation{ExitCode: 1, Stdout: "broken\n"},
					TimeoutSeconds: 15,
				},
			},
		},
	}
	var err error
	input.Manifest.ReportDigest, err = StableReportDigest(input.Manifest.Problem, input.Manifest.Scope)
	require.NoError(t, err)
	require.NoError(t, ValidatePreparationInput(input))

	git := sourceTestGit(t, "sha1")
	importedTree, err := git.importCommit(t.Context(), filepath.Join(repository, ".git", "objects"), commit)
	require.NoError(t, err)
	require.Equal(t, tree, importedTree)

	_, err = git.archiveLimit(t.Context(), tree, MaxPublicSourceArchiveBytes)
	require.Error(t, err)

	workRoot := t.TempDir()
	report, err := prepareFullCheckoutReport(t.Context(), git, input, workRoot, tree)
	require.NoError(t, err)
	require.NoError(t, ValidatePreparationReport(input, *report))
	require.NotNil(t, report.Manifest.ApplicationSourceMetadata)
	require.Greater(t, report.Manifest.ApplicationSourceMetadata.Original.ArchiveBytes, int64(MaxPublicSourceArchiveBytes))
	require.NotEmpty(t, report.Manifest.Sources.DeltaDigest)
	require.NotContains(t, report.Provenance, report.Manifest.Sources.Original.ArchiveDigest)
	require.NotContains(t, report.Provenance, report.Manifest.Sources.Patched.ArchiveDigest)
	encodedReport, err := json.Marshal(report)
	require.NoError(t, err)
	require.Less(t, len(encodedReport), 16<<10)

	deltaBytes := report.Provenance[report.Manifest.Sources.DeltaDigest]
	require.NotEmpty(t, deltaBytes)

	stageDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(stageDir, "pkg/scalers"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(stageDir, "pkg/scalers/large.go"), []byte(largePayload), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(stageDir, "pkg/scalers/parser.go"), []byte("package scalers\nconst key = \"wrongKey\"\n"), 0644))

	origTree, err := applicationDirectoryTree(t.Context(), stageDir, 40)
	require.NoError(t, err)
	require.Equal(t, tree, origTree)

	_, err = workspacedelta.ApplyToDirectoryWithResult(stageDir, deltaBytes, workspacedelta.ApplyOptions{
		ExpectedDigest: report.Manifest.Sources.DeltaDigest,
		MaxBytes:       MaxPreparationDeltaBytes,
	})
	require.NoError(t, err)
	patchedTree, err := applicationDirectoryTree(t.Context(), stageDir, 40)
	require.NoError(t, err)
	require.Equal(t, report.Manifest.Sources.Patched.Tree, patchedTree)
}

func TestFullCheckoutSupportsTrackedSymlinksGitlinksAndLargeManifestDeltas(t *testing.T) {
	largeManifest := "apiVersion: admissionregistration.k8s.io/v1\nrules:\n  - resources: [\"namespaces\"]\n" +
		strings.Repeat("# padding-line-for-staged-manifest-exceeding-256kib\n", 8000)
	require.Greater(t, len(largeManifest), 350<<10)

	repo := t.TempDir()
	sourceFixtureGit(t, repo, nil, "init", "--quiet")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("# instructions\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".github"), 0755))
	require.NoError(t, os.Symlink("../AGENTS.md", filepath.Join(repo, ".github/copilot-instructions.md")))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "manifest_staging/deploy"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "manifest_staging/deploy/gatekeeper.yaml"), []byte(largeManifest), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitmodules"), []byte("[submodule \"ext\"]\n\tpath = ext\n\turl = https://example.com/ext.git\n"), 0644))
	sourceFixtureGit(t, repo, nil, "add", ".")
	sourceFixtureGit(t, repo, nil, "commit", "--quiet", "-m", "initial")
	baseOID := strings.TrimSpace(string(sourceFixtureGit(t, repo, nil, "rev-parse", "HEAD")))
	sourceFixtureGit(t, repo, nil, "update-index", "--add", "--cacheinfo", "160000,"+baseOID+",ext")
	sourceFixtureGit(t, repo, nil, "commit", "--quiet", "-m", "add submodule")
	commit := strings.TrimSpace(string(sourceFixtureGit(t, repo, nil, "rev-parse", "HEAD")))
	tree := strings.TrimSpace(string(sourceFixtureGit(t, repo, nil, "rev-parse", "HEAD^{tree}")))

	patch := []byte("diff --git a/manifest_staging/deploy/gatekeeper.yaml b/manifest_staging/deploy/gatekeeper.yaml\n" +
		"--- a/manifest_staging/deploy/gatekeeper.yaml\n" +
		"+++ b/manifest_staging/deploy/gatekeeper.yaml\n" +
		"@@ -1,4 +1,4 @@\n" +
		" apiVersion: admissionregistration.k8s.io/v1\n" +
		" rules:\n" +
		"-  - resources: [\"namespaces\"]\n" +
		"+  - resources: [\"namespaces\", \"namespaces/status\", \"namespaces/finalize\"]\n" +
		" # padding-line-for-staged-manifest-exceeding-256kib\n")

	checkScript := FrozenFile{Path: "run.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Executable: true}
	checkScript.Digest = Digest(checkScript.Content)
	input := PreparationInput{
		Version: PreparationProtocolVersion, ID: "gk-symlink-delta", Namespace: "default",
		ParentTaskName: "parent", ParentTaskUID: "parent-uid", TaskUID: "prep-uid",
		Patch: patch,
		Manifest: Manifest{
			Version: SchemaVersion, Action: VerifyPatch, Problem: "webhook rule scope",
			Scope:           []string{"namespaces subresources"},
			DeclaredChanges: []DeclaredChange{{Kind: "source", Paths: []string{"manifest_staging/deploy/gatekeeper.yaml"}, Description: "add subresources"}},
			Files:           []FrozenFile{checkScript},
			Sources:         Sources{Repository: "https://github.com/example/gatekeeper", Original: SourceIdentity{Commit: commit, Tree: tree}},
			Environment: Environment{
				Image: "example/tool@" + Digest(nil), ImageID: Digest(nil), Platform: "linux/amd64", Profile: Offline,
				Dependencies: map[string]string{
					"orka.kubernetes.policy":    KubernetesPolicyVersion,
					FullCheckoutPolicyKey:       FullCheckoutPolicy,
					PreparationPolicyKey:        PreparationPolicy,
					PreparationConfigurationKey: Digest([]byte("authority")),
				},
			},
			Checks: []Check{
				{ID: "repro", Kind: Reproduction, Command: []string{"/checks/run.sh"}, Healthy: Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 15},
				{ID: "ctrl", Kind: Normal, Command: []string{"/checks/run.sh"}, Healthy: Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 15},
			},
		},
	}
	var err error
	input.Manifest.ReportDigest, err = StableReportDigest(input.Manifest.Problem, input.Manifest.Scope)
	require.NoError(t, err)

	git := sourceTestGit(t, "sha1")
	_, err = git.run(t.Context(), nil, 4096, "-c", "protocol.file.allow=always", "fetch", "--quiet", "--depth=1", repo, commit)
	require.NoError(t, err)

	report, err := prepareFullCheckoutReport(t.Context(), git, input, t.TempDir(), tree)
	if err != nil {
		if diag, ok := err.(*preparationDiagnosticError); ok {
			t.Fatalf("prepareFullCheckoutReport stage=%s category=%s reason=%s cause=%v", diag.diagnostic.Stage, diag.diagnostic.Category, diag.diagnostic.Reason, diag.cause)
		}
		t.Fatal(err)
	}
	require.NoError(t, ValidatePreparationReport(input, *report))
	deltaBytes := report.Provenance[report.Manifest.Sources.DeltaDigest]
	require.Greater(t, len(deltaBytes), 350<<10)

	entries, err := fullCheckoutTreeEntries(t.Context(), git, tree)
	require.NoError(t, err)
	destDir := t.TempDir()
	require.NoError(t, writeFullCheckoutEntries(t.Context(), git, entries, destDir))
	target, err := os.Readlink(filepath.Join(destDir, ".github/copilot-instructions.md"))
	require.NoError(t, err)
	require.Equal(t, "../AGENTS.md", target)
	_, err = os.Lstat(filepath.Join(destDir, ".gitmodules"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Lstat(filepath.Join(destDir, "ext"))
	require.True(t, os.IsNotExist(err))

	_, err = workspacedelta.ApplyToDirectoryWithResult(destDir, deltaBytes, workspacedelta.ApplyOptions{
		ExpectedDigest: report.Manifest.Sources.DeltaDigest,
		MaxBytes:       MaxPreparationDeltaBytes,
	})
	require.NoError(t, err)
	require.NoError(t, sealAndVerifySideCheckout(t.Context(), destDir, SideCheckoutInput{
		ExpectedTree:     report.Manifest.Sources.Patched.Tree,
		ExpectedMetadata: *report.Manifest.ApplicationSourceMetadata.Patched,
	}))

	require.Error(t, validateRelativeSymlinkTarget(".github/escape", "../../outside"))
}

func TestFullCheckoutPreparationSupportsBoundedUnifiedDiffWithoutGitHeader(t *testing.T) {
	repository := t.TempDir()
	sourceFixtureGit(t, repository, nil, "init", "--quiet")
	largePayload := strings.Repeat("package scalers\n", 40_000)
	sourceFixtureWrite(t, filepath.Join(repository, "pkg/scalers/large.go"), largePayload, 0600)
	sourceFixtureWrite(t, filepath.Join(repository, "pkg/scalers/parser.go"), "package scalers\n-- wrongKey\nconst key = \"wrongKey\"\n", 0600)
	sourceFixtureGit(t, repository, nil, "add", ".")
	sourceFixtureGit(t, repository, nil, "commit", "--quiet", "-m", "initial")
	commit := strings.TrimSpace(string(sourceFixtureGit(t, repository, nil, "rev-parse", "HEAD")))
	tree := strings.TrimSpace(string(sourceFixtureGit(t, repository, nil, "rev-parse", "HEAD^{tree}")))

	runFile := FrozenFile{Path: "run.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Executable: true}
	runFile.Digest = Digest(runFile.Content)

	for name, patch := range map[string]string{
		"plain-unified-with-timestamps": "--- a/pkg/scalers/parser.go\t2026-01-01\n+++ b/pkg/scalers/parser.go\t2026-01-02\n" +
			"@@ -1,3 +1,3 @@\n package scalers\n--- wrongKey\n+++ rightKey\n-const key = \"wrongKey\"\n+const key = \"rightKey\"\n",
		"plain-unified-without-prefix": "--- pkg/scalers/parser.go\n+++ pkg/scalers/parser.go\n" +
			"@@ -1,3 +1,3 @@\n package scalers\n--- wrongKey\n+++ rightKey\n-const key = \"wrongKey\"\n+const key = \"rightKey\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, []string{"pkg/scalers/parser.go", "pkg/scalers/parser.go"}, PatchReferencedPaths(patch))
			input := PreparationInput{
				Version: PreparationProtocolVersion, ID: "unified-run", Namespace: "default",
				ParentTaskName: "parent", ParentTaskUID: "parent-uid", TaskUID: "prepare-uid",
				Patch: []byte(patch),
				Manifest: Manifest{
					Version: SchemaVersion, Action: VerifyPatch, Problem: "wrong key",
					Scope:           []string{"parser diagnostic"},
					DeclaredChanges: []DeclaredChange{{Kind: "source", Paths: []string{"pkg/scalers/parser.go"}, Description: "fix key"}},
					Files:           []FrozenFile{runFile},
					Sources:         Sources{Repository: "https://github.com/example/keda", Original: SourceIdentity{Commit: commit, Tree: tree}},
					Environment: Environment{
						Image: "example/tool@" + Digest(nil), ImageID: Digest(nil), Platform: "linux/amd64", Profile: Offline,
						Dependencies: map[string]string{
							"orka.kubernetes.policy":    KubernetesPolicyVersion,
							FullCheckoutPolicyKey:       FullCheckoutPolicy,
							PreparationPolicyKey:        PreparationPolicy,
							PreparationConfigurationKey: Digest([]byte("authority")),
						},
					},
					Checks: []Check{
						{ID: "repro", Kind: Reproduction, Command: []string{"/checks/run.sh"}, Healthy: Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 10},
						{ID: "ctrl", Kind: Normal, Command: []string{"/checks/run.sh"}, Healthy: Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 10},
					},
				},
			}
			var err error
			input.Manifest.ReportDigest, err = StableReportDigest(input.Manifest.Problem, input.Manifest.Scope)
			require.NoError(t, err)

			report, err := PrepareFullCheckoutFromObjects(t.Context(), input, filepath.Join(repository, ".git", "objects"), t.TempDir())
			require.NoError(t, err)
			require.NoError(t, ValidatePreparationReport(input, *report))
			require.Equal(t, Digest([]byte(patch)), report.Manifest.Sources.PatchDigest)

			stageDir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(stageDir, "pkg/scalers"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(stageDir, "pkg/scalers/large.go"), []byte(largePayload), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(stageDir, "pkg/scalers/parser.go"), []byte("package scalers\n-- wrongKey\nconst key = \"wrongKey\"\n"), 0644))
			_, err = workspacedelta.ApplyToDirectoryWithResult(stageDir, report.Provenance[report.Manifest.Sources.DeltaDigest], workspacedelta.ApplyOptions{
				ExpectedDigest: report.Manifest.Sources.DeltaDigest, MaxBytes: MaxPreparationDeltaBytes,
			})
			require.NoError(t, err)
			patchedContent, err := os.ReadFile(filepath.Join(stageDir, "pkg/scalers/parser.go"))
			require.NoError(t, err)
			require.Equal(t, "package scalers\n++ rightKey\nconst key = \"rightKey\"\n", string(patchedContent))
		})
	}

	var overLimit strings.Builder
	for i := range 1025 {
		overLimit.WriteString("--- a/f")
		overLimit.WriteString(strings.Repeat("x", 1))
		overLimit.WriteString(string(rune('0' + (i % 10))))
		overLimit.WriteString("\n+++ b/f")
		overLimit.WriteString(strings.Repeat("x", 1))
		overLimit.WriteString(string(rune('0' + (i % 10))))
		overLimit.WriteString("\n@@ -1 +1 @@\n-old\n+new\n")
	}
	_, err := NormalizeApplicationPatch([]byte(overLimit.String()))
	require.ErrorIs(t, err, ErrLimit)
}

func TestCompilerOrSetupFailureNeverClassifiesAsReproduced(t *testing.T) {
	manifest := Manifest{
		Version: SchemaVersion, Action: ValidateReport, Problem: "compiler error must be UnableToValidate",
		Scope: []string{"reproduction and control"},
		Sources: Sources{
			Repository: "https://github.com/example/keda",
			Original:   SourceIdentity{Commit: strings.Repeat("a", 40), Tree: strings.Repeat("b", 40), ArchiveDigest: Digest([]byte("orig"))},
		},
		Environment: Environment{
			Image: "example/tool@" + Digest(nil), ImageID: Digest(nil), Platform: "linux/amd64", Profile: Offline,
			Dependencies: map[string]string{"orka.kubernetes.policy": KubernetesPolicyVersion},
		},
		Checks: []Check{{
			ID: "repro", Kind: Reproduction, Command: []string{"/checks/run.sh"},
			Healthy:        Expectation{ExitCode: 0, Stdout: "ok\n"},
			Failure:        Expectation{ExitCode: 1, Stdout: "bug\n"},
			TimeoutSeconds: 10,
		}},
	}
	var err error
	manifest.ReportDigest, err = StableReportDigest(manifest.Problem, manifest.Scope)
	require.NoError(t, err)
	binding, err := NewRunBinding(manifest, "attempt-1", "task-orig", "")
	require.NoError(t, err)
	now := time.Now().UTC()
	for _, tc := range []struct {
		name       string
		exitCode   int
		setupError string
	}{
		{name: "build command setup error", exitCode: 0, setupError: "side build command exited with a non-zero status"},
		{name: "compiler exit 125", exitCode: 125, setupError: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := Observation{
				RunID: binding.RunID, AttemptID: binding.AttemptID, TaskID: binding.OriginalTaskID,
				ManifestDigest: binding.ManifestDigest, Side: Original, CheckID: "repro",
				SourceTree: manifest.Sources.Original.Tree, ImageID: manifest.Environment.ImageID,
				ContainerID: "c1", Origin: "runner", StartedAt: now, FinishedAt: now.Add(time.Second),
				Executed: tc.setupError == "", ExitCode: new(tc.exitCode), SetupError: tc.setupError,
				StdoutDigest: Digest(nil), StderrDigest: Digest([]byte("compile error")), StderrBytes: len("compile error"),
			}
			assessment := Evaluate(manifest, binding, []Observation{obs})
			require.Equal(t, UnableToValidate, assessment.Conclusion)
			require.NotEqual(t, Reproduced, assessment.Conclusion)
		})
	}
}
