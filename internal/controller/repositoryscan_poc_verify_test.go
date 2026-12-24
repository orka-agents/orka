/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workerenv"
)

func createAttestedPoCVerifyJobAndPod(
	t *testing.T,
	k8sClient client.Client,
	pocTask *corev1alpha1.Task,
	podSpec corev1.PodSpec,
	podName string,
	exitCode int32,
	reason string,
) {
	t.Helper()
	ctx := context.Background()
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pocTask.Status.JobName,
			Namespace:       pocTask.Namespace,
			UID:             types.UID(pocTask.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocTask, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: podSpec}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            podName,
			Namespace:       pocTask.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: podSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason, StartedAt: metav1.Now()},
				},
			}},
		},
	}
	if err := k8sClient.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

func assertShellControlAndSubPathPolicyDigest(
	t *testing.T,
	reconciler *RepositoryScanReconciler,
	scan *corev1alpha1.RepositoryScan,
	validationTask *corev1alpha1.Task,
	finding *store.Finding,
) {
	t.Helper()
	shellWithoutControl := &security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
		PoC: &security.ValidationPoC{Harness: security.PoCHarnessShell, Command: "false", ExpectedExitCode: 1},
	}
	shellScan := scan.DeepCopy()
	shellScan.Spec.PoCExecution.AllowedHarnesses = nil
	if p, v, e := reconciler.evaluateControllerPoCVerification(context.Background(), shellScan, validationTask, finding, shellWithoutControl); e != nil || p || v == nil || v.Status != pocVerifyStatusSkipped {
		t.Fatalf("shell without control = (pending=%v, verification=%#v, err=%v), want skipped", p, v, e)
	}
	subPathChanged := scan.DeepCopy()
	subPathChanged.Spec.SubPath = "services/other"
	if pocExecutionPolicyDigest(scan) == pocExecutionPolicyDigest(subPathChanged) {
		t.Fatal("expected pocExecutionPolicyDigest to change when spec.subPath changes")
	}
}

func testPoCVerifyPodSpec(task *corev1alpha1.Task) corev1.PodSpec {
	ws := effectiveWorkspace(task)
	initEnv := []corev1.EnvVar{}
	if ws != nil {
		initEnv = append(initEnv,
			corev1.EnvVar{Name: workerenv.GitRepo, Value: ws.GitRepo},
			corev1.EnvVar{Name: workerenv.GitRef, Value: ws.Ref},
		)
		if ws.SubPath != "" {
			initEnv = append(initEnv, corev1.EnvVar{Name: workerenv.WorkspaceSubpath, Value: ws.SubPath})
		}
	}
	return corev1.PodSpec{
		InitContainers: []corev1.Container{
			{
				Name: workspacePreparationInitContainerName,
				Env:  initEnv,
			},
			{
				Name: repositoryMonitorValidationNetworkProbeContainer,
			},
			{
				Name: repositoryMonitorValidationNetworkGateContainer,
			},
		},
		Containers: []corev1.Container{{
			Name:       workerContainerName,
			Image:      task.Spec.Image,
			WorkingDir: workspaceWorkingDir(task),
			Command:    []string{repositoryMonitorValidationNetworkSandboxMount + "/" + repositoryMonitorValidationNetworkSandboxBinary},
			Args:       verificationSandboxArgs(task),
			VolumeMounts: []corev1.VolumeMount{
				{Name: "workspace", MountPath: workspaceRootPath, ReadOnly: true},
				{Name: repositoryMonitorValidationNetworkSandboxVolume, MountPath: repositoryMonitorValidationNetworkSandboxMount, ReadOnly: true},
			},
		}},
	}
}

func TestEvaluateControllerPoCVerificationLifecycle(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	commitSHA := strings.Repeat("d", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "poc-scan",
			Namespace: "default",
			UID:       types.UID("poc-scan-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessGoTest},
			},
		},
	}
	validationTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "poc-scan-val-1", Namespace: "default"},
	}
	finding := &store.Finding{
		ID:        "fnd-poc-1",
		ScanRunID: "scan-poc-1",
		CommitSHA: commitSHA,
	}
	artifact := &security.ValidationArtifact{
		Version:   1,
		FindingID: finding.ID,
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed path traversal.",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessGoTest,
			Command:          "go test ./internal/archive -run TestTraversalPoC",
			ControlCommand:   "go test ./internal/archive -run TestSafeExtract",
			ExpectedExitCode: 1,
		},
	}

	results := &stubPoCResultStore{results: map[string][]byte{}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, validationTask).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: results}

	pending, verification, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending || verification != nil {
		t.Fatalf("first PoC eval = (pending=%v, verification=%#v, err=%v), want pending PoC task", pending, verification, err)
	}

	pocTaskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, pocVerifyPhasePoC, security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "", commitSHA, testPatchVerificationImage, executablePoCCommand(artifact.PoC.Harness, artifact.PoC.Command), pocVerifyDefaultTimeout)
	pocTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: pocTaskName}, pocTask); err != nil {
		t.Fatalf("expected PoC task %s: %v", pocTaskName, err)
	}
	if !isRepositoryScanPoCVerifyTask(pocTask) {
		t.Fatal("expected created PoC task to satisfy isRepositoryScanPoCVerifyTask")
	}
	if !isConfinedVerificationTask(pocTask, false) {
		t.Fatal("expected PoC task to be classified as confined verification task")
	}

	pocTask.UID = types.UID("poc-task-uid-1")
	pocTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	pocTask.Status.Message = "job failed"
	pocTask.Status.JobName = "poc-job-1"
	pocTask.Status.JobUID = "poc-job-uid-1"
	pocTask.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	results.results[pocTask.Name] = goTestJSONRun("fail", "TestTraversalPoC")
	if err := k8sClient.Update(ctx, pocTask); err != nil {
		t.Fatal(err)
	}
	pocPodSpec := testPoCVerifyPodSpec(pocTask)
	pocJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pocTask.Status.JobName,
			Namespace:       pocTask.Namespace,
			UID:             types.UID(pocTask.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocTask, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: pocPodSpec,
			},
		},
	}
	pocPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "poc-pod-1",
			Namespace:       pocTask.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: pocJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pocJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: pocPodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: metav1.Now()},
				},
			}},
		},
	}
	if err := k8sClient.Create(ctx, pocJob); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, pocPod); err != nil {
		t.Fatal(err)
	}

	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending || verification != nil {
		t.Fatalf("second PoC eval = (pending=%v, verification=%#v, err=%v), want pending control task", pending, verification, err)
	}

	controlTaskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, pocVerifyPhaseControl, security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "", commitSHA, testPatchVerificationImage, executablePoCCommand(artifact.PoC.Harness, artifact.PoC.ControlCommand), pocVerifyDefaultTimeout)
	controlTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: controlTaskName}, controlTask); err != nil {
		t.Fatalf("expected control task %s: %v", controlTaskName, err)
	}
	controlTask.UID = types.UID("control-task-uid-1")
	controlTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	controlTask.Status.JobName = "control-job-1"
	controlTask.Status.JobUID = "control-job-uid-1"
	controlTask.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	results.results[controlTask.Name] = goTestJSONRun("pass", "TestSafeExtract")
	if err := k8sClient.Update(ctx, controlTask); err != nil {
		t.Fatal(err)
	}
	controlPodSpec := testPoCVerifyPodSpec(controlTask)
	controlJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            controlTask.Status.JobName,
			Namespace:       controlTask.Namespace,
			UID:             types.UID(controlTask.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(controlTask, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: controlPodSpec,
			},
		},
	}
	controlPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "control-pod-1",
			Namespace:       controlTask.Namespace,
			Labels:          map[string]string{batchv1.JobNameLabel: controlJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(controlJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: controlPodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", StartedAt: metav1.Now()},
				},
			}},
		},
	}
	if err := k8sClient.Create(ctx, controlJob); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, controlPod); err != nil {
		t.Fatal(err)
	}

	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || pending || verification == nil {
		t.Fatalf("final PoC eval = (pending=%v, verification=%#v, err=%v), want verified result", pending, verification, err)
	}
	if verification.Status != pocVerifyStatusVerified || verification.PoCTriggered == nil || !*verification.PoCTriggered || verification.ControlPassed == nil || !*verification.ControlPassed {
		t.Fatalf("unexpected PoC verification result: %#v", verification)
	}
}

func TestEvaluateControllerPoCVerificationRejectsZeroExitAndDisallowedHarness(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	commitSHA := strings.Repeat("e", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "poc-scan-reject",
			Namespace: "default",
			UID:       types.UID("poc-scan-reject-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessGoTest},
			},
		},
	}
	validationTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "poc-val-2", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd-poc-2", ScanRunID: "scan-poc-2", CommitSHA: commitSHA}

	results := &stubPoCResultStore{results: map[string][]byte{}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, validationTask).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: results}

	disallowed := &security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
		PoC: &security.ValidationPoC{Harness: security.PoCHarnessShell, Command: "exit 1"},
	}
	pending, verification, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, disallowed)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusSkipped {
		t.Fatalf("disallowed harness = (pending=%v, verification=%#v, err=%v), want skipped", pending, verification, err)
	}

	allowed := &security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
		PoC: &security.ValidationPoC{Harness: security.PoCHarnessGoTest, Command: "go test ./...", ExpectedExitCode: 1},
	}
	missingOracle := &security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
		PoC: &security.ValidationPoC{Harness: security.PoCHarnessGoTest, Command: "go test ./..."},
	}
	if p, v, e := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, missingOracle); e != nil || p || v == nil || v.Status != pocVerifyStatusSkipped {
		t.Fatalf("missing oracle = (pending=%v, verification=%#v, err=%v), want skipped", p, v, e)
	}
	assertShellControlAndSubPathPolicyDigest(t, reconciler, scan, validationTask, finding)
	spoofedHarness := &security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
		PoC: &security.ValidationPoC{Harness: security.PoCHarnessGoTest, Command: "sh -c 'exit 1'", ExpectedExitCode: 1},
	}
	if p, v, e := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, spoofedHarness); e != nil || p || v == nil || v.Status != pocVerifyStatusSkipped {
		t.Fatalf("spoofed harness = (pending=%v, verification=%#v, err=%v), want skipped", p, v, e)
	}
	pending, _, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, allowed)
	if err != nil || !pending {
		t.Fatalf("expected pending PoC task, got pending=%v err=%v", pending, err)
	}
	pocTaskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, pocVerifyPhasePoC, security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "", commitSHA, testPatchVerificationImage, executablePoCCommand(allowed.PoC.Harness, allowed.PoC.Command), pocVerifyDefaultTimeout)
	pocTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: pocTaskName}, pocTask); err != nil {
		t.Fatal(err)
	}
	pocTask.UID = types.UID("poc-zero-exit-uid")
	pocTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	pocTask.Status.JobName = "poc-zero-exit-job"
	pocTask.Status.JobUID = "poc-zero-exit-job-uid"
	pocTask.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	results.results[pocTask.Name] = goTestJSONRun("pass", "TestTraversalPoC")
	if err := k8sClient.Update(ctx, pocTask); err != nil {
		t.Fatal(err)
	}
	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, allowed)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusSkipped {
		t.Fatalf("unverified succeeded PoC without pod evidence = (pending=%v, verification=%#v, err=%v), want skipped", pending, verification, err)
	}
	zeroPodSpec := testPoCVerifyPodSpec(pocTask)
	createAttestedPoCVerifyJobAndPod(t, k8sClient, pocTask, zeroPodSpec, "poc-zero-exit-pod", 0, "Completed")
	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, allowed)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusFailed {
		t.Fatalf("zero-exit PoC = (pending=%v, verification=%#v, err=%v), want failed", pending, verification, err)
	}

	raw, err := json.Marshal(security.ValidationResultEnvelope{
		SchemaVersion:  security.AgentResultSchemaVersion,
		Kind:           security.AgentResultKindValidation,
		RepositoryScan: scan.Name,
		ScanID:         finding.ScanRunID,
		FindingID:      finding.ID,
		PolicyDigest:   "sha256:abc",
		Validation: security.ValidationArtifact{
			Version:         1,
			FindingID:       finding.ID,
			Status:          findingValidationStatusValidated,
			Summary:         "Agent tried to forge PoC verification",
			PoCVerification: &security.ValidationPoCVerification{Status: pocVerifyStatusVerified},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := security.ParseValidationResult(raw, security.ValidationResultExpectation{
		Binding: security.AgentResultBinding{RepositoryScan: scan.Name, ScanID: finding.ScanRunID, PolicyDigest: "sha256:abc"},
		Finding: finding,
	}); err == nil || !strings.Contains(err.Error(), "controller-owned") {
		t.Fatalf("expected agent-supplied poc_verification rejection, got %v", err)
	}
}

func TestEvaluateControllerPoCVerificationTreatsPytestHarnessErrorsAsSkipped(t *testing.T) {
	ctx := context.Background()
	commitSHA := strings.Repeat("b", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "poc-pytest", Namespace: "default", UID: types.UID("poc-pytest-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessPytest},
			},
		},
	}
	validationTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "val-pytest", Namespace: "default"},
	}
	finding := &store.Finding{
		ID:        "fnd-pytest-1",
		ScanRunID: "run-pytest-1",
		CommitSHA: commitSHA,
	}
	artifact := &security.ValidationArtifact{
		Version:   1,
		FindingID: finding.ID,
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessPytest,
			Command:          "pytest tests/test_poc.py",
			ControlCommand:   "pytest tests/test_control.py",
			ExpectedExitCode: 1,
		},
	}

	scheme := repositoryMonitorValidationRuntimeScheme(t)
	results := &stubPoCResultStore{results: map[string][]byte{}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, validationTask).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: results}

	pending, _, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending {
		t.Fatalf("initial evaluate = (pending=%v, err=%v), want pending", pending, err)
	}
	pocTaskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, pocVerifyPhasePoC, security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "", commitSHA, testPatchVerificationImage, executablePoCCommand(artifact.PoC.Harness, artifact.PoC.Command), pocVerifyDefaultTimeout)
	pocTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: pocTaskName}, pocTask); err != nil {
		t.Fatal(err)
	}
	pocTask.UID = types.UID("poc-pytest-task-uid")
	pocTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	pocTask.Status.JobName = "poc-pytest-job"
	pocTask.Status.JobUID = "poc-pytest-job-uid"
	pocTask.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	results.results[pocTask.Name] = []byte("1 error in 0.10s\n")
	if err := k8sClient.Update(ctx, pocTask); err != nil {
		t.Fatal(err)
	}
	createAttestedPoCVerifyJobAndPod(t, k8sClient, pocTask, testPoCVerifyPodSpec(pocTask), "poc-pytest-pod-2", 2, "Error")

	pending, verification, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusSkipped {
		t.Fatalf("pytest PoC exit 2 = (pending=%v, verification=%#v, err=%v), want skipped", pending, verification, err)
	}

	var pocPod corev1.Pod
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: "poc-pytest-pod-2"}, &pocPod); err != nil {
		t.Fatal(err)
	}
	pocPod.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
	results.results[pocTask.Name] = []byte("1 failed in 0.10s\n")
	if err := k8sClient.Status().Update(ctx, &pocPod); err != nil {
		t.Fatal(err)
	}
	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending {
		t.Fatalf("control dispatch = (pending=%v, verification=%#v, err=%v), want pending", pending, verification, err)
	}
	controlTaskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, pocVerifyPhaseControl, security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "", commitSHA, testPatchVerificationImage, executablePoCCommand(artifact.PoC.Harness, artifact.PoC.ControlCommand), pocVerifyDefaultTimeout)
	controlTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: controlTaskName}, controlTask); err != nil {
		t.Fatal(err)
	}
	controlTask.UID = types.UID("control-pytest-task-uid")
	controlTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	controlTask.Status.JobName = "control-pytest-job"
	controlTask.Status.JobUID = "control-pytest-job-uid"
	if err := k8sClient.Update(ctx, controlTask); err != nil {
		t.Fatal(err)
	}
	createAttestedPoCVerifyJobAndPod(t, k8sClient, controlTask, testPoCVerifyPodSpec(controlTask), "control-pytest-pod-5", 5, "Error")

	pending, verification, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusSkipped {
		t.Fatalf("pytest control exit 5 = (pending=%v, verification=%#v, err=%v), want skipped", pending, verification, err)
	}
}

func TestRepositoryScanPoCVerifyJobUsesSharedConfinement(t *testing.T) {
	ctx := context.Background()
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "poc-job", Namespace: "default", UID: types.UID("poc-job-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:      "https://github.com/orka-agents/example",
			Branch:       "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{Image: testPatchVerificationImage},
		},
	}
	valTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "val-1", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd-1", ScanRunID: "run-1"}
	task := buildDesiredPoCVerifyTask(scan, valTask, finding, pocVerifyPhasePoC, strings.Repeat("a", 40), testPatchVerificationImage, "go test ./...")
	task.UID = types.UID("poc-task-uid")
	task.Labels[labels.LabelSecurityStage] = security.StagePoCVerify

	builder := setupJobBuilder()
	builder.OutboundAccessTrustedGatewayServices = "gateway.orka-system.svc"
	builder.OutboundAccessTrustedTokenEndpointServices = "tts.orka-system.svc"
	job, err := builder.Build(ctx, task, nil, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 3 {
		t.Fatalf("init containers = %#v, want 3 confinement init containers", job.Spec.Template.Spec.InitContainers)
	}
	worker := job.Spec.Template.Spec.Containers[0]
	if len(worker.Command) != 1 || !strings.HasSuffix(worker.Command[0], "/"+repositoryMonitorValidationNetworkSandboxBinary) {
		t.Fatalf("worker command = %#v, want network sandbox binary", worker.Command)
	}
	if !pocPodSpecMatchesTask(job.Spec.Template.Spec, task) {
		t.Fatalf("rendered Job PodSpec must satisfy pocPodSpecMatchesTask; worker env=%#v", worker.Env)
	}
	overlaySpec := job.Spec.Template.Spec.DeepCopy()
	overlaySpec.Containers[0].VolumeMounts = append(overlaySpec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      "skill-injected",
		MountPath: "/workspace/.skills/injected",
	})
	if pocPodSpecMatchesTask(*overlaySpec, task) {
		t.Fatal("expected workspace overlay mount under /workspace/ to be rejected by pocPodSpecMatchesTask")
	}
	secretMountSpec := job.Spec.Template.Spec.DeepCopy()
	secretMountSpec.Containers[0].VolumeMounts = append(secretMountSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      "task-secret",
		MountPath: "/secrets/task",
		ReadOnly:  true,
	})
	if pocPodSpecMatchesTask(*secretMountSpec, task) {
		t.Fatal("expected unexpected mount such as /secrets/task to be rejected by pocPodSpecMatchesTask")
	}
	injectedOrkaEnvSpec := job.Spec.Template.Spec.DeepCopy()
	injectedOrkaEnvSpec.Containers[0].Env = append(injectedOrkaEnvSpec.Containers[0].Env, corev1.EnvVar{
		Name:  "ORKA_POC_EXIT",
		Value: "1",
	})
	if pocPodSpecMatchesTask(*injectedOrkaEnvSpec, task) {
		t.Fatal("expected arbitrary ORKA_* env var injection to be rejected by pocPodSpecMatchesTask")
	}
	injectedTraceSpec := job.Spec.Template.Spec.DeepCopy()
	injectedTraceSpec.Containers[0].Env = append(injectedTraceSpec.Containers[0].Env, corev1.EnvVar{
		Name:  workerenv.TraceParent,
		Value: "1",
	})
	if pocPodSpecMatchesTask(*injectedTraceSpec, task) {
		t.Fatal("expected injected ORKA_TRACEPARENT without matching Task annotation to be rejected")
	}
	injectedSubpathSpec := job.Spec.Template.Spec.DeepCopy()
	injectedSubpathSpec.Containers[0].Env = append(injectedSubpathSpec.Containers[0].Env, corev1.EnvVar{
		Name:  workerenv.WorkspaceSubpath,
		Value: "injected",
	})
	if pocPodSpecMatchesTask(*injectedSubpathSpec, task) {
		t.Fatal("expected injected ORKA_WORKSPACE_SUBPATH without matching workspace subpath to be rejected")
	}
	writableWorkspaceSpec := job.Spec.Template.Spec.DeepCopy()
	for i := range writableWorkspaceSpec.Containers[0].VolumeMounts {
		if writableWorkspaceSpec.Containers[0].VolumeMounts[i].MountPath == workspaceRootPath {
			writableWorkspaceSpec.Containers[0].VolumeMounts[i].ReadOnly = false
		}
	}
	if pocPodSpecMatchesTask(*writableWorkspaceSpec, task) {
		t.Fatal("expected writable /workspace mount to be rejected by pocPodSpecMatchesTask")
	}
	missingNetworkGateSpec := job.Spec.Template.Spec.DeepCopy()
	missingNetworkGateSpec.InitContainers = missingNetworkGateSpec.InitContainers[:1]
	if pocPodSpecMatchesTask(*missingNetworkGateSpec, task) {
		t.Fatal("expected PodSpec without network probe / sandbox init containers to be rejected")
	}
	if _, ok := pocTaskCommandExitCode(&corev1alpha1.Task{
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 125 (reason=Error)",
		},
	}); ok {
		t.Fatal("expected reserved sandbox exit code 125 to be rejected")
	}
	if err := security.ValidateValidationPoC(&security.ValidationPoC{
		Harness:        security.PoCHarnessGoTest,
		Command:        "go test ./...",
		ExpectedSignal: "panic: index out of range",
	}); err == nil {
		t.Fatal("expected nonempty expected_signal to be rejected until supported")
	}
	_ = corev1.Pod{}
}

func TestPhase5cSandboxWorkspaceAndPoCHandoffToPatchVerify(t *testing.T) {
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "poc-handoff", Namespace: "default", UID: types.UID("poc-handoff-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image: testPatchVerificationImage,
				SandboxWorkspaceClassRef: &corev1alpha1.WorkspaceClassReference{
					Name: "gvisor-sandbox",
				},
			},
		},
	}
	execSpec := repositoryScanValidationExecution(scan)
	if execSpec == nil || execSpec.Workspace == nil || execSpec.Workspace.ClassRef == nil || execSpec.Workspace.ClassRef.Name != "gvisor-sandbox" {
		t.Fatalf("repositoryScanValidationExecution() = %#v, want gvisor-sandbox classRef", execSpec)
	}

	valJSON, err := json.Marshal(security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-1",
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessGoTest,
			Command:          "go test ./pkg/auth -run TestPoC",
			ExpectedExitCode: 42,
		},
		PoCVerification: &security.ValidationPoCVerification{
			Status:       pocVerifyStatusVerified,
			Harness:      security.PoCHarnessGoTest,
			CommitSHA:    strings.Repeat("a", 40),
			PolicyDigest: pocExecutionPolicyDigest(scan),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	finding := &store.Finding{ID: "fnd-1", ValidationJSON: string(valJSON)}
	plans, problem := effectivePatchVerificationPlans(scan, finding)
	if problem != "" || len(plans) != 1 || !plans[0].requireFailBeforePass || !plans[0].fromPoC || plans[0].image != testPatchVerificationImage || plans[0].command != "go test -json ./pkg/auth -run TestPoC" || plans[0].expectedBaseExitCode != 42 {
		t.Fatalf("effectivePatchVerificationPlans() = (%#v, problem=%q), want single PoC plan with expected exit 42", plans, problem)
	}

	scan.Spec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:                 testPatchVerificationImage,
		Command:               "go test ./...",
		RequireFailBeforePass: false,
	}
	plans, problem = effectivePatchVerificationPlans(scan, finding)
	if problem != "" || len(plans) != 2 {
		t.Fatalf("effectivePatchVerificationPlans(both) = (%#v, problem=%q), want both operator patchVerification and PoC plans", plans, problem)
	}
	if plans[0].command != "go test -json ./..." || plans[1].command != "go test -json ./pkg/auth -run TestPoC" || plans[1].expectedBaseExitCode != 42 {
		t.Fatalf("unexpected combined plans: %#v", plans)
	}

	tightened := scan.DeepCopy()
	tightened.Spec.PoCExecution.AllowedHarnesses = []string{security.PoCHarnessPytest}
	plans, problem = effectivePatchVerificationPlans(tightened, finding)
	if problem == "" || len(plans) != 0 {
		t.Fatalf("expected tightened allowedHarnesses to fail closed with a policy error, got plans=%#v problem=%q", plans, problem)
	}

	timeoutChanged := scan.DeepCopy()
	timeoutChanged.Spec.PatchVerification = nil
	timeoutChanged.Spec.PoCExecution.Timeout = &metav1.Duration{Duration: 6 * time.Minute}
	plans, problem = effectivePatchVerificationPlans(timeoutChanged, finding)
	if problem == "" || len(plans) != 0 {
		t.Fatalf("expected stale PoC policy digest to fail closed instead of silently dropping gate, got plans=%#v problem=%q", plans, problem)
	}

	assertPoCRevalidationPreservesGate(t, scan, tightened, valJSON)

	whitespaceScan := scan.DeepCopy()
	whitespaceScan.Spec.PoCExecution.SandboxWorkspaceClassRef = &corev1alpha1.WorkspaceClassReference{Name: "   "}
	wsExec := repositoryScanValidationExecution(whitespaceScan)
	if wsExec == nil || wsExec.Workspace == nil || wsExec.Workspace.ClassRef == nil || wsExec.Workspace.ClassRef.Name != "" {
		t.Fatalf("expected whitespace sandboxWorkspaceClassRef to remain explicit so admission rejects it, got %#v", wsExec)
	}

	extScheme := repositoryMonitorValidationRuntimeScheme(t)
	extAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "ext-validator", Namespace: scan.Namespace},
		Spec: corev1alpha1.AgentSpec{
			Runtime: &corev1alpha1.AgentCLIRuntime{
				RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "ext-runtime"},
			},
		},
	}
	extClient := fake.NewClientBuilder().WithScheme(extScheme).WithObjects(extAgent).Build()
	extReconciler := &RepositoryScanReconciler{Client: extClient, APIReader: extClient, Scheme: extScheme}
	if err := extReconciler.validateSandboxWorkspaceValidationAgent(context.Background(), scan.Namespace, corev1alpha1.AgentReference{Name: extAgent.Name}); err == nil {
		t.Fatal("expected controller validation to reject external runtimeRef with sandboxWorkspaceClassRef")
	}
}

func assertPoCRevalidationPreservesGate(t *testing.T, scan, tightened *corev1alpha1.RepositoryScan, valJSON []byte) {
	t.Helper()
	reingestedScan := tightened.DeepCopy()
	reingestedScan.Spec.PatchVerification = nil
	var reingestedArtifact security.ValidationArtifact
	if err := json.Unmarshal(valJSON, &reingestedArtifact); err != nil {
		t.Fatal(err)
	}
	reingestedArtifact.PoCVerification = nil
	reconciler := &RepositoryScanReconciler{}
	pending, verification, err := reconciler.evaluateControllerPoCVerification(
		context.Background(),
		reingestedScan,
		&corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "val-reingest", Namespace: reingestedScan.Namespace}},
		&store.Finding{ID: "fnd-1", ScanRunID: "run-1", CommitSHA: strings.Repeat("a", 40), ValidationJSON: string(valJSON)},
		&reingestedArtifact,
	)
	if err != nil || pending || verification == nil || verification.Status != pocVerifyStatusSkipped {
		t.Fatalf("expected re-ingested validation under tightened allowedHarnesses to produce poc_skipped, got pending=%v verification=%#v err=%v", pending, verification, err)
	}
	reingestedArtifact.PoCVerification = verification
	reingestedJSON, err := json.Marshal(reingestedArtifact)
	if err != nil {
		t.Fatal(err)
	}
	reingestedFinding := &store.Finding{ID: "fnd-1", ValidationJSON: string(reingestedJSON)}
	plans, problem := effectivePatchVerificationPlans(reingestedScan, reingestedFinding)
	if problem == "" || len(plans) != 0 {
		t.Fatalf("expected poc_skipped receipt after validation re-ingestion to fail closed instead of dropping PoC gate, got plans=%#v problem=%q", plans, problem)
	}

	noPoCArtifact := &security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-1",
		Status:    findingValidationStatusValidated,
		Summary:   "Re-validated without repeating PoC",
	}
	priorVerifiedFinding := &store.Finding{ID: "fnd-1", CommitSHA: strings.Repeat("a", 40), ValidationJSON: string(valJSON)}
	preserveVerifiedPoCAcrossRevalidation(priorVerifiedFinding, noPoCArtifact)
	if noPoCArtifact.PoC == nil || noPoCArtifact.PoC.Command != "go test ./pkg/auth -run TestPoC" {
		t.Fatalf("expected controller-verified PoC to be preserved across no-PoC revalidation, got %#v", noPoCArtifact.PoC)
	}
	preservedReceipt := preservedValidationPoCVerification(scan, priorVerifiedFinding, noPoCArtifact)
	if preservedReceipt == nil || preservedReceipt.Status != pocVerifyStatusVerified {
		t.Fatalf("expected preserved PoC verification receipt across no-PoC revalidation, got %#v", preservedReceipt)
	}
	noPoCArtifact.PoCVerification = preservedReceipt
	noPoCJSON, err := json.Marshal(noPoCArtifact)
	if err != nil {
		t.Fatal(err)
	}
	pocOnlyScan := scan.DeepCopy()
	pocOnlyScan.Spec.PatchVerification = nil
	plans, problem = effectivePatchVerificationPlans(pocOnlyScan, &store.Finding{ID: "fnd-1", ValidationJSON: string(noPoCJSON)})
	if problem != "" || len(plans) != 1 || !plans[0].fromPoC || plans[0].command != "go test -json ./pkg/auth -run TestPoC" {
		t.Fatalf("expected PoC-only scan to retain fail->pass PoC plan after no-PoC revalidation, got plans=%#v problem=%q", plans, problem)
	}

	secondNoPoCArtifact := &security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-1",
		Status:    findingValidationStatusValidated,
		Summary:   "Second revalidation without PoC after tightened policy skipped receipt",
	}
	skippedFinding := &store.Finding{ID: "fnd-1", CommitSHA: strings.Repeat("a", 40), ValidationJSON: string(reingestedJSON)}
	preserveVerifiedPoCAcrossRevalidation(skippedFinding, secondNoPoCArtifact)
	if secondNoPoCArtifact.PoC == nil || secondNoPoCArtifact.PoC.Command != "go test ./pkg/auth -run TestPoC" {
		t.Fatalf("expected prior PoC to be preserved even across poc_skipped receipt, got %#v", secondNoPoCArtifact.PoC)
	}
	secondNoPoCArtifact.PoCVerification = preservedValidationPoCVerification(reingestedScan, skippedFinding, secondNoPoCArtifact)
	secondNoPoCJSON, err := json.Marshal(secondNoPoCArtifact)
	if err != nil {
		t.Fatal(err)
	}
	plans, problem = effectivePatchVerificationPlans(reingestedScan, &store.Finding{ID: "fnd-1", ValidationJSON: string(secondNoPoCJSON)})
	if problem == "" || len(plans) != 0 {
		t.Fatalf("expected tightened policy + second no-PoC revalidation to keep failing closed, got plans=%#v problem=%q", plans, problem)
	}

	assertPoCRevalidationAliasAndNonValidatedPreserveGate(t, scan, valJSON)
}

func assertPoCRevalidationAliasAndNonValidatedPreserveGate(t *testing.T, scan *corev1alpha1.RepositoryScan, valJSON []byte) {
	t.Helper()
	aliasNoPoC := &security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-dup-1",
		Status:    findingValidationStatusValidated,
		Summary:   "Duplicate validated without PoC",
	}
	canonicalFinding := &store.Finding{ID: "fnd-1", CommitSHA: strings.Repeat("a", 40), ValidationJSON: string(valJSON)}
	dupFinding := &store.Finding{ID: "fnd-dup-1", DuplicateOf: "fnd-1", CommitSHA: strings.Repeat("a", 40)}
	preserveVerifiedPoCAcrossRevalidation(dupFinding, aliasNoPoC)
	preserveVerifiedPoCAcrossRevalidation(canonicalFinding, aliasNoPoC)
	if aliasNoPoC.PoC == nil || aliasNoPoC.PoC.Command != "go test ./pkg/auth -run TestPoC" {
		t.Fatalf("expected duplicate alias revalidation to preserve canonical PoC, got %#v", aliasNoPoC.PoC)
	}
	aliasReceipt := preservedValidationPoCVerification(scan, canonicalFinding, aliasNoPoC)
	if aliasReceipt == nil || aliasReceipt.Status != pocVerifyStatusVerified {
		t.Fatalf("expected duplicate alias revalidation to preserve canonical PoC receipt, got %#v", aliasReceipt)
	}

	for _, status := range []string{findingValidationStatusSkipped, findingValidationStatusFailed} {
		nonValidated := &security.ValidationArtifact{
			Version:   1,
			FindingID: "fnd-1",
			Status:    status,
			Summary:   "Revalidation returned " + status + " without PoC",
		}
		preserveVerifiedPoCAcrossRevalidation(canonicalFinding, nonValidated)
		if nonValidated.PoC == nil || nonValidated.PoC.Command != "go test ./pkg/auth -run TestPoC" {
			t.Fatalf("expected %s revalidation without PoC to preserve prior PoC, got %#v", status, nonValidated.PoC)
		}
	}

	pytestScan := scan.DeepCopy()
	pytestScan.Spec.PatchVerification = nil
	pytestScan.Spec.PoCExecution.AllowedHarnesses = []string{security.PoCHarnessPytest}
	pytestValJSON, err := json.Marshal(security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-pytest",
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:        security.PoCHarnessPytest,
			Command:        "pytest -q tests/test_poc.py",
			ControlCommand: "pytest -q tests/test_ok.py",
		},
		PoCVerification: &security.ValidationPoCVerification{
			Status:       pocVerifyStatusVerified,
			Harness:      security.PoCHarnessPytest,
			CommitSHA:    strings.Repeat("a", 40),
			PolicyDigest: pocExecutionPolicyDigest(pytestScan),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pytestPlans, pytestProblem := effectivePatchVerificationPlans(pytestScan, &store.Finding{ID: "fnd-pytest", ValidationJSON: string(pytestValJSON)})
	if pytestProblem != "" || len(pytestPlans) != 1 || pytestPlans[0].expectedBaseExitCode != 1 {
		t.Fatalf("expected omitted pytest expected_exit_code to normalize to 1 for patch replay, got plans=%#v problem=%q", pytestPlans, pytestProblem)
	}
}

func TestPoCCommandMatchesHarnessRejectsGoTestExecutionOverrides(t *testing.T) {
	for _, cmd := range []string{
		"go test -exec=/bin/false ./...",
		"go test -exec /bin/false ./...",
		"go test --exec=/bin/false ./...",
		"go test '-exec=/bin/false' ./...",
		"go test \"-exec=/bin/false\" ./...",
		"go test [-]exec=/bin/false ./...",
		"go test ./internal/security -args -bogus",
		"go test -parallel=0 ./...",
		"go test -parallel 0 ./...",
		"go test -toolexec=/bin/false ./...",
		"go test -overlay=/tmp/o.json ./...",
		"go test -modfile=/tmp/go.mod ./...",
		"go test -timeout=1ns ./...",
		"go test -timeout=500ms ./...",
	} {
		if pocCommandMatchesHarness(security.PoCHarnessGoTest, cmd) {
			t.Fatalf("expected go-test harness to reject execution override command %q", cmd)
		}
	}
	for _, cmd := range []string{
		"go test",
		"go test -count=1",
		"go test -run TestTraversal",
		"go test -count=1 ./internal/archive -run TestTraversal",
	} {
		if !pocCommandMatchesHarness(security.PoCHarnessGoTest, cmd) {
			t.Fatalf("expected valid go test command %q to be allowed", cmd)
		}
	}
	for _, cmd := range []string{
		"pytest --definitely-not-a-pytest-option",
		"python3 -m pytest --rootdir=/tmp tests/",
		"pytest --maxfail=0 tests/test_poc.py",
	} {
		if pocCommandMatchesHarness(security.PoCHarnessPytest, cmd) {
			t.Fatalf("expected pytest harness to reject invalid/unrecognized option %q", cmd)
		}
	}
	for _, cmd := range []string{
		"pytest -q tests/test_poc.py",
		"python3 -m pytest -k test_traversal --maxfail=1 tests/",
	} {
		if !pocCommandMatchesHarness(security.PoCHarnessPytest, cmd) {
			t.Fatalf("expected valid pytest command %q to be allowed", cmd)
		}
	}
	for _, cmd := range []string{
		"cargo test --config target.x86_64-unknown-linux-gnu.runner=sh",
		"cargo test --manifest-path /tmp/Cargo.toml",
		"cargo test --offline; id",
	} {
		if pocCommandMatchesHarness(security.PoCHarnessCargoTest, cmd) {
			t.Fatalf("expected cargo-test harness to reject override command %q", cmd)
		}
	}
	for _, cmd := range []string{
		"cargo test --offline",
		"cargo test --offline --locked -p demo-crate -- --exact auth::tests::rejects_guest",
	} {
		if !pocCommandMatchesHarness(security.PoCHarnessCargoTest, cmd) {
			t.Fatalf("expected valid cargo test command %q to be allowed", cmd)
		}
	}
	pytestUsageTask := &corev1alpha1.Task{
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 4 (reason=Error)",
		},
	}
	if pocCommandTriggered(pytestUsageTask, security.PoCHarnessPytest, 0) {
		t.Fatal("expected pytest usage-error exit code 4 to be rejected")
	}
	if !pocTaskMessageHasDisallowedFailureReason(&corev1alpha1.Task{
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "repository validation confinement failed: NetworkPolicy missing",
		},
	}) {
		t.Fatal("expected confinement failure message to be rejected")
	}
}

func TestPoCTaskWorkerPodExecutedChecksJobOwnershipUIDAndPropagatesErrors(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "poc-task-1",
			Namespace: "default",
			UID:       types.UID("task-uid-1"),
		},
		Spec: corev1alpha1.TaskSpec{
			Type:    corev1alpha1.TaskTypeContainer,
			Image:   testPatchVerificationImage,
			Command: []string{patchVerifyShell, "-c"},
			Args:    []string{"go test -run TestTraversal ./internal/archive"},
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentRead,
				GitRepo: "https://github.com/orka-agents/example.git",
				Ref:     strings.Repeat("a", 40),
				SubPath: "service-a",
			},
		},
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "job failed: container exited with code 1 (reason=Error)",
			JobName: "poc-job-1",
			JobUID:  "job-uid-expected",
		},
	}
	matchingPodSpec := testPoCVerifyPodSpec(task)
	wrongUIDJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "poc-job-1",
			Namespace:       "default",
			UID:             types.UID("job-uid-replacement"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(task, corev1alpha1.GroupVersion.WithKind("Task"))},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: matchingPodSpec,
			},
		},
	}
	replacementPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "poc-pod-1",
			Namespace:       "default",
			Labels:          map[string]string{batchv1.JobNameLabel: wrongUIDJob.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(wrongUIDJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: matchingPodSpec,
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "worker",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: metav1.Now()},
				},
			}},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, wrongUIDJob, replacementPod).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err := reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil {
		t.Fatalf("unexpected error for UID mismatch: %v", err)
	}
	if executed {
		t.Fatal("expected replacement Job with mismatched UID to be rejected")
	}

	unownedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "poc-job-1",
			Namespace: "default",
			UID:       types.UID("job-uid-expected"),
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: matchingPodSpec,
			},
		},
	}
	unownedPod := replacementPod.DeepCopy()
	unownedPod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(unownedJob, batchv1.SchemeGroupVersion.WithKind("Job"))}
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, unownedJob, unownedPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil {
		t.Fatalf("unexpected error for unowned Job: %v", err)
	}
	if executed {
		t.Fatal("expected Job not controlled by Task to be rejected")
	}

	ownedJob := unownedJob.DeepCopy()
	ownedJob.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(task, corev1alpha1.GroupVersion.WithKind("Task"))}
	sidecarOnlyPod := unownedPod.DeepCopy()
	sidecarOnlyPod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			Name: "istio-proxy",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: metav1.Now()},
			},
		},
		{
			Name: workerContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", StartedAt: metav1.Now()},
			},
		},
	}
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, ownedJob, sidecarOnlyPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected sidecar failure with worker exit 0 to be rejected, got executed=%v err=%v", executed, err)
	}

	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, ownedJob, unownedPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || !executed {
		t.Fatalf("expected matching owned Job+Pod to pass, got executed=%v err=%v", executed, err)
	}

	tamperedJob := ownedJob.DeepCopy()
	tamperedJob.Spec.Template.Spec.Containers[0].Args = []string{repositoryMonitorValidationSandboxWorkerMode, patchVerifyShell, "-c", "exit 1"}
	tamperedPod := unownedPod.DeepCopy()
	tamperedPod.Spec.Containers[0].Args = []string{repositoryMonitorValidationSandboxWorkerMode, patchVerifyShell, "-c", "exit 1"}
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, tamperedJob, tamperedPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected tampered Job/Pod command to be rejected, got executed=%v err=%v", executed, err)
	}

	tamperedRefJob := ownedJob.DeepCopy()
	tamperedRefJob.Spec.Template.Spec.InitContainers[0].Env[1].Value = strings.Repeat("b", 40)
	tamperedRefPod := unownedPod.DeepCopy()
	tamperedRefPod.Spec.InitContainers[0].Env[1].Value = strings.Repeat("b", 40)
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, tamperedRefJob, tamperedRefPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected tampered workspace ref in Job/Pod to be rejected, got executed=%v err=%v", executed, err)
	}

	tamperedPathJob := ownedJob.DeepCopy()
	tamperedPathJob.Spec.Template.Spec.Containers[0].Env = append(tamperedPathJob.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "GOFLAGS", Value: "-exec=/bin/false"})
	tamperedPathPod := unownedPod.DeepCopy()
	tamperedPathPod.Spec.Containers[0].Env = append(tamperedPathPod.Spec.Containers[0].Env, corev1.EnvVar{Name: "GOFLAGS", Value: "-exec=/bin/false"})
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, tamperedPathJob, tamperedPathPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected GOFLAGS override in Job/Pod to be rejected, got executed=%v err=%v", executed, err)
	}

	tamperedEnvFromJob := ownedJob.DeepCopy()
	tamperedEnvFromJob.Spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "evil"}}}}
	tamperedEnvFromPod := unownedPod.DeepCopy()
	tamperedEnvFromPod.Spec.Containers[0].EnvFrom = tamperedEnvFromJob.Spec.Template.Spec.Containers[0].EnvFrom
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, tamperedEnvFromJob, tamperedEnvFromPod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected EnvFrom injection in Job/Pod to be rejected, got executed=%v err=%v", executed, err)
	}

	rogueVolumePod := unownedPod.DeepCopy()
	rogueVolumePod.Spec.Volumes = append(rogueVolumePod.Spec.Volumes, corev1.Volume{
		Name: "rogue-sandbox",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
	k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, ownedJob, rogueVolumePod).Build()
	reconciler = &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	executed, err = reconciler.pocTaskWorkerPodExecuted(ctx, task)
	if err != nil || executed {
		t.Fatalf("expected Pod with mismatched Volumes vs Job template to be rejected, got executed=%v err=%v", executed, err)
	}

	scanMutated := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "poc-subpath", Namespace: "default", UID: types.UID("poc-subpath-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:      "https://github.com/orka-agents/example",
			Branch:       "main",
			SubPath:      "service-b",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{Image: testPatchVerificationImage},
		},
	}
	frozenValTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "val-frozen", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentRead,
				GitRepo: "https://github.com/orka-agents/example.git",
				Branch:  "main",
				SubPath: "service-a",
			},
		},
	}
	desiredReplay := buildDesiredPoCVerifyTask(scanMutated, frozenValTask, &store.Finding{ID: "fnd-sub", ScanRunID: "run-sub"}, pocVerifyPhasePoC, strings.Repeat("c", 40), testPatchVerificationImage, "go test ./...")
	if desiredReplay.Spec.Workspace == nil || desiredReplay.Spec.Workspace.SubPath != "service-a" {
		t.Fatalf("expected replay workspace to preserve validation frozen subPath service-a, got %#v", desiredReplay.Spec.Workspace)
	}

	noJobTask := task.DeepCopy()
	noJobTask.Status.JobName = ""
	noJobTask.Status.JobUID = ""
	if executed, err := reconciler.pocTaskWorkerPodExecuted(ctx, noJobTask); err != nil || executed {
		t.Fatalf("expected missing JobName to fail closed, got executed=%v err=%v", executed, err)
	}

	transientErr := errors.New("transient apiserver timeout")
	errClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(task, ownedJob).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return transientErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	reconciler = &RepositoryScanReconciler{Client: errClient, APIReader: errClient, Scheme: scheme}
	if executed, err := reconciler.pocTaskWorkerPodExecuted(ctx, task); !errors.Is(err, transientErr) || executed {
		t.Fatalf("expected transient Job GET error to propagate, got executed=%v err=%v", executed, err)
	}
}

type stubPoCResultStore struct {
	results map[string][]byte
	err     error
}

func (s *stubPoCResultStore) SaveResult(context.Context, string, string, []byte) error { return nil }
func (s *stubPoCResultStore) GetResult(_ context.Context, _, name string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	result, ok := s.results[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	return result, nil
}
func (s *stubPoCResultStore) DeleteResult(context.Context, string, string) error { return nil }

func TestEvaluateControllerPoCVerificationCargoTestLifecycle(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	commitSHA := strings.Repeat("a", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "cargo-poc", Namespace: "default", UID: types.UID("cargo-poc-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessCargoTest},
			},
		},
	}
	validationTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "val-cargo", Namespace: "default"},
	}
	finding := &store.Finding{ID: "fnd-cargo", ScanRunID: "run-cargo", CommitSHA: commitSHA}
	baseArtifact := func(controlCmd string) *security.ValidationArtifact {
		return &security.ValidationArtifact{
			Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, Summary: "Confirmed",
			PoC: &security.ValidationPoC{
				Harness:          security.PoCHarnessCargoTest,
				Command:          "cargo test --offline auth::tests::rejects_guest",
				ControlCommand:   controlCmd,
				ExpectedExitCode: 101,
			},
		}
	}

	buildPoCTask := func(k8sClient client.Client, phase corev1alpha1.TaskPhase, exitCode int32, reason string, cmd string, stepPhase string) *corev1alpha1.Task {
		task := buildDesiredPoCVerifyTask(scan, validationTask, finding, stepPhase, commitSHA, testPatchVerificationImage, cmd)
		task.UID = types.UID("uid-" + stepPhase)
		task.Status = corev1alpha1.TaskStatus{
			Phase:     phase,
			JobName:   task.Name + "-job",
			JobUID:    "job-uid-" + stepPhase,
			ResultRef: &corev1alpha1.ResultReference{Available: true},
		}
		if err := k8sClient.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		createAttestedPoCVerifyJobAndPod(t, k8sClient, task, testPoCVerifyPodSpec(task), task.Name+"-pod", exitCode, reason)
		return task
	}

	t.Run("exit 101 with failing assertion output verifies PoC", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		pocTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		resStore := &stubPoCResultStore{results: map[string][]byte{
			pocTask.Name: []byte("running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"),
		}}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(""))
		if err != nil || pending || ver == nil || ver.Status != pocVerifyStatusVerified {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want poc_verified", pending, ver, err)
		}
	})

	t.Run("exit 101 with compile error is inconclusive", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		pocTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		resStore := &stubPoCResultStore{results: map[string][]byte{
			pocTask.Name: []byte("error[E0425]: cannot find value `x`\nerror: could not compile `demo` (lib test) due to 1 previous error\n"),
		}}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(""))
		if err != nil || pending || ver == nil || ver.Status != pocVerifyStatusSkipped {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want poc_skipped", pending, ver, err)
		}
		if !strings.Contains(ver.Reason, security.VerificationFailureClassBuildFailed) || strings.Contains(ver.Reason, "did not exit with the expected non-zero code") {
			t.Fatalf("expected build_failed classifier reason instead of exit-mismatch reason, got %q", ver.Reason)
		}
	})

	t.Run("exit 101 with missing offline dependencies maps to poc_skipped", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		pocTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		resStore := &stubPoCResultStore{results: map[string][]byte{
			pocTask.Name: []byte("error: failed to download `serde v1.0.219`\nCaused by:\n  attempting to make an HTTP request, but --offline was specified\n"),
		}}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(""))
		if err != nil || pending || ver == nil || ver.Status != pocVerifyStatusSkipped {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want poc_skipped", pending, ver, err)
		}
	})

	t.Run("result store read error propagates for controller retry", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		readErr := errors.New("temporary result store error")
		resStore := &stubPoCResultStore{err: readErr}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(""))
		if !errors.Is(err, readErr) || pending || ver != nil {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want propagated error without receipt", pending, ver, err)
		}
	})

	t.Run("cargo control command executing zero tests is inconclusive", func(t *testing.T) {
		controlCmd := "cargo test --offline -- --exact nonexistent_test"
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		pocTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		ctrlTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseSucceeded, 0, "Completed", controlCmd, pocVerifyPhaseControl)
		resStore := &stubPoCResultStore{results: map[string][]byte{
			pocTask.Name:  []byte("running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"),
			ctrlTask.Name: []byte("running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n"),
		}}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(controlCmd))
		if err != nil || pending || ver == nil || ver.Status != pocVerifyStatusSkipped {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want poc_skipped for zero-test control", pending, ver, err)
		}
	})

	t.Run("cargo control command without available result maps to poc_skipped", func(t *testing.T) {
		controlCmd := "cargo test --offline -- --exact auth::tests::allows_admin"
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
		pocTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseFailed, 101, "Error", "cargo test --offline auth::tests::rejects_guest", pocVerifyPhasePoC)
		ctrlTask := buildPoCTask(k8sClient, corev1alpha1.TaskPhaseSucceeded, 0, "Completed", controlCmd, pocVerifyPhaseControl)
		ctrlTask.Status.ResultRef = nil
		if err := k8sClient.Update(ctx, ctrlTask); err != nil {
			t.Fatal(err)
		}
		resStore := &stubPoCResultStore{results: map[string][]byte{
			pocTask.Name: []byte("running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"),
		}}
		reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: resStore}
		pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, baseArtifact(controlCmd))
		if err != nil || pending || ver == nil || ver.Status != pocVerifyStatusSkipped {
			t.Fatalf("got (pending=%v, ver=%#v, err=%v), want poc_skipped when control output is unavailable", pending, ver, err)
		}
	})
}

func TestPoCHarnessAllowedDefaultsExcludeCargoTest(t *testing.T) {
	spec := &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image: testPatchVerificationImage,
	}
	if pocHarnessAllowed(spec, security.PoCHarnessCargoTest) {
		t.Fatal("expected omitted allowedHarnesses to reject cargo-test")
	}
	if !pocHarnessAllowed(spec, security.PoCHarnessGoTest) ||
		!pocHarnessAllowed(spec, security.PoCHarnessPytest) ||
		!pocHarnessAllowed(spec, security.PoCHarnessShell) {
		t.Fatal("expected omitted allowedHarnesses to preserve go-test, pytest, and sh defaults")
	}
	spec.AllowedHarnesses = []string{security.PoCHarnessCargoTest}
	if !pocHarnessAllowed(spec, security.PoCHarnessCargoTest) {
		t.Fatal("expected explicit allowedHarnesses entry to permit cargo-test")
	}
}

func TestPoCTaskWorkerPodExitCodeRejectsAmbiguousPods(t *testing.T) {
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	ctx := context.Background()
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-pod-select",
			Namespace: "default",
			UID:       types.UID("scan-pod-select-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/example/rust-app.git",
			Branch:  "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessCargoTest},
			},
		},
	}
	validationTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "val-pod-select", Namespace: "default"},
	}
	task := buildDesiredPoCVerifyTask(scan, validationTask, &store.Finding{ID: "fnd-pod-select"}, pocVerifyPhasePoC, "0123456789abcdef0123456789abcdef01234567", testPatchVerificationImage, "cargo test --offline")
	task.UID = types.UID("task-pod-select-uid")
	task.Status = corev1alpha1.TaskStatus{
		Phase:   corev1alpha1.TaskPhaseFailed,
		JobName: task.Name + "-job",
		JobUID:  "job-pod-select-uid",
	}
	podSpec := testPoCVerifyPodSpec(task)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      task.Status.JobName,
			Namespace: task.Namespace,
			UID:       types.UID(task.Status.JobUID),
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(task, corev1alpha1.GroupVersion.WithKind("Task")),
			},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: podSpec},
		},
	}
	now := time.Now().UTC()
	olderPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "a-older-pod",
			Namespace:         task.Namespace,
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Minute)),
			Labels:            map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: podSpec,
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:   2,
						Reason:     "Error",
						StartedAt:  metav1.NewTime(now.Add(-2 * time.Minute)),
						FinishedAt: metav1.NewTime(now.Add(-time.Minute)),
					},
				},
			}},
		},
	}
	newerPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "z-newer-pod",
			Namespace:         task.Namespace,
			CreationTimestamp: metav1.NewTime(now.Add(-30 * time.Second)),
			Labels:            map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: podSpec,
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: workerContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:   101,
						Reason:     "Error",
						StartedAt:  metav1.NewTime(now.Add(-30 * time.Second)),
						FinishedAt: metav1.NewTime(now.Add(-5 * time.Second)),
					},
				},
			}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, task, job, olderPod, newerPod).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	code, ok, err := reconciler.pocTaskWorkerPodExitCode(ctx, task)
	if err != nil {
		t.Fatalf("pocTaskWorkerPodExitCode(two controlled pods) error = %v", err)
	}
	if ok || code != 0 {
		t.Fatalf("pocTaskWorkerPodExitCode(two controlled pods) = (%d, %v), want (0, false) to fail closed on ambiguous pods", code, ok)
	}

	uncontrolledPod := newerPod.DeepCopy()
	uncontrolledPod.Name = "z-uncontrolled-pod"
	uncontrolledPod.OwnerReferences = nil
	k8sClient2 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, task, job, olderPod, uncontrolledPod).Build()
	reconciler2 := &RepositoryScanReconciler{Client: k8sClient2, APIReader: k8sClient2, Scheme: scheme}
	code, ok, err = reconciler2.pocTaskWorkerPodExitCode(ctx, task)
	if err != nil {
		t.Fatalf("pocTaskWorkerPodExitCode(uncontrolled pod) error = %v", err)
	}
	if ok || code != 0 {
		t.Fatalf("pocTaskWorkerPodExitCode(uncontrolled pod) = (%d, %v), want (0, false) when extra labeled pod exists", code, ok)
	}
}

func TestEvaluateControllerPoCVerificationResolvesDepsAndEnvtestBackend(t *testing.T) {
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	ctx := context.Background()
	commitSHA := "0123456789abcdef0123456789abcdef01234567"
	profile := verificationProfileFixture("go-envtest-v1", testPatchVerificationImage)
	catalog, err := security.NewVerificationProfileCatalog([]security.VerificationProfile{profile})
	if err != nil {
		t.Fatalf("NewVerificationProfileCatalog() error = %v", err)
	}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-poc-deps",
			Namespace: "default",
			UID:       types.UID("scan-poc-deps-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/example/gatekeeper",
			Branch:  "master",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Profile: "go-envtest-v1",
				DependencyResolution: &corev1alpha1.RepositoryScanDependencyResolutionSpec{
					Ecosystem:       security.DependencyEcosystemGoMod,
					MirrorURL:       "https://proxy.golang.org",
					ResolverImage:   testPatchVerificationImage,
					BundleClaimName: "gatekeeper-dep-bundles",
				},
			},
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessGoTest, security.PoCHarnessShell},
			},
		},
	}
	validationTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "val-poc-deps",
			Namespace: "default",
		},
	}
	finding := &store.Finding{
		ID:        "fnd-poc-deps",
		ScanRunID: "scan-1",
		CommitSHA: commitSHA,
	}
	artifact := &security.ValidationArtifact{
		Version:   1,
		FindingID: finding.ID,
		Status:    findingValidationStatusValidated,
		Summary:   "reproduced",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessShell,
			Command:          "go test ./pkg/gator/... && exit 1",
			ControlCommand:   "go test ./pkg/gator/...",
			ExpectedExitCode: 1,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	reconciler := &RepositoryScanReconciler{
		Client:                     k8sClient,
		APIReader:                  k8sClient,
		Scheme:                     scheme,
		VerificationProfileCatalog: catalog,
	}

	pending, ver, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending || ver != nil {
		t.Fatalf("first reconcile = (pending=%v, ver=%#v, err=%v), want pending dependency resolver", pending, ver, err)
	}
	var tasks corev1alpha1.TaskList
	if err := k8sClient.List(ctx, &tasks, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	if len(tasks.Items) != 1 || tasks.Items[0].Labels[labels.LabelSecurityStage] != security.StageDependencyResolve {
		t.Fatalf("expected 1 dependency-resolve task, got %#v", tasks.Items)
	}
	depTask := tasks.Items[0].DeepCopy()
	depDigest := depTask.Annotations[labels.AnnotationDependencyBundleDigest]
	if depDigest == "" {
		t.Fatal("expected dependency-resolve task to record dependency bundle digest")
	}
	depTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if err := k8sClient.Update(ctx, depTask); err != nil {
		t.Fatal(err)
	}

	pending, ver, err = reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
	if err != nil || !pending || ver != nil {
		t.Fatalf("second reconcile = (pending=%v, ver=%#v, err=%v), want pending poc-verify task", pending, ver, err)
	}
	if err := k8sClient.List(ctx, &tasks, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	var pocTask *corev1alpha1.Task
	for i := range tasks.Items {
		if tasks.Items[i].Labels[labels.LabelSecurityStage] == security.StagePoCVerify {
			pocTask = tasks.Items[i].DeepCopy()
		}
	}
	if pocTask == nil {
		t.Fatalf("expected poc-verify task to be created after dependency resolution succeeded")
	}
	if pocTask.Annotations[labels.AnnotationDependencyBundleClaim] != "gatekeeper-dep-bundles" ||
		pocTask.Annotations[labels.AnnotationDependencyBundleDigest] != depDigest ||
		pocTask.Annotations[labels.AnnotationDependencyBundleEcosystem] != security.DependencyEcosystemGoMod {
		t.Fatalf("unexpected PoC dependency annotations: %#v", pocTask.Annotations)
	}
	if pocTask.Annotations[labels.AnnotationVerificationBackend] != security.VerificationBackendEnvtestK8sJob {
		t.Fatalf("expected envtest backend annotation on PoC task, got %#v", pocTask.Annotations)
	}

	pocTask.UID = types.UID("poc-task-deps-uid")
	builder := setupJobBuilder()
	job, err := builder.Build(ctx, pocTask, nil, nil)
	if err != nil {
		t.Fatalf("Build(pocTask) error = %v", err)
	}
	if got := job.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]; got.Cmp(defaultVerificationTaskResourceMemoryLimit) != 0 {
		t.Fatalf("expected PoC verify Job memory limit %s, got %s", defaultVerificationTaskResourceMemoryLimit.String(), got.String())
	}
	if got := job.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]; got.Cmp(defaultVerificationTaskResourceCPULimit) != 0 {
		t.Fatalf("expected PoC verify Job CPU limit %s, got %s", defaultVerificationTaskResourceCPULimit.String(), got.String())
	}
	if !pocPodSpecMatchesTask(job.Spec.Template.Spec, pocTask) {
		t.Fatal("expected pocPodSpecMatchesTask to accept PoC Job with offline dependency bundle and envtest loopback sandbox")
	}

	assertPoCPolicyDigestCoversExecutionBindings(t, scan, catalog, finding, artifact, commitSHA)
}

func assertPoCPolicyDigestCoversExecutionBindings(
	t *testing.T,
	scan *corev1alpha1.RepositoryScan,
	catalog *security.VerificationProfileCatalog,
	finding *store.Finding,
	artifact *security.ValidationArtifact,
	commitSHA string,
) {
	t.Helper()
	baseScan := scan.DeepCopy()
	baseScan.Spec.PatchVerification = nil
	baseDigest := pocExecutionPolicyDigestWithCatalog(baseScan, catalog)
	envtestOnlyScan := scan.DeepCopy()
	envtestOnlyScan.Spec.PatchVerification.DependencyResolution = nil
	envtestDigest := pocExecutionPolicyDigestWithCatalog(envtestOnlyScan, catalog)
	fullDigest := pocExecutionPolicyDigestWithCatalog(scan, catalog)
	if baseDigest == envtestDigest {
		t.Fatal("expected pocExecutionPolicyDigestWithCatalog to change when switching to same-image envtest profile")
	}
	if envtestDigest == fullDigest {
		t.Fatal("expected pocExecutionPolicyDigestWithCatalog to change when adding offline dependency resolution")
	}
	priorArtifact := *artifact
	priorArtifact.PoCVerification = &security.ValidationPoCVerification{
		Status:       pocVerifyStatusVerified,
		Harness:      artifact.PoC.Harness,
		CommitSHA:    commitSHA,
		PolicyDigest: baseDigest,
	}
	priorJSON, err := json.Marshal(&priorArtifact)
	if err != nil {
		t.Fatal(err)
	}
	priorFinding := &store.Finding{ID: finding.ID, CommitSHA: commitSHA, ValidationJSON: string(priorJSON)}
	if preserved := preservedValidationPoCVerificationWithCatalog(scan, priorFinding, artifact, catalog); preserved != nil {
		t.Fatalf("expected stale PoC receipt without dependency/envtest bindings not to be preserved, got %#v", preserved)
	}
	if _, _, _, _, problem, ok := validatedFindingPoCCommandWithCatalog(scan, priorFinding, catalog); ok || problem == "" {
		t.Fatalf("expected stale PoC receipt without dependency/envtest bindings to be rejected for patch handoff, got ok=%v problem=%q", ok, problem)
	}
}

func goTestJSONRun(outcome, name string) []byte {
	return []byte(`{"Action":"start","Package":"example.com/pkg"}
{"Action":"run","Package":"example.com/pkg","Test":"` + name + `"}
{"Action":"` + outcome + `","Package":"example.com/pkg","Test":"` + name + `"}
{"Action":"` + outcome + `","Package":"example.com/pkg"}
`)
}

func TestEvaluateControllerPoCVerificationRequiresTestEvidence(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	commitSHA := strings.Repeat("a", 40)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "evidence", Namespace: "default", UID: "evidence-uid"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example", Branch: "main",
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{Image: testPatchVerificationImage},
		},
	}
	validationTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "val", Namespace: "default"}}
	finding := &store.Finding{ID: "fnd", ScanRunID: "run", CommitSHA: commitSHA}
	goPoC := security.ValidationPoC{Harness: security.PoCHarnessGoTest, Command: "go test ./a -run TestX", ExpectedExitCode: 1}
	pytestPoC := security.ValidationPoC{Harness: security.PoCHarnessPytest, Command: "pytest test_x.py", ExpectedExitCode: 1}
	shell := func(command string) security.ValidationPoC {
		return security.ValidationPoC{Harness: security.PoCHarnessShell, Command: command, ControlCommand: "./control.sh", ExpectedExitCode: 1}
	}
	for name, tc := range map[string]struct {
		poc    security.ValidationPoC
		exit   int32
		output string
		want   string
		reason string
	}{
		"go assertion":             {goPoC, 1, string(goTestJSONRun("fail", "TestX")), pocVerifyStatusVerified, ""},
		"go build failure":         {goPoC, 1, "# a\na.go:3: undefined: y\nFAIL\ta [build failed]\nFAIL\n", pocVerifyStatusSkipped, security.VerificationFailureClassBuildFailed},
		"go missing module":        {goPoC, 1, "a.go:3:8: module lookup disabled by GOPROXY=off\nFAIL\ta [setup failed]\n", pocVerifyStatusSkipped, security.VerificationFailureClassMissingDeps},
		"go without output":        {goPoC, 1, "", pocVerifyStatusSkipped, security.VerificationFailureClassUnavailable},
		"go passes":                {goPoC, 0, string(goTestJSONRun("pass", "TestX")), pocVerifyStatusFailed, "exited 0"},
		"go matches no test":       {goPoC, 0, `{"Action":"pass","Package":"a"}`, pocVerifyStatusSkipped, security.VerificationFailureClassZeroTests},
		"pytest assertion":         {pytestPoC, 1, "1 failed in 0.10s\n", pocVerifyStatusVerified, ""},
		"pytest fixture error":     {pytestPoC, 1, "1 error in 0.10s\n", pocVerifyStatusSkipped, security.VerificationFailureClassSetupFailed},
		"shell hides go test":      {shell("go test ./a >/dev/null 2>&1"), 1, "", pocVerifyStatusSkipped, security.VerificationFailureClassSetupFailed},
		"shell does not compile":   {shell("go run /tmp/poc/main.go"), 1, "# command-line-arguments\n/tmp/poc/main.go:5:15: undefined: x\n", pocVerifyStatusSkipped, security.VerificationFailureClassSetupFailed},
		"stored output is missing": {goPoC, 1, "<missing>", pocVerifyStatusSkipped, security.VerificationFailureClassUnavailable},
		"shell command is missing": {shell("./poc.sh"), 127, "", pocVerifyStatusSkipped, ""},
	} {
		t.Run(name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
			command := executablePoCCommand(tc.poc.Harness, tc.poc.Command)
			task := buildDesiredPoCVerifyTask(scan, validationTask, finding, pocVerifyPhasePoC, commitSHA, testPatchVerificationImage, command)
			task.UID = "poc-uid"
			task.Status = corev1alpha1.TaskStatus{
				Phase: corev1alpha1.TaskPhaseFailed, JobName: task.Name + "-job", JobUID: "poc-job-uid",
				ResultRef: &corev1alpha1.ResultReference{Available: true},
			}
			if tc.exit == 0 {
				task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			}
			if err := k8sClient.Create(ctx, task); err != nil {
				t.Fatal(err)
			}
			createAttestedPoCVerifyJobAndPod(t, k8sClient, task, testPoCVerifyPodSpec(task), task.Name+"-pod", tc.exit, "Error")
			reconciler := &RepositoryScanReconciler{
				Client: k8sClient, APIReader: k8sClient, Scheme: scheme,
				ResultStore: &stubPoCResultStore{results: map[string][]byte{task.Name: []byte(tc.output)}},
			}
			if tc.output == "<missing>" {
				reconciler.ResultStore = &stubPoCResultStore{}
			}
			artifact := &security.ValidationArtifact{Version: 1, FindingID: finding.ID, Status: findingValidationStatusValidated, PoC: &tc.poc}
			pending, got, err := reconciler.evaluateControllerPoCVerification(ctx, scan, validationTask, finding, artifact)
			if err != nil || pending || got == nil || got.Status != tc.want || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("got pending=%v %+v err=%v, want %s with %q", pending, got, err, tc.want, tc.reason)
			}
		})
	}
}

func TestSkippedPoCReceiptIsRetriedOnlyByANewerValidation(t *testing.T) {
	checked := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	validation := func(offset time.Duration) *corev1alpha1.Task {
		return &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(checked.Add(offset))}}
	}
	skipped := &security.ValidationPoCVerification{Status: pocVerifyStatusSkipped, CheckedAt: checked.Format(time.RFC3339)}
	if !skippedPoCReceiptSuperseded(skipped, validation(time.Minute)) {
		t.Fatal("a new validation must retry a skipped PoC")
	}
	if skippedPoCReceiptSuperseded(skipped, validation(-time.Minute)) {
		t.Fatal("ingesting the original validation again must keep its receipt")
	}
	verified := &security.ValidationPoCVerification{Status: pocVerifyStatusVerified, CheckedAt: skipped.CheckedAt}
	if skippedPoCReceiptSuperseded(verified, validation(time.Minute)) {
		t.Fatal("a verified receipt must be kept")
	}
}

func TestCargoPoCRejectsExitCodesCargoTestNeverUses(t *testing.T) {
	scan := &corev1alpha1.RepositoryScan{Spec: corev1alpha1.RepositoryScanSpec{PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image: testPatchVerificationImage, AllowedHarnesses: []string{security.PoCHarnessCargoTest},
	}}}
	finding := &store.Finding{CommitSHA: strings.Repeat("a", 40)}
	for code, accepted := range map[int]bool{1: false, 101: true} {
		rejected := preflightControllerPoCVerification(scan, finding, &security.ValidationPoC{
			Harness: security.PoCHarnessCargoTest, Command: "cargo test --offline", ExpectedExitCode: code,
		}, "")
		if (rejected == nil) != accepted || (rejected != nil && rejected.Status != pocVerifyStatusSkipped) {
			t.Fatalf("expected exit code %d: %+v", code, rejected)
		}
	}
}
