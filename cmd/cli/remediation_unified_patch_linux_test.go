//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/api"
	pv "github.com/orka-agents/orka/internal/patchverification"
	"github.com/orka-agents/orka/internal/remediation"
	"github.com/orka-agents/orka/internal/remediation/contract"
	remediationservice "github.com/orka-agents/orka/internal/remediation/service"
	"github.com/orka-agents/orka/internal/remediation/source"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type cliFullCheckoutBackend struct {
	t          *testing.T
	objectsDir string
	workRoot   string
	store      *sqlite.Store
}

func (b *cliFullCheckoutBackend) CheckReady(context.Context) error { return nil }
func (b *cliFullCheckoutBackend) ConfigurationDigest() string {
	return pv.Digest([]byte("cli-full-checkout-config"))
}
func (b *cliFullCheckoutBackend) EvidenceScope() contract.EvidenceScope {
	return contract.SourceHarness
}
func (b *cliFullCheckoutBackend) Cancel(context.Context, contract.ExecutionReceipt) error { return nil }
func (b *cliFullCheckoutBackend) CleanupRun(context.Context, string) (bool, error) {
	return true, nil
}
func (b *cliFullCheckoutBackend) HasToolProfile(string) bool { return false }
func (b *cliFullCheckoutBackend) Recover(context.Context, contract.ExecutionRequest) (contract.ExecutionRecovery, error) {
	return contract.ExecutionRecovery{}, contract.ErrNotFound
}

func (b *cliFullCheckoutBackend) RequestDigest(req contract.ExecutionRequest) (string, error) {
	input, err := b.buildInput(req)
	if err != nil {
		return "", err
	}
	return pv.PreparationInputDigest(input)
}

func (b *cliFullCheckoutBackend) Resume(
	ctx context.Context, req contract.ExecutionRequest, receipt contract.ExecutionReceipt,
) (*pv.Record, error) {
	return b.Start(ctx, req, func(contract.ExecutionReceipt) error { return nil })
}

func (b *cliFullCheckoutBackend) Start(
	ctx context.Context, req contract.ExecutionRequest, accepted func(contract.ExecutionReceipt) error,
) (*pv.Record, error) {
	input, err := b.buildInput(req)
	if err != nil {
		return nil, err
	}
	input.TaskUID = "prepare-uid"
	digest, err := pv.PreparationInputDigest(input)
	if err != nil {
		return nil, err
	}
	if err := accepted(contract.ExecutionReceipt{
		Namespace: req.Namespace, TaskName: "prepare-" + req.ID, TaskUID: input.TaskUID, InputDigest: digest,
	}); err != nil {
		return nil, err
	}
	report, err := pv.PrepareFullCheckoutFromObjects(ctx, input, b.objectsDir, b.workRoot)
	require.NoError(b.t, err)
	delete(report.Manifest.Environment.Dependencies, pv.PreparationConfigurationKey)
	delete(report.Manifest.Environment.Dependencies, pv.PreparationPolicyKey)
	report.Manifest.Environment.Dependencies["orka.kubernetes.helper-image"] = "example/helper@" + pv.Digest([]byte("helper"))
	report.Manifest.Environment.Dependencies["orka.kubernetes.helper-image-id"] = pv.Digest([]byte("helper"))
	report.Manifest.Environment.Dependencies["orka.remediation.general-image"] = "example/general@" + pv.Digest([]byte("general"))
	report.Manifest.Environment.Dependencies["orka.remediation.general-image-id"] = pv.Digest([]byte("general"))
	binding, err := pv.NewRunBinding(report.Manifest, req.ID, "orig-"+req.ID, "patch-"+req.ID)
	require.NoError(b.t, err)
	if err := b.store.CreatePatchVerificationRun(ctx, report.Manifest, binding, report.Provenance); err != nil &&
		!errors.Is(err, pv.ErrConflict) {
		require.NoError(b.t, err)
	}
	now := time.Unix(1700000000, 0).UTC()
	sides := []struct {
		side   string
		taskID string
		tree   string
	}{
		{"original", binding.OriginalTaskID, report.Manifest.Sources.Original.Tree},
		{"patched", binding.PatchedTaskID, report.Manifest.Sources.Patched.Tree},
	}
	for _, s := range sides {
		for _, check := range report.Manifest.Checks {
			exp := check.Healthy
			if s.side == "original" && check.Kind == pv.Reproduction {
				exp = check.Failure
			}
			obs := pv.Observation{
				RunID: binding.RunID, AttemptID: binding.AttemptID, TaskID: s.taskID,
				ManifestDigest: binding.ManifestDigest, Side: s.side, CheckID: check.ID, SourceTree: s.tree,
				ImageID: report.Manifest.Environment.ImageID, ContainerID: "container-" + s.side + "-" + check.ID,
				JobUID: "job-" + s.side + "-" + check.ID, PodUID: "pod-" + s.side + "-" + check.ID, Origin: "runner",
				Executed: true, ExitCode: new(exp.ExitCode), StdoutDigest: pv.Digest([]byte(exp.Stdout)), StdoutBytes: len(exp.Stdout),
				StderrDigest: pv.Digest(nil), StartedAt: now, FinishedAt: now.Add(time.Second),
			}
			ev := pv.ExecutionEvidence{Observation: obs, Blobs: map[string][]byte{obs.StdoutDigest: []byte(exp.Stdout), obs.StderrDigest: nil}}
			if err := b.store.RecordPatchVerificationEvidence(ctx, binding, ev); err != nil && !errors.Is(err, pv.ErrConflict) {
				require.NoError(b.t, err)
			}
		}
	}
	rec, err := b.store.FinalizePatchVerificationRun(ctx, binding)
	require.NoError(b.t, err)
	return rec, nil
}

func (b *cliFullCheckoutBackend) buildInput(req contract.ExecutionRequest) (pv.PreparationInput, error) {
	reportDigest, err := pv.StableReportDigest(req.Problem, req.Checks.Scope)
	if err != nil {
		return pv.PreparationInput{}, err
	}
	deps := map[string]string{
		"orka.kubernetes.policy":       pv.KubernetesPolicyVersion,
		pv.FullCheckoutPolicyKey:       pv.FullCheckoutPolicy,
		pv.PreparationPolicyKey:        pv.PreparationPolicy,
		pv.PreparationConfigurationKey: pv.Digest([]byte("config")),
	}
	if req.EvidenceScope != "" {
		deps[contract.EvidenceScopeKey] = string(req.EvidenceScope)
	}
	return pv.PreparationInput{
		Version: pv.PreparationProtocolVersion, ID: req.ID, Namespace: req.Namespace,
		ParentTaskName: req.ParentTaskName, ParentTaskUID: req.ParentTaskUID, Patch: []byte(req.Patch),
		Manifest: pv.Manifest{
			Version: pv.SchemaVersion, Action: req.Action, Problem: req.Problem, ReportDigest: reportDigest,
			Scope: req.Checks.Scope, Gaps: req.Checks.Gaps, Files: req.Checks.Files, Checks: req.Checks.Checks,
			DeclaredChanges: req.DeclaredChanges, EarlierValidation: req.EarlierValidation,
			Sources: pv.Sources{
				Repository: req.Source.Repository,
				Original:   pv.SourceIdentity{Commit: req.Source.Commit, Tree: req.Source.Tree},
			},
			Environment: pv.Environment{
				Image: "example/tool@" + pv.Digest([]byte("tool")), ImageID: pv.Digest([]byte("tool")),
				Platform: "linux/amd64", Profile: pv.Offline,
				BuildCommand: req.Checks.BuildCommand, BuildTimeoutSeconds: req.Checks.BuildTimeoutSeconds,
				Requirements: req.Checks.Requirements, Services: req.Checks.Services,
				Dependencies: deps,
			},
		},
	}, nil
}

type cliStaticSource struct {
	commit string
	tree   string
}

func (s cliStaticSource) Resolve(_ context.Context, repo, ref string) (source.Target, error) {
	return source.Target{
		Repository: source.Repository{URL: repo, Owner: "example", Name: "synthetic", DefaultBranch: "main"},
		Ref:        ref, Commit: s.commit, Tree: s.tree,
	}, nil
}

func (s cliStaticSource) Inventory(context.Context, source.Target) ([]source.Entry, error) {
	return nil, errors.New("unexpected inventory call when --checks is supplied")
}

func (s cliStaticSource) Packet(_ context.Context, target source.Target, _ []string) (source.Packet, error) {
	return source.Packet{Target: target}, nil
}

func TestRemediationCLIToFullCheckoutExecutorAcceptsPlainUnifiedDiff(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repoDir
		cmd.Env = []string{
			"PATH=/usr/bin:/bin", "HOME=" + repoDir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet")
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "pkg/scalers"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "pkg/scalers/large.go"), []byte(strings.Repeat("package scalers\n", 40_000)), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "pkg/scalers/parser.go"), []byte("package scalers\nconst key = \"wrongKey\"\n"), 0600))
	runGit("add", ".")
	runGit("commit", "--quiet", "-m", "init")
	commit := runGit("rev-parse", "HEAD")
	tree := runGit("rev-parse", "HEAD^{tree}")

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sqlite.NewDB(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	sqlStore := sqlite.NewStore(db, dbPath)
	require.NoError(t, sqlStore.InitializePatchVerificationStore(t.Context()))

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, networkingv1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "remediation-agent", Namespace: "testing", UID: "agent-uid", Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Tools: []corev1alpha1.ToolReference{},
			Model: &corev1alpha1.ModelConfig{Provider: "openai", Name: "fixture"},
		},
	}
	var seq atomic.Int64
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent).
		WithGlobalResourceVersionCounter().
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1.Pod{}, &batchv1.Job{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(fmt.Sprintf("uid-%d", seq.Add(1))))
				}
				if obj.GetCreationTimestamp().Time.IsZero() {
					obj.SetCreationTimestamp(metav1.Now())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()

	backend := &cliFullCheckoutBackend{
		t: t, objectsDir: filepath.Join(repoDir, ".git", "objects"), workRoot: t.TempDir(), store: sqlStore,
	}
	coord, err := remediationservice.New(remediationservice.Config{
		Client: k8sClient, Reader: k8sClient, Namespace: "testing", AgentName: "remediation-agent",
		AIWorkerImage: "registry.example/ai-worker@sha256:" + strings.Repeat("3", 64),
		Results:       sqlStore, Backend: backend, PollInterval: time.Millisecond, RunTimeout: 30 * time.Second,
		Source: cliStaticSource{commit: commit, tree: tree},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- coord.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})
	handlers := api.NewHandlers(api.HandlersConfig{RemediationService: coord, KubeClient: clientset})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(api.UserInfoContextKey, &api.UserInfo{
			AuthType:  api.AuthTypeTokenReview,
			Username:  "system:serviceaccount:testing:caller",
			Namespace: "testing",
		})
		return c.Next()
	})
	app.Post("/api/v1/remediations", handlers.CreateRemediation)
	app.Get("/api/v1/remediations/:id", handlers.GetRemediation)
	app.Get("/api/v1/remediations/:id/patch", handlers.GetRemediationPatch)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		req := httptest.NewRequest(r.Method, "http://example.com"+r.URL.RequestURI(), bytes.NewReader(body))
		req.Header = r.Header.Clone()
		resp, testErr := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
		require.NoError(t, testErr)
		defer func() { _ = resp.Body.Close() }()
		respBody, readRespErr := io.ReadAll(resp.Body)
		require.NoError(t, readRespErr)
		for k, values := range resp.Header {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}))
	defer server.Close()

	directory := remediationTestDirectory(t)
	reportPath := remediationTestFile(t, directory, "report.json", remediationSyntheticReport)
	plainUnifiedPatch := "--- a/pkg/scalers/parser.go\t2026-01-01\n+++ b/pkg/scalers/parser.go\t2026-01-02\n" +
		"@@ -1,2 +1,2 @@\n package scalers\n-const key = \"wrongKey\"\n+const key = \"rightKey\"\n"
	patchPath := remediationTestFile(t, directory, "plain.patch", plainUnifiedPatch)
	checksProposal := remediation.CheckProposal{
		Scope: []string{"parser diagnostic"}, Gaps: []string{}, Requirements: []pv.EnvironmentRequirement{}, Services: []pv.Service{},
		Files: []remediation.ProposedFile{{Path: "run.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true}},
		Checks: []pv.Check{
			{ID: "repro", Kind: pv.Reproduction, Command: []string{"/checks/run.sh", "repro"}, Healthy: pv.Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: pv.Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 10},
			{ID: "ctrl", Kind: pv.Normal, Command: []string{"/checks/run.sh", "ctrl"}, Healthy: pv.Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: pv.Expectation{ExitCode: 1, Stdout: "fail\n"}, TimeoutSeconds: 10},
		},
	}
	checksRaw, err := json.Marshal(checksProposal)
	require.NoError(t, err)
	checksPath := remediationTestFile(t, directory, "checks.json", string(checksRaw))
	tokenPath := remediationTestFile(t, directory, "token", "synthetic-private-token\n")

	_, _, err = remediationCLI(t, "start", "--input", reportPath, "--patch", patchPath, "--checks", checksPath,
		"--request-id", "plain-unified-e2e", "--server", server.URL, "--namespace", "testing", "--token-file", tokenPath)
	require.NoError(t, err)

	var finalStatus contract.Status
	require.Eventually(t, func() bool {
		out, _, statusErr := remediationCLI(t, "status", "plain-unified-e2e",
			"--server", server.URL, "--namespace", "testing", "--token-file", tokenPath)
		if statusErr != nil {
			return false
		}
		if json.Unmarshal([]byte(strings.TrimSpace(out)), &finalStatus) != nil {
			return false
		}
		return contract.TerminalPhase(finalStatus.Phase)
	}, 15*time.Second, 20*time.Millisecond)
	require.Equal(t, contract.PhaseSucceeded, finalStatus.Phase, "reason=%s", finalStatus.Reason)
	require.Equal(t, contract.OutcomeVerified, finalStatus.Outcome)

	svcStatus, err := coord.Get(t.Context(), "testing", "plain-unified-e2e")
	require.NoError(t, err)
	require.True(t, svcStatus.PatchReady)

	downloadedPath := filepath.Join(directory, "downloaded.patch")
	_, _, err = remediationCLI(t, "download", "plain-unified-e2e", "--output", downloadedPath,
		"--server", server.URL, "--namespace", "testing", "--token-file", tokenPath)
	require.NoError(t, err)
	downloadedBytes, err := os.ReadFile(downloadedPath)
	require.NoError(t, err)
	require.Equal(t, plainUnifiedPatch, string(downloadedBytes))
}
