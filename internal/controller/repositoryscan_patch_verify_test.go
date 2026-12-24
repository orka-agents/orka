/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const testPatchVerificationImage = "ghcr.io/example/patch-verify@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func saveVerificationOutput(t *testing.T, results store.ResultStore, task *corev1alpha1.Task, output string) {
	t.Helper()
	if err := results.SaveResult(t.Context(), task.Namespace, task.Name, []byte(output)); err != nil {
		t.Fatal(err)
	}
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
}

func TestIngestPatchTaskControllerVerificationFailBeforePass(t *testing.T) {
	ctx := context.Background()
	var seenToken string
	file := repositoryScanCommitFileResponse{
		Filename:  "app.py",
		Status:    "modified",
		Additions: 1,
		Deletions: 1,
		Patch:     "@@ -1 +1 @@\n-unsafe()\n+safe()",
	}
	server, pr := newPatchCommitServerWithPullRequest(t, []repositoryScanCommitFileResponse{file}, &seenToken)
	pr.commitDiff = testPatchFullDiff
	fixture := patchFixtureWithForgeSecret(t, "verify-fail-pass", server, true)
	fixture.scan.Spec.PublicationReadCredentialRef = &corev1.LocalObjectReference{Name: "pub-read-secret"}
	fixture.scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:                 testPatchVerificationImage,
		Command:               "pytest tests/test_security.py",
		RequireFailBeforePass: true,
	}
	fixture.finding.CommitSHA = strings.Repeat("c", 40)
	if err := fixture.store.UpsertFinding(ctx, fixture.finding); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.SaveResult(ctx, fixture.proposal.Namespace, fixture.proposal.TaskName, repositoryScanPatchResultEnvelope(fixture, []string{"app.py"})); err != nil {
		t.Fatal(err)
	}
	task := patchTaskForFixture(fixture, true)

	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhasePending, findingStatePatchPending)

	sourceBaselineSHA := strings.Repeat("1", 40)
	baseTaskName := patchVerifyTaskName(
		fixture.scan.Name,
		fixture.finding.ID,
		task.Name,
		patchVerifyPhaseBase,
		sourceBaselineSHA,
		fixture.scan.Spec.PatchVerification.Image,
		fixture.scan.Spec.PatchVerification.Command,
		patchVerifyTimeout,
	)
	baseTask := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: baseTaskName}, baseTask); err != nil {
		t.Fatalf("expected base verification task %s: %v", baseTaskName, err)
	}
	if baseTask.Spec.Type != corev1alpha1.TaskTypeContainer || baseTask.Spec.Image != testPatchVerificationImage {
		t.Fatalf("unexpected base verification task spec: %#v", baseTask.Spec)
	}
	if baseTask.Spec.Workspace == nil || baseTask.Spec.Workspace.Ref != sourceBaselineSHA {
		t.Fatalf("base verification workspace ref = %#v, want %q", baseTask.Spec.Workspace, sourceBaselineSHA)
	}
	if baseTask.Labels[labels.LabelSecurityStage] != security.StagePatchVerify {
		t.Fatalf("base verification stage label = %q, want %q", baseTask.Labels[labels.LabelSecurityStage], security.StagePatchVerify)
	}

	baseTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	baseTask.Status.Message = "job failed: container exited with code 1 (reason=Error)"
	saveVerificationOutput(t, fixture.store, baseTask, "1 failed in 0.01s")
	if err := fixture.reconciler.Update(ctx, baseTask); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhasePending, findingStatePatchPending)

	patchedTaskName := patchVerifyTaskName(
		fixture.scan.Name,
		fixture.finding.ID,
		task.Name,
		patchVerifyPhasePatched,
		strings.Repeat("b", 40),
		fixture.scan.Spec.PatchVerification.Image,
		fixture.scan.Spec.PatchVerification.Command,
		patchVerifyTimeout,
	)
	patchedTask := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: patchedTaskName}, patchedTask); err != nil {
		t.Fatalf("expected patched verification task %s: %v", patchedTaskName, err)
	}
	if patchedTask.Spec.Workspace == nil || patchedTask.Spec.Workspace.Ref == "" {
		t.Fatalf("patched verification workspace missing commit pin: %#v", patchedTask.Spec.Workspace)
	}
	if patchedTask.Spec.Workspace.ReadCredentialRef == nil || patchedTask.Spec.Workspace.ReadCredentialRef.Name != fixture.scan.Spec.PublicationReadCredentialRef.Name {
		t.Fatalf("patched verification readCredentialRef = %#v, want %q", patchedTask.Spec.Workspace.ReadCredentialRef, fixture.scan.Spec.PublicationReadCredentialRef.Name)
	}
	patchedTask.Spec = taskSpecWithServerDefaults(patchedTask.Spec)
	desiredPatched := buildDesiredPatchVerifyTask(fixture.scan, task, fixture.finding, patchVerifyPhasePatched, strings.Repeat("b", 40), fixture.scan.Spec.PatchVerification.Image, fixture.scan.Spec.PatchVerification.Command, patchVerifyTimeout, true)
	if !patchVerifyTaskMatchesDesired(fixture.scan, patchedTask, desiredPatched) {
		t.Fatal("expected patchVerifyTaskMatchesDesired to accept server-defaulted task spec")
	}
	tampered := patchedTask.DeepCopy()
	tampered.Spec.Env = []corev1.EnvVar{{Name: "GOFLAGS", Value: "-run=^$"}}
	if patchVerifyTaskMatchesDesired(fixture.scan, tampered, desiredPatched) {
		t.Fatal("expected patchVerifyTaskMatchesDesired to reject unexpected Spec.Env")
	}

	patchedTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	saveVerificationOutput(t, fixture.store, patchedTask, "1 passed in 0.01s")
	if err := fixture.reconciler.Update(ctx, patchedTask); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, patchProposalStatusPROpened, findingStatePROpen)

	_, summaryName := patchArtifactNames(fixture.finding.ID)
	data, _, err := fixture.store.GetArtifact(ctx, store.ArtifactKey{
		Owner:    store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)},
		Filename: controllerVerificationArtifactName(summaryName),
	})
	if err != nil {
		t.Fatalf("load controller verification artifact: %v", err)
	}
	var verification security.PatchControllerVerification
	if err := json.Unmarshal(data, &verification); err != nil {
		t.Fatalf("unmarshal controller verification: %v", err)
	}
	if verification.Status != patchVerifyStatusVerify || !verification.RequireFailBeforePass {
		t.Fatalf("unexpected controller verification artifact: %#v", verification)
	}
	if pr.patched == nil || !strings.Contains(pr.body, "Controller-verified fix (fail->pass)") {
		t.Fatalf("PR body missing controller verification disclosure:\n%s", pr.body)
	}
}

func TestIngestPatchTaskControllerVerificationRejectsBasePass(t *testing.T) {
	ctx := context.Background()
	var seenToken string
	file := repositoryScanCommitFileResponse{
		Filename:  "app.py",
		Status:    "modified",
		Additions: 1,
		Deletions: 1,
		Patch:     "@@ -1 +1 @@\n-unsafe()\n+safe()",
	}
	server, pr := newPatchCommitServerWithPullRequest(t, []repositoryScanCommitFileResponse{file}, &seenToken)
	pr.commitDiff = testPatchFullDiff
	fixture := patchFixtureWithForgeSecret(t, "verify-base-pass", server, true)
	fixture.scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:                 testPatchVerificationImage,
		Command:               "pytest tests/test_security.py",
		RequireFailBeforePass: true,
	}
	fixture.finding.CommitSHA = strings.Repeat("b", 40)
	if err := fixture.store.UpsertFinding(ctx, fixture.finding); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.SaveResult(ctx, fixture.proposal.Namespace, fixture.proposal.TaskName, repositoryScanPatchResultEnvelope(fixture, []string{"app.py"})); err != nil {
		t.Fatal(err)
	}
	task := patchTaskForFixture(fixture, true)

	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	baseTaskName := patchVerifyTaskName(
		fixture.scan.Name,
		fixture.finding.ID,
		task.Name,
		patchVerifyPhaseBase,
		strings.Repeat("1", 40),
		fixture.scan.Spec.PatchVerification.Image,
		fixture.scan.Spec.PatchVerification.Command,
		patchVerifyTimeout,
	)
	baseTask := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: baseTaskName}, baseTask); err != nil {
		t.Fatal(err)
	}
	baseTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	saveVerificationOutput(t, fixture.store, baseTask, "1 passed in 0.01s")
	if err := fixture.reconciler.Update(ctx, baseTask); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhaseFailed, findingStateOpen)
}

func TestIngestPatchTaskControllerVerificationRejectsBaseOrchestrationFailure(t *testing.T) {
	ctx := context.Background()
	var seenToken string
	file := repositoryScanCommitFileResponse{
		Filename:  "app.py",
		Status:    "modified",
		Additions: 1,
		Deletions: 1,
		Patch:     "@@ -1 +1 @@\n-unsafe()\n+safe()",
	}
	server, pr := newPatchCommitServerWithPullRequest(t, []repositoryScanCommitFileResponse{file}, &seenToken)
	pr.commitDiff = testPatchFullDiff
	fixture := patchFixtureWithForgeSecret(t, "verify-base-infra-fail", server, true)
	fixture.scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:                 testPatchVerificationImage,
		Command:               "pytest tests/test_security.py",
		RequireFailBeforePass: true,
	}
	fixture.finding.CommitSHA = strings.Repeat("b", 40)
	if err := fixture.store.UpsertFinding(ctx, fixture.finding); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.SaveResult(ctx, fixture.proposal.Namespace, fixture.proposal.TaskName, repositoryScanPatchResultEnvelope(fixture, []string{"app.py"})); err != nil {
		t.Fatal(err)
	}
	task := patchTaskForFixture(fixture, true)

	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	baseTaskName := patchVerifyTaskName(
		fixture.scan.Name,
		fixture.finding.ID,
		task.Name,
		patchVerifyPhaseBase,
		strings.Repeat("1", 40),
		fixture.scan.Spec.PatchVerification.Image,
		fixture.scan.Spec.PatchVerification.Command,
		patchVerifyTimeout,
	)
	baseTask := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: baseTaskName}, baseTask); err != nil {
		t.Fatal(err)
	}
	baseTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	baseTask.Status.Message = "job failed: container exited with code 143 (reason=Error)"
	if err := fixture.reconciler.Update(ctx, baseTask); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhaseFailed, findingStateOpen)
}

func TestIngestPatchTaskControllerVerificationFailsClosedOnInvalidSpecAndForeignTask(t *testing.T) {
	ctx := context.Background()
	var seenToken string
	file := repositoryScanCommitFileResponse{
		Filename:  "app.py",
		Status:    "modified",
		Additions: 1,
		Deletions: 1,
		Patch:     "@@ -1 +1 @@\n-unsafe()\n+safe()",
	}
	server, pr := newPatchCommitServerWithPullRequest(t, []repositoryScanCommitFileResponse{file}, &seenToken)
	pr.commitDiff = testPatchFullDiff
	fixture := patchFixtureWithForgeSecret(t, "verify-invalid-spec", server, true)
	fixture.scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:   testPatchVerificationImage,
		Command: "   ",
	}
	if err := fixture.store.SaveResult(ctx, fixture.proposal.Namespace, fixture.proposal.TaskName, repositoryScanPatchResultEnvelope(fixture, []string{"app.py"})); err != nil {
		t.Fatal(err)
	}
	task := patchTaskForFixture(fixture, true)
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhaseFailed, findingStateOpen)
}

func TestRepositoryScanPatchVerifyJobAndConfinementLifecycle(t *testing.T) {
	ctx := context.Background()
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-confinement",
			Namespace: "default",
			UID:       types.UID("scan-confinement-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image:   testPatchVerificationImage,
				Command: "go test ./...",
			},
		},
	}
	patchTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "patch-task-1", Namespace: "default"},
	}
	finding := &store.Finding{ID: "fnd-1", ScanRunID: "scan-run-1"}
	task := buildDesiredPatchVerifyTask(scan, patchTask, finding, patchVerifyPhasePatched, strings.Repeat("a", 40), scan.Spec.PatchVerification.Image, scan.Spec.PatchVerification.Command, patchVerifyTimeout, true)
	task.UID = types.UID("patch-verify-task-uid")
	task.Annotations[labels.AnnotationTransactionTokenSecret] = "injected-token-secret"

	builder := setupJobBuilder()
	job, err := builder.Build(ctx, task, nil, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 3 {
		t.Fatalf("init containers = %#v, want workspace preparation, network probe, and network gate", job.Spec.Template.Spec.InitContainers)
	}
	if job.Spec.Template.Spec.InitContainers[0].Name != workspacePreparationInitContainerName ||
		job.Spec.Template.Spec.InitContainers[1].Name != repositoryMonitorValidationNetworkProbeContainer ||
		job.Spec.Template.Spec.InitContainers[2].Name != repositoryMonitorValidationNetworkGateContainer {
		t.Fatalf("init container order = %q, %q, %q",
			job.Spec.Template.Spec.InitContainers[0].Name,
			job.Spec.Template.Spec.InitContainers[1].Name,
			job.Spec.Template.Spec.InitContainers[2].Name,
		)
	}
	worker := job.Spec.Template.Spec.Containers[0]
	if len(worker.Command) != 1 || !strings.HasSuffix(worker.Command[0], "/"+repositoryMonitorValidationNetworkSandboxBinary) {
		t.Fatalf("patch-verify worker command = %#v, want network sandbox binary", worker.Command)
	}
	if len(worker.Args) < 4 || worker.Args[0] != repositoryMonitorValidationSandboxWorkerMode || worker.Args[1] != patchVerifyShell || worker.Args[2] != "-c" || worker.Args[3] != "go test ./..." {
		t.Fatalf("patch-verify worker args = %#v, want sandbox wrapper around command", worker.Args)
	}
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Secret != nil && job.Spec.Template.Spec.Volumes[i].Secret.SecretName == "injected-token-secret" {
			t.Fatal("patch-verify Pod mounted an injected transaction-token Secret")
		}
	}

	scheme := repositoryMonitorValidationRuntimeScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, task).Build()
	builder.Client = k8sClient
	reconciler := &TaskReconciler{
		Client:     k8sClient,
		APIReader:  k8sClient,
		Scheme:     scheme,
		JobBuilder: builder,
	}

	ready, err := reconciler.ensureRepositoryMonitorValidationNetworkGateForTask(ctx, task, false)
	if err != nil || ready {
		t.Fatalf("first gate reconcile = (%v, %v), want created and pending", ready, err)
	}
	ready, err = reconciler.ensureRepositoryMonitorValidationNetworkGateForTask(ctx, task, false)
	if err != nil || !ready {
		t.Fatalf("second gate reconcile = (%v, %v), want ready for Job creation", ready, err)
	}

	job = repositoryMonitorValidationRuntimeJob(t, task, scheme, builder)
	task.Status.Attempts = 1
	pod := repositoryMonitorValidationRuntimePod(job)
	pod.Status = corev1.PodStatus{
		InitContainerStatuses: []corev1.ContainerStatus{
			{Name: workspacePreparationInitContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			{Name: repositoryMonitorValidationNetworkProbeContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
		},
	}
	if err := k8sClient.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.reconcileRepositoryMonitorValidationConfinement(ctx, task, job); err != nil {
		t.Fatalf("first confinement reconcile error = %v", err)
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, policy); err != nil {
		t.Fatalf("expected NetworkPolicy for patch-verify task: %v", err)
	}
	if err := reconciler.reconcileRepositoryMonitorValidationConfinement(ctx, task, job); err != nil {
		t.Fatalf("second confinement reconcile error = %v", err)
	}
	gate := &corev1.ConfigMap{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, gate); err != nil {
		t.Fatal(err)
	}
	if gate.Data[repositoryMonitorValidationNetworkGateKey] != repositoryMonitorValidationNetworkGateReady {
		t.Fatalf("gate state = %q, want %q", gate.Data[repositoryMonitorValidationNetworkGateKey], repositoryMonitorValidationNetworkGateReady)
	}
	if !reconciler.repositoryMonitorValidationSafetyTask(ctx, task) {
		t.Fatal("expected patch-verify task to require foreground confinement cleanup via repositoryMonitorValidationSafetyTask")
	}
	baseUnavailable := &corev1alpha1.Task{
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 125 (reason=Error)",
		},
	}
	if patchVerifyBaseCommandExitedNonZero(baseUnavailable) {
		t.Fatal("expected reserved sandbox exit code 125 to be rejected as a base fail->pass signal")
	}
}

func TestEnvtestConflictingNetworkPolicy(t *testing.T) {
	ctx := t.Context()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "default", UID: "scan-uid"},
		Spec:       corev1alpha1.RepositoryScanSpec{RepoURL: "https://github.com/orka-agents/example", Branch: "main"},
	}
	task := buildDesiredPatchVerifyTask(scan, &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch"}}, &store.Finding{ID: "finding", ScanRunID: "run"}, patchVerifyPhasePatched, strings.Repeat("a", 40), testPatchVerificationImage, "go test ./...", patchVerifyTimeout, true)
	task.UID = "verification-uid"
	applyVerificationBackendAnnotation(task, security.VerificationBackendEnvtestK8sJob)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, task).Build()
	builder := setupJobBuilder()
	builder.Client = c
	r := &TaskReconciler{Client: c, APIReader: c, Scheme: scheme, JobBuilder: builder}
	if _, err := r.ensureRepositoryMonitorValidationNetworkGateForTask(ctx, task, false); err != nil {
		t.Fatal(err)
	}
	job := repositoryMonitorValidationRuntimeJob(t, task, scheme, builder)
	initContainers := job.Spec.Template.Spec.InitContainers
	probe, gate := initContainers[len(initContainers)-2], initContainers[len(initContainers)-1]
	reached := path.Join(repositoryMonitorValidationNetworkSandboxMount, "reached-address")
	if mount, ok := findVolumeMount(probe.VolumeMounts, repositoryMonitorValidationNetworkSandboxVolume); !ok || mount.ReadOnly ||
		probe.Name != repositoryMonitorValidationNetworkProbeContainer || gate.Name != repositoryMonitorValidationNetworkGateContainer ||
		probe.Args[len(probe.Args)-1] != reached || gate.Args[len(gate.Args)-1] != reached {
		t.Fatalf("envtest probe %q and gate %q must share the reached address", probe.Args, gate.Args)
	}
	task.Status.Attempts = 1
	pod := repositoryMonitorValidationRuntimePod(job)
	for _, name := range []string{workspacePreparationInitContainerName, repositoryMonitorValidationNetworkProbeContainer} {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}})
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, repositoryMonitorValidationNetworkPolicy(task)); err != nil {
		t.Fatal(err)
	}
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "additional", Namespace: pod.Namespace},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{{}}},
	}
	if err := c.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	check := func(wantBlocked bool, wantGate string) {
		t.Helper()
		err := r.reconcileRepositoryMonitorValidationConfinement(ctx, task, job)
		if (wantBlocked && !errors.Is(err, errRepositoryMonitorValidationConfinement)) || (!wantBlocked && err != nil) {
			t.Fatalf("blocked=%v: %v", wantBlocked, err)
		}
		var gate corev1.ConfigMap
		if err := c.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, &gate); err != nil {
			t.Fatal(err)
		}
		if got := gate.Data[repositoryMonitorValidationNetworkGateKey]; got != wantGate {
			t.Fatalf("gate=%s, want %s", got, wantGate)
		}
	}
	check(true, repositoryMonitorValidationNetworkGatePending)
	policy.Spec = networkingv1.NetworkPolicySpec{
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{{}},
	}
	if err := c.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	check(true, repositoryMonitorValidationNetworkGatePending)
	policy.Spec.PodSelector.MatchLabels = map[string]string{labels.LabelTask: "another-task"}
	if err := c.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	check(false, repositoryMonitorValidationNetworkGateReady)
	policy.Spec.PodSelector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: labels.LabelTask, Operator: metav1.LabelSelectorOpExists}}}
	if err := c.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	check(true, repositoryMonitorValidationNetworkGateReady)
}

func TestIngestPatchTaskCombinedOperatorAndPoCVerificationLifecycle(t *testing.T) {
	ctx := context.Background()
	var seenToken string
	file := repositoryScanCommitFileResponse{
		Filename:  "app.py",
		Status:    "modified",
		Additions: 1,
		Deletions: 1,
		Patch:     "@@ -1 +1 @@\n-unsafe()\n+safe()",
	}
	server, pr := newPatchCommitServerWithPullRequest(t, []repositoryScanCommitFileResponse{file}, &seenToken)
	pr.commitDiff = testPatchFullDiff
	fixture := patchFixtureWithForgeSecret(t, "verify-combined-poc", server, true)
	fixture.scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:                 testPatchVerificationImage,
		Command:               "go test ./...",
		RequireFailBeforePass: false,
	}
	fixture.scan.Spec.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image:            testPatchVerificationImage,
		AllowedHarnesses: []string{security.PoCHarnessGoTest},
	}
	valJSON, err := json.Marshal(security.ValidationArtifact{
		Version:   1,
		FindingID: fixture.finding.ID,
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:        security.PoCHarnessGoTest,
			Command:        "go test ./pkg/auth -run TestPoC",
			ControlCommand: "go test ./pkg/auth -run TestControl",
		},
		PoCVerification: &security.ValidationPoCVerification{
			Status:       pocVerifyStatusVerified,
			Harness:      security.PoCHarnessGoTest,
			CommitSHA:    fixture.finding.CommitSHA,
			PolicyDigest: pocExecutionPolicyDigest(fixture.scan),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.finding.ValidationJSON = string(valJSON)
	if err := fixture.store.UpsertFinding(ctx, fixture.finding); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.SaveResult(ctx, fixture.proposal.Namespace, fixture.proposal.TaskName, repositoryScanPatchResultEnvelope(fixture, []string{"app.py"})); err != nil {
		t.Fatal(err)
	}
	task := patchTaskForFixture(fixture, true)

	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	sourceBaselineSHA := strings.Repeat("1", 40)
	patchedCommitSHA := strings.Repeat("b", 40)
	opPatchedName := patchVerifyTaskName(fixture.scan.Name, fixture.finding.ID, task.Name, patchVerifyPhasePatched, patchedCommitSHA, testPatchVerificationImage, "go test -json ./...", patchVerifyTimeout)
	opPatched := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: opPatchedName}, opPatched); err != nil {
		t.Fatalf("expected operator patched verify task %s: %v", opPatchedName, err)
	}
	opPatched.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	saveVerificationOutput(t, fixture.store, opPatched, "ok  example.com/pkg  0.01s")
	if err := fixture.reconciler.Update(ctx, opPatched); err != nil {
		t.Fatal(err)
	}

	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhasePending, findingStatePatchPending)

	_, summaryName := patchArtifactNames(fixture.finding.ID)
	if _, _, err := fixture.store.GetArtifact(ctx, store.ArtifactKey{
		Owner:    store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)},
		Filename: controllerVerificationArtifactName(summaryName),
	}); err == nil {
		t.Fatal("expected controller verification receipt not to be saved while PoC plan is still pending")
	}

	pocBaseName := patchVerifyTaskName(fixture.scan.Name, fixture.finding.ID, task.Name, patchVerifyPhaseBase, sourceBaselineSHA, testPatchVerificationImage, "go test -json ./pkg/auth -run TestPoC", pocVerifyDefaultTimeout)
	pocBase := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: pocBaseName}, pocBase); err != nil {
		t.Fatalf("expected PoC base verify task %s: %v", pocBaseName, err)
	}
	pocBase.UID = types.UID("poc-base-uid-1")
	pocBase.Status.Phase = corev1alpha1.TaskPhaseFailed
	pocBase.Status.Message = "job failed: container exited with code 1 (reason=StartError)"
	pocBase.Status.JobName = "poc-base-job-1"
	pocBase.Status.JobUID = "poc-base-job-uid-1"
	if err := fixture.reconciler.Update(ctx, pocBase); err != nil {
		t.Fatal(err)
	}
	pocBasePodSpec := testPoCVerifyPodSpec(pocBase)
	pocBaseJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pocBase.Status.JobName,
			Namespace:       pocBase.Namespace,
			UID:             types.UID(pocBase.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocBase, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: pocBasePodSpec,
			},
		},
	}
	pocBasePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "poc-base-pod-1",
			Namespace:       pocBase.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: pocBaseJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocBaseJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: pocBasePodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: metav1.Now()},
				},
			}},
		},
	}
	if err := fixture.reconciler.Create(ctx, pocBaseJob); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.Create(ctx, pocBasePod); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhaseFailed, findingStateOpen)

	fixture.proposal.Status = scanRunPhasePending
	if err := fixture.store.UpdatePatchProposal(ctx, fixture.proposal); err != nil {
		t.Fatal(err)
	}
	pocBase.Status.Message = "job failed: container exited with code 1 (reason=Error)"
	saveVerificationOutput(t, fixture.store, pocBase, "--- FAIL: TestPoC (0.01s)")
	if err := fixture.reconciler.Update(ctx, pocBase); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, scanRunPhasePending, findingStatePatchPending)

	pocCtrlName := patchVerifyTaskName(fixture.scan.Name, fixture.finding.ID, task.Name, pocVerifyPhaseControl, sourceBaselineSHA, testPatchVerificationImage, "go test -json ./pkg/auth -run TestControl", pocVerifyDefaultTimeout)
	completeVerifyTaskAndIngest(t, ctx, fixture, task, pocCtrlName)
	assertPatchIngestState(t, fixture, scanRunPhasePending, findingStatePatchPending)

	pocPatchedName := patchVerifyTaskName(fixture.scan.Name, fixture.finding.ID, task.Name, patchVerifyPhasePatched, patchedCommitSHA, testPatchVerificationImage, "go test -json ./pkg/auth -run TestPoC", pocVerifyDefaultTimeout)
	pocPatched := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: pocPatchedName}, pocPatched); err != nil {
		t.Fatalf("expected PoC patched verify task %s: %v", pocPatchedName, err)
	}
	pocPatched.UID = types.UID("poc-patched-uid")
	pocPatched.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	saveVerificationOutput(t, fixture.store, pocPatched, string(goTestJSONRun("pass", "TestPoC")))
	pocPatched.Status.JobName = "poc-patched-job"
	pocPatched.Status.JobUID = "poc-patched-job-uid"
	if err := fixture.reconciler.Update(ctx, pocPatched); err != nil {
		t.Fatal(err)
	}
	pocPatchedPodSpec := testPoCVerifyPodSpec(pocPatched)
	pocPatchedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pocPatched.Status.JobName,
			Namespace:       pocPatched.Namespace,
			UID:             types.UID(pocPatched.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocPatched, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: pocPatchedPodSpec,
			},
		},
	}
	pocPatchedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "poc-patched-pod-1",
			Namespace:       pocPatched.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: pocPatchedJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocPatchedJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: pocPatchedPodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", StartedAt: metav1.Now()},
				},
			}},
		},
	}
	if err := fixture.reconciler.Create(ctx, pocPatchedJob); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.Create(ctx, pocPatchedPod); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, task); err != nil {
		t.Fatal(err)
	}
	assertPatchIngestState(t, fixture, patchProposalStatusPROpened, findingStatePROpen)

	data, _, err := fixture.store.GetArtifact(ctx, store.ArtifactKey{
		Owner:    store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)},
		Filename: controllerVerificationArtifactName(summaryName),
	})
	if err != nil {
		t.Fatalf("expected controller verification receipt after all plans passed: %v", err)
	}
	var verification security.PatchControllerVerification
	if err := json.Unmarshal(data, &verification); err != nil {
		t.Fatal(err)
	}
	if verification.Status != patchVerifyStatusVerify || !verification.RequireFailBeforePass || len(verification.Steps) != 2 || verification.Command != "" {
		t.Fatalf("unexpected combined controller verification receipt: %#v", verification)
	}
	if verification.Steps[0].RequireFailBeforePass || !verification.Steps[1].RequireFailBeforePass {
		t.Fatalf("expected separate per-step fail->pass metadata, got %#v", verification.Steps)
	}
}

func completeVerifyTaskAndIngest(t *testing.T, ctx context.Context, fixture patchIngestFixture, patchTask *corev1alpha1.Task, verifyTaskName string) {
	t.Helper()
	verifyTask := &corev1alpha1.Task{}
	if err := fixture.reconciler.Get(ctx, types.NamespacedName{Namespace: fixture.scan.Namespace, Name: verifyTaskName}, verifyTask); err != nil {
		t.Fatalf("expected verify task %s: %v", verifyTaskName, err)
	}
	verifyTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	saveVerificationOutput(t, fixture.store, verifyTask, "ok  example.com/pkg  0.01s")
	if err := fixture.reconciler.Update(ctx, verifyTask); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reconciler.ingestPatchTask(ctx, fixture.scan, patchTask); err != nil {
		t.Fatal(err)
	}
}

func TestPatchTaskMatchesCurrentFindingOccurrenceRejectsStaleScanRunAndRejectsMissingBaseEvidence(t *testing.T) {
	staleTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "patch-old-run",
			Namespace: "default",
			Labels:    map[string]string{labels.LabelSecurityScanID: "run-1"},
		},
	}
	proposal := &store.PatchProposal{ID: "prop-1", TaskName: staleTask.Name}
	rescannedFinding := &store.Finding{
		ID:              "fnd-1",
		ScanRunID:       "run-2",
		CommitSHA:       strings.Repeat("b", 40),
		PatchProposalID: "prop-1",
	}
	if !patchTaskMatchesCurrentFindingOccurrence(staleTask, proposal, rescannedFinding) {
		t.Fatal("a rescan that keeps the finding's patch proposal must keep accepting that proposal's Task")
	}
	unassigned := *rescannedFinding
	unassigned.PatchProposalID = ""
	if patchTaskMatchesCurrentFindingOccurrence(staleTask, proposal, &unassigned) {
		t.Fatal("a Task from an older scan run must not be adopted by a finding without patch work")
	}
	replaced := *rescannedFinding
	replaced.PatchProposalID = "prop-2"
	if patchTaskMatchesCurrentFindingOccurrence(staleTask, proposal, &replaced) {
		t.Fatal("a replaced proposal's Task must not change the finding")
	}
	currentTask := staleTask.DeepCopy()
	currentTask.Labels[labels.LabelSecurityScanID] = "run-2"
	if !patchTaskMatchesCurrentFindingOccurrence(currentTask, proposal, rescannedFinding) {
		t.Fatal("expected current-run patch task matching PatchProposalID to be accepted")
	}

	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	baseSHA := strings.Repeat("c", 40)
	patchedSHA := strings.Repeat("d", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-generic-msg", Namespace: "default", UID: types.UID("scan-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
		},
	}
	finding := &store.Finding{ID: "fnd-generic", ScanRunID: "run-2", CommitSHA: baseSHA}
	patchTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "patch-generic", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentRead,
				GitRepo: "https://github.com/orka-agents/example.git",
				Branch:  "main",
				Ref:     baseSHA,
			},
		},
	}
	plan := patchVerificationStep{
		image:                 testPatchVerificationImage,
		command:               "go test ./pkg/auth -run TestPoC",
		timeout:               pocVerifyDefaultTimeout,
		requireFailBeforePass: true,
		fromPoC:               true,
		expectedBaseExitCode:  1,
	}
	baseTask := buildDesiredPatchVerifyTask(scan, patchTask, finding, patchVerifyPhaseBase, baseSHA, plan.image, plan.command, plan.timeout, false)
	baseTask.UID = types.UID("base-task-uid")
	baseTask.Status = corev1alpha1.TaskStatus{
		Phase:   corev1alpha1.TaskPhaseFailed,
		Message: "job failed",
		JobName: "base-job-generic",
		JobUID:  "base-job-generic-uid",
	}
	basePodSpec := testPoCVerifyPodSpec(baseTask)
	baseJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            baseTask.Status.JobName,
			Namespace:       baseTask.Namespace,
			UID:             types.UID(baseTask.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(baseTask, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: basePodSpec}},
	}
	basePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "base-pod-generic",
			Namespace:       baseTask.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: baseJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(baseJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: basePodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: metav1.Now()},
				},
			}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, baseTask, baseJob, basePod).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	pending, record, problem, err := reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
	if err != nil || problem == "" || pending || record == nil || record.Status != patchVerifyStatusUnavail {
		t.Fatalf("missing baseline output must be inconclusive, got pending=%v record=%+v problem=%q err=%v", pending, record, problem, err)
	}
}

func TestEvaluatePatchVerificationStepClassifiesBaseBuildFailureAndMissingDeps(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	baseSHA := strings.Repeat("a", 40)
	patchedSHA := strings.Repeat("b", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-classify", Namespace: "default", UID: types.UID("scan-classify-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			SubPath: "services/api",
		},
	}
	patchTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch-1", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd-1", ScanRunID: "run-1"}
	plan := patchVerificationStep{
		image:                 testPatchVerificationImage,
		command:               "go test -json ./...",
		timeout:               patchVerifyTimeout,
		requireFailBeforePass: true,
	}

	t.Run("go test exit code 2 rejected as build_failed", func(t *testing.T) {
		baseTask := buildDesiredPatchVerifyTask(scan, patchTask, finding, patchVerifyPhaseBase, baseSHA, plan.image, plan.command, plan.timeout, false)
		baseTask.Status = corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 2 (reason=Error)",
		}
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, baseTask).Build()
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
		pending, verification, problem, err := reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
		if err != nil || pending {
			t.Fatalf("evaluatePatchVerificationStep() = (pending=%v, err=%v), want terminal rejection", pending, err)
		}
		if !strings.Contains(problem, security.VerificationFailureClassBuildFailed) {
			t.Fatalf("problem = %q, want %q", problem, security.VerificationFailureClassBuildFailed)
		}
		if verification == nil || verification.Status != patchVerifyStatusFailed || verification.BaseEvidence == nil || verification.BaseEvidence.Classification != security.VerificationFailureClassBuildFailed || verification.SubPath != "services/api" {
			t.Fatalf("unexpected verification record: %#v", verification)
		}
	})

	t.Run("exit code 125 reported as unavailable", func(t *testing.T) {
		baseTask := buildDesiredPatchVerifyTask(scan, patchTask, finding, patchVerifyPhaseBase, baseSHA, plan.image, plan.command, plan.timeout, false)
		baseTask.Status = corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 125 (reason=Error)",
		}
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, baseTask).Build()
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
		pending, verification, problem, err := reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
		if err != nil || pending {
			t.Fatalf("evaluatePatchVerificationStep() = (pending=%v, err=%v), want terminal unavailable", pending, err)
		}
		if !strings.Contains(problem, security.VerificationFailureClassUnavailable) {
			t.Fatalf("problem = %q, want %q", problem, security.VerificationFailureClassUnavailable)
		}
		if verification == nil || verification.Status != patchVerifyStatusUnavail || verification.BaseEvidence == nil || verification.BaseEvidence.Classification != security.VerificationFailureClassUnavailable {
			t.Fatalf("unexpected unavailable verification record: %#v", verification)
		}
	})
}

func TestRepositoryScanPatchVerificationProfileResolutionAndPoCDecoupling(t *testing.T) {
	goImage := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	goProfile := verificationProfileFixture("go-v1", goImage)
	catalog, err := security.NewVerificationProfileCatalog([]security.VerificationProfile{goProfile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog failed: %v", err)
	}

	scan := &corev1alpha1.RepositoryScan{
		Spec: corev1alpha1.RepositoryScanSpec{
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Profile:               "go-v1",
				RequireFailBeforePass: true,
			},
		},
	}
	step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, catalog)
	if errMsg != "" {
		t.Fatalf("unexpected error resolving go-v1 profile: %s", errMsg)
	}
	if step.profile != "go-v1" || step.image != goImage || step.harness != security.PoCHarnessGoTest || step.backend != security.VerificationBackendConfinedK8sJob {
		t.Fatalf("unexpected resolved step: %+v", step)
	}
	if gotPoCImage := effectivePoCVerificationImage(scan); gotPoCImage != "" {
		t.Fatalf("expected PoC verification image to stay decoupled from PatchVerification.Profile, got %q", gotPoCImage)
	}

	if _, missingCatalogErr := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, nil); !strings.Contains(missingCatalogErr, "verification profile catalog") {
		t.Fatalf("expected missing catalog error, got %q", missingCatalogErr)
	}
	if conflictErr := validateRepositoryScanPatchVerificationSpecWithCatalog(&corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile: "go-v1",
		Image:   goImage,
	}, catalog); !strings.Contains(conflictErr, "mutually exclusive") {
		t.Fatalf("expected mutual exclusivity error, got %q", conflictErr)
	}

	envtestImage := "ghcr.io/orka-agents/orka/verify-go-envtest@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	envtestProfile := verificationProfileFixture("go-envtest-v1", envtestImage)
	envtestCatalog, err := security.NewVerificationProfileCatalog([]security.VerificationProfile{goProfile, envtestProfile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog(envtest) failed: %v", err)
	}
	envtestStep, errMsg := resolvePatchVerificationStepFromSpec(&corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile:               "go-envtest-v1",
		RequireFailBeforePass: true,
	}, envtestCatalog)
	if errMsg != "" {
		t.Fatalf("unexpected error resolving go-envtest-v1: %s", errMsg)
	}
	if envtestStep.backend != security.VerificationBackendEnvtestK8sJob || envtestStep.image != envtestImage || envtestStep.profile != "go-envtest-v1" {
		t.Fatalf("unexpected resolved envtest step: %+v", envtestStep)
	}

	scheme := repositoryMonitorValidationRuntimeScheme(t)
	envtestScan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-envtest", Namespace: "default", UID: types.UID("scan-envtest-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envtestScan).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	patchTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch-envtest", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd-envtest", ScanRunID: "run-envtest"}
	envtestTask, problem, err := reconciler.ensurePatchVerifyTaskWithPlan(context.Background(), envtestScan, patchTask, finding, patchVerifyPhasePatched, strings.Repeat("b", 40), envtestStep.command, envtestStep, true)
	if err != nil || problem != "" {
		t.Fatalf("ensurePatchVerifyTaskWithBundle(envtest) failed: problem=%q err=%v", problem, err)
	}
	if envtestTask.Annotations[labels.AnnotationVerificationBackend] != security.VerificationBackendEnvtestK8sJob {
		t.Fatalf("expected envtest backend annotation, got %#v", envtestTask.Annotations)
	}
	envtestTask.UID = types.UID("envtest-task-uid")
	jb := NewJobBuilder(k8sClient)
	envtestJob, err := jb.Build(context.Background(), envtestTask, nil, nil)
	if err != nil {
		t.Fatalf("JobBuilder.Build(envtest) failed: %v", err)
	}
	workerArgs := envtestJob.Spec.Template.Spec.Containers[0].Args
	if len(workerArgs) == 0 || workerArgs[0] != repositoryMonitorValidationLoopbackSandboxWorkerMode {
		t.Fatalf("expected envtest patch-verify Job to use loopback sandbox mode %q, got %#v", repositoryMonitorValidationLoopbackSandboxWorkerMode, workerArgs)
	}
	if !pocPodSpecMatchesTask(envtestJob.Spec.Template.Spec, envtestTask) {
		t.Fatal("expected pocPodSpecMatchesTask to accept envtest loopback sandbox PodSpec")
	}
}

func TestProfilePlatformSchedulingAndTaskIdentityInPatchAndPrePushVerification(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	goImage := "ghcr.io/orka-agents/orka/verify-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	baseSHA := strings.Repeat("a", 40)
	patchedSHA := strings.Repeat("b", 40)
	deltaDigest := "sha256:" + strings.Repeat("1", 64)

	makeCatalog := func(platform string) *security.VerificationProfileCatalog {
		t.Helper()
		profile := verificationProfileFixture("go-v1", goImage)
		profile.Platform = platform
		catalog, err := security.NewVerificationProfileCatalog([]security.VerificationProfile{profile})
		if err != nil {
			t.Fatalf("NewVerificationProfileCatalog failed: %v", err)
		}
		return catalog
	}

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-prof", Namespace: "default", UID: types.UID("scan-prof-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Profile: "go-v1",
			},
		},
	}
	patchTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "patch-prof-1",
			Namespace:       "default",
			UID:             types.UID("patch-prof-uid"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
			Labels: map[string]string{
				labels.LabelSecurityScanID:    "scan-run-1",
				labels.LabelSecurityFindingID: "fnd-1",
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentWrite,
				GitRepo: "https://github.com/orka-agents/example",
				SubPath: "pkg",
				Ref:     baseSHA,
			},
		},
	}
	finding := &store.Finding{ID: "fnd-1", ScanRunID: "scan-run-1"}

	t.Run("post-publication patch verify sets OS/arch nodeSelector and changes Task name on platform change", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		reconciler := &RepositoryScanReconciler{Client: cl, APIReader: cl, Scheme: scheme}
		amd64Step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, makeCatalog("linux/amd64"))
		if errMsg != "" {
			t.Fatalf("resolve amd64 step: %s", errMsg)
		}
		arm64Step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, makeCatalog("linux/arm64"))
		if errMsg != "" {
			t.Fatalf("resolve arm64 step: %s", errMsg)
		}

		amd64Task, problem, err := reconciler.ensurePatchVerifyTaskWithPlan(ctx, scan, patchTask, finding, patchVerifyPhasePatched, patchedSHA, amd64Step.command, amd64Step, true)
		if err != nil || problem != "" {
			t.Fatalf("ensure amd64 task: problem=%q err=%v", problem, err)
		}
		arm64Task, problem, err := reconciler.ensurePatchVerifyTaskWithPlan(ctx, scan, patchTask, finding, patchVerifyPhasePatched, patchedSHA, arm64Step.command, arm64Step, true)
		if err != nil || problem != "" {
			t.Fatalf("ensure arm64 task: problem=%q err=%v", problem, err)
		}
		if amd64Task.Name == arm64Task.Name {
			t.Fatalf("expected different patch verify Task names when only catalog platform changes, both got %q", amd64Task.Name)
		}
		if amd64Task.Spec.Execution == nil || amd64Task.Spec.Execution.NodeSelector["kubernetes.io/os"] != "linux" || amd64Task.Spec.Execution.NodeSelector["kubernetes.io/arch"] != "amd64" {
			t.Fatalf("unexpected amd64 nodeSelector: %#v", amd64Task.Spec.Execution)
		}
		if arm64Task.Spec.Execution == nil || arm64Task.Spec.Execution.NodeSelector["kubernetes.io/os"] != "linux" || arm64Task.Spec.Execution.NodeSelector["kubernetes.io/arch"] != "arm64" {
			t.Fatalf("unexpected arm64 nodeSelector: %#v", arm64Task.Spec.Execution)
		}
	})

	t.Run("pre-push validation sets OS/arch nodeSelector and changes Task name on platform change", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(scan, patchTask).Build()
		runPrePushForPlatform := func(platform string) *corev1alpha1.Task {
			t.Helper()
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			catalog := makeCatalog(platform)
			step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, catalog)
			if errMsg != "" {
				t.Fatalf("resolve %s step: %s", platform, errMsg)
			}
			expectedName := prePushDeltaValidationTaskNameWithPlatform(
				scan.Name,
				patchTask.Name,
				"patched",
				baseSHA,
				patchTask.Spec.Workspace.GitRepo,
				patchTask.Spec.Workspace.SubPath,
				deltaDigest,
				step.image,
				step.command,
				step.platform,
			)
			resultStore := &stubPrePushResultStore{
				results: map[string][]byte{
					"default/" + expectedName: []byte("{\"Action\":\"start\",\"Package\":\"example.com/pkg\"}\n{\"Action\":\"run\",\"Package\":\"example.com/pkg\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/pkg\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/pkg\"}\n"),
				},
			}
			dispatcher := &ACPDispatcher{
				Client:                     cl,
				APIReader:                  cl,
				ResultStore:                resultStore,
				VerificationProfileCatalog: catalog,
				ArtifactCapabilitySecret:   []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
				ArtifactReservations:       &stubArtifactReservationRecorder{},
			}
			done := make(chan error, 1)
			go func() {
				done <- dispatcher.validateSecurityPatchDeltaBeforePublication(
					runCtx,
					patchTask,
					harnessv2.WorkspaceBaseline{Revision: baseSHA},
					harnessv2.WorkspaceDeltaDescriptor{
						RelativeRoot: "pkg",
						Artifact: &harnessv2.ArtifactReference{
							ArtifactID: "delta-1",
							Digest:     deltaDigest,
							SizeBytes:  256,
							MediaType:  artifactcap.MediaTypeWorkspaceDelta,
						},
					},
				)
			}()
			var created corev1alpha1.Task
			found := false
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if err := cl.Get(runCtx, types.NamespacedName{Namespace: "default", Name: expectedName}, &created); err == nil {
					found = true
					created.Status.Phase = corev1alpha1.TaskPhaseSucceeded
					created.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
					if updateErr := cl.Status().Update(runCtx, &created); updateErr != nil {
						t.Fatalf("update status for %s: %v", expectedName, updateErr)
					}
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !found {
				t.Fatalf("timed out waiting for pre-push Task %q to be created", expectedName)
			}
			if err := <-done; err != nil {
				t.Fatalf("validateSecurityPatchDeltaBeforePublication(%s) error = %v", platform, err)
			}
			return &created
		}

		amd64Task := runPrePushForPlatform("linux/amd64")
		arm64Task := runPrePushForPlatform("linux/arm64")
		if amd64Task.Name == arm64Task.Name {
			t.Fatalf("expected different pre-push Task names when only catalog platform changes, both got %q", amd64Task.Name)
		}
		if amd64Task.Spec.Execution == nil || amd64Task.Spec.Execution.NodeSelector["kubernetes.io/os"] != "linux" || amd64Task.Spec.Execution.NodeSelector["kubernetes.io/arch"] != "amd64" {
			t.Fatalf("unexpected pre-push amd64 nodeSelector: %#v", amd64Task.Spec.Execution)
		}
		if arm64Task.Spec.Execution == nil || arm64Task.Spec.Execution.NodeSelector["kubernetes.io/os"] != "linux" || arm64Task.Spec.Execution.NodeSelector["kubernetes.io/arch"] != "arm64" {
			t.Fatalf("unexpected pre-push arm64 nodeSelector: %#v", arm64Task.Spec.Execution)
		}
	})
}

func TestBasePhaseTriggeredAssertionPreservesShellPoCExpectedExitCode(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	baseSHA := strings.Repeat("a", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-shell-poc", Namespace: "default", UID: types.UID("scan-shell-poc-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
		},
	}
	patchTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch-shell", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd-shell", ScanRunID: "run-shell"}
	plan := patchVerificationStep{
		harness:               security.PoCHarnessShell,
		image:                 testPatchVerificationImage,
		command:               "pytest test_poc.py || exit 42",
		controlCommand:        "pytest test_benign.py",
		requireFailBeforePass: true,
		fromPoC:               true,
		expectedBaseExitCode:  42,
		timeout:               patchVerifyTimeout,
	}
	baseTask := buildDesiredPatchVerifyTask(scan, patchTask, finding, patchVerifyPhaseBase, baseSHA, plan.image, plan.command, plan.timeout, false)
	baseTask.UID = types.UID("uid-base-shell")
	baseTask.Status = corev1alpha1.TaskStatus{
		Phase:   corev1alpha1.TaskPhaseFailed,
		JobName: baseTask.Name + "-job",
		JobUID:  "job-uid-base-shell",
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, baseTask).Build()
	createAttestedPoCVerifyJobAndPod(t, k8sClient, baseTask, testPoCVerifyPodSpec(baseTask), baseTask.Name+"-pod", 42, "Error")
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	_, assessment, err := reconciler.assessPatchVerifyTaskPhase(ctx, scan, baseTask, patchVerifyPhaseBase, baseSHA, plan)
	if err != nil {
		t.Fatalf("assessPatchVerifyTaskPhase() error = %v", err)
	}
	triggered, err := reconciler.basePhaseTriggeredAssertion(ctx, baseTask, plan, assessment)
	if err != nil {
		t.Fatalf("basePhaseTriggeredAssertion() error = %v", err)
	}
	if !triggered {
		t.Fatal("expected shell PoC with expected exit code 42 to remain accepted")
	}

	cargoShellScan := scan.DeepCopy()
	cargoShellScan.Spec.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image:            testPatchVerificationImage,
		AllowedHarnesses: []string{security.PoCHarnessShell},
	}
	validationJSON, err := json.Marshal(security.ValidationArtifact{
		Version:   1,
		FindingID: finding.ID,
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessShell,
			Command:          "cargo test --offline || exit 42",
			ControlCommand:   "cargo test --offline -- --exact benign_control",
			ExpectedExitCode: 42,
		},
		PoCVerification: &security.ValidationPoCVerification{
			Status:       pocVerifyStatusVerified,
			Harness:      security.PoCHarnessShell,
			PolicyDigest: pocExecutionPolicyDigest(cargoShellScan),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cargoShellFinding := &store.Finding{ID: "fnd-cargo-shell", ScanRunID: "run-shell", ValidationJSON: string(validationJSON)}
	plans, problem := effectivePatchVerificationPlans(cargoShellScan, cargoShellFinding)
	if problem != "" || len(plans) != 1 {
		t.Fatalf("effectivePatchVerificationPlans() = (plans=%#v, problem=%q), want 1 shell plan", plans, problem)
	}
	if plans[0].harness != security.PoCHarnessShell {
		t.Fatalf("plan.harness = %q, want %q", plans[0].harness, security.PoCHarnessShell)
	}
	cargoShellTask := buildDesiredPatchVerifyTask(cargoShellScan, patchTask, cargoShellFinding, patchVerifyPhaseBase, baseSHA, plans[0].image, plans[0].command, plans[0].timeout, false)
	cargoShellTask.UID = types.UID("uid-base-cargo-shell")
	cargoShellTask.Status = corev1alpha1.TaskStatus{
		Phase:   corev1alpha1.TaskPhaseFailed,
		JobName: cargoShellTask.Name + "-job",
		JobUID:  "job-uid-base-cargo-shell",
	}
	k8sClient2 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cargoShellScan, cargoShellTask).Build()
	createAttestedPoCVerifyJobAndPod(t, k8sClient2, cargoShellTask, testPoCVerifyPodSpec(cargoShellTask), cargoShellTask.Name+"-pod", 42, "Error")
	reconciler2 := &RepositoryScanReconciler{Client: k8sClient2, APIReader: k8sClient2, Scheme: scheme}
	exit42 := 42
	cargoShellAssessment := security.ClassifyVerificationExit(security.VerificationExitInput{
		Harness:  plans[0].harness,
		Command:  plans[0].command,
		ExitCode: &exit42,
		Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
	})
	triggered, err = reconciler2.basePhaseTriggeredAssertion(ctx, cargoShellTask, plans[0], cargoShellAssessment)
	if err != nil {
		t.Fatalf("basePhaseTriggeredAssertion(cargo shell) error = %v", err)
	}
	if !triggered {
		t.Fatalf("expected harness=sh PoC with cargo test || exit 42 to remain accepted, assessment=%+v", cargoShellAssessment)
	}

	goBuildFailPlan := patchVerificationStep{
		harness:              security.PoCHarnessShell,
		image:                testPatchVerificationImage,
		command:              "go test ./... || exit 42",
		fromPoC:              true,
		expectedBaseExitCode: 42,
	}
	goBuildFailTask := buildDesiredPatchVerifyTask(cargoShellScan, patchTask, cargoShellFinding, patchVerifyPhaseBase, baseSHA, goBuildFailPlan.image, goBuildFailPlan.command, time.Minute, false)
	goBuildFailTask.UID = types.UID("uid-base-go-shell-build-fail")
	goBuildFailTask.Status = corev1alpha1.TaskStatus{
		Phase:     corev1alpha1.TaskPhaseFailed,
		JobName:   goBuildFailTask.Name + "-job",
		JobUID:    "job-uid-base-go-shell-build-fail",
		ResultRef: &corev1alpha1.ResultReference{Available: true},
	}
	goZeroTestsTask := buildDesiredPatchVerifyTask(cargoShellScan, patchTask, cargoShellFinding, patchVerifyPhasePatched, baseSHA, goBuildFailPlan.image, "go test ./... -run TestMissing", time.Minute, true)
	goZeroTestsTask.UID = types.UID("uid-patched-go-shell-zero-tests")
	goZeroTestsTask.Status = corev1alpha1.TaskStatus{
		Phase:     corev1alpha1.TaskPhaseSucceeded,
		ResultRef: &corev1alpha1.ResultReference{Available: true},
	}
	k8sClient3 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cargoShellScan, goBuildFailTask, goZeroTestsTask).Build()
	createAttestedPoCVerifyJobAndPod(t, k8sClient3, goBuildFailTask, testPoCVerifyPodSpec(goBuildFailTask), goBuildFailTask.Name+"-pod", 42, "Error")
	reconciler3 := &RepositoryScanReconciler{
		Client:    k8sClient3,
		APIReader: k8sClient3,
		Scheme:    scheme,
		ResultStore: &stubPoCResultStore{
			results: map[string][]byte{
				goBuildFailTask.Name: []byte("FAIL\texample.com/pkg [build failed]\n"),
				goZeroTestsTask.Name: []byte("ok  \texample.com/pkg\t0.001s [no tests to run]\n"),
			},
		},
	}
	_, goBuildFailAssessment, err := reconciler3.assessPatchVerifyTaskPhase(ctx, cargoShellScan, goBuildFailTask, patchVerifyPhaseBase, baseSHA, goBuildFailPlan)
	if err != nil {
		t.Fatalf("assessPatchVerifyTaskPhase(go build fail) error = %v", err)
	}
	if goBuildFailAssessment.Classification != security.VerificationFailureClassBuildFailed {
		t.Fatalf("go build fail classification = %q, want %q", goBuildFailAssessment.Classification, security.VerificationFailureClassBuildFailed)
	}
	triggered, err = reconciler3.basePhaseTriggeredAssertion(ctx, goBuildFailTask, goBuildFailPlan, goBuildFailAssessment)
	if err != nil {
		t.Fatalf("basePhaseTriggeredAssertion(go build fail) error = %v", err)
	}
	if triggered {
		t.Fatal("expected shell PoC go test build failure to be rejected")
	}
	goZeroTestsPlan := goBuildFailPlan
	goZeroTestsPlan.command = "go test ./... -run TestMissing"
	_, goZeroTestsAssessment, err := reconciler3.assessPatchVerifyTaskPhase(ctx, cargoShellScan, goZeroTestsTask, patchVerifyPhasePatched, baseSHA, goZeroTestsPlan)
	if err != nil {
		t.Fatalf("assessPatchVerifyTaskPhase(go zero tests) error = %v", err)
	}
	if goZeroTestsAssessment.Classification != security.VerificationFailureClassZeroTests {
		t.Fatalf("go zero tests classification = %q, want %q", goZeroTestsAssessment.Classification, security.VerificationFailureClassZeroTests)
	}

	wrappedPlan := goZeroTestsPlan
	wrappedPlan.command = "cd pkg/auth && go test . -run TestPoC"
	wrappedPlan.requireFailBeforePass = true
	reconciler3.ResultStore = &stubPoCResultStore{results: map[string][]byte{goZeroTestsTask.Name: []byte("ok  \texample.com/pkg/auth\t0.012s\n")}}
	_, wrappedAssessment, err := reconciler3.assessPatchVerifyTaskPhase(ctx, cargoShellScan, goZeroTestsTask, patchVerifyPhasePatched, baseSHA, wrappedPlan)
	if err != nil || wrappedAssessment.Classification != security.VerificationFailureClassPassed {
		t.Fatalf("patched wrapped go test = %+v, err=%v, want %q", wrappedAssessment, err, security.VerificationFailureClassPassed)
	}
}

func verificationProfileFixture(name, image string) security.VerificationProfile {
	profile := security.VerificationProfile{
		Name: name, Language: "go", Harness: security.PoCHarnessGoTest, Backend: security.VerificationBackendConfinedK8sJob,
		Image: image, Command: "go test -json -mod=vendor ./...", Platform: "linux/amd64",
	}
	switch name {
	case "go-envtest-v1":
		profile.Backend = security.VerificationBackendEnvtestK8sJob
	case "rust-v1":
		profile.Language, profile.Harness, profile.Command = "rust", security.PoCHarnessCargoTest, "cargo test --offline"
	}
	return profile
}
