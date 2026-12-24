/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

func TestSeparateDependencyResolverJobAndReadOnlyOfflineMount(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	baseSHA := strings.Repeat("a", 40)
	patchedSHA := strings.Repeat("b", 40)
	depSpec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
		Ecosystem:       security.DependencyEcosystemGoMod,
		MirrorURL:       "https://proxy.internal.example",
		ResolverImage:   testPatchVerificationImage,
		BundleClaimName: "tenant-a-deps",
	}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-deps", Namespace: "tenant-a", UID: types.UID("scan-deps-uid")},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			SubPath: "services/api",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image:                 testPatchVerificationImage,
				Command:               "go test -json ./...",
				RequireFailBeforePass: false,
				DependencyResolution:  depSpec,
			},
		},
	}
	patchTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch-1", Namespace: "tenant-a"}}
	finding := &store.Finding{ID: "fnd-1", ScanRunID: "run-1"}
	plan, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, nil)
	if errMsg != "" {
		t.Fatalf("resolvePatchVerificationStepFromSpec failed: %s", errMsg)
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}

	pending, _, problem, err := reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
	if err != nil || problem != "" || !pending {
		t.Fatalf("expected pending dependency resolver task, got pending=%v problem=%q err=%v", pending, problem, err)
	}

	expectedResolver, digest, err := buildDesiredDependencyResolverTask(scan, depSpec, patchVerifyPhasePatched, patchedSHA, true)
	if err != nil {
		t.Fatalf("buildDesiredDependencyResolverTask failed: %v", err)
	}
	resolverTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: expectedResolver.Name}, resolverTask); err != nil {
		t.Fatalf("expected separate dependency resolver task %s: %v", expectedResolver.Name, err)
	}
	if !isRepositoryScanDependencyResolverTask(resolverTask) || isRepositoryScanPatchVerifyTask(resolverTask) {
		t.Fatalf("resolver task classification invalid")
	}

	jb := NewJobBuilder(k8sClient)
	resolverJob, err := jb.Build(ctx, resolverTask, nil, nil)
	if err != nil {
		t.Fatalf("build resolver job failed: %v", err)
	}
	assertDependencyResolverJobMount(t, resolverJob)

	resolverTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if err := k8sClient.Update(ctx, resolverTask); err != nil {
		t.Fatal(err)
	}
	pending, _, problem, err = reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
	if err != nil || problem != "" || !pending {
		t.Fatalf("expected pending offline patch verify task after resolver succeeds, got pending=%v problem=%q err=%v", pending, problem, err)
	}

	patchedTaskName := patchVerifyTaskNameWithBindings(scan.Name, finding.ID, patchTask.Name, patchVerifyPhasePatched, patchedSHA, plan.image, plan.command, plan.platform, plan.backend, depSpec.BundleClaimName, depSpec.Ecosystem, digest, plan.timeout)
	patchedTask := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: patchedTaskName}, patchedTask); err != nil {
		t.Fatalf("expected offline patch verify task %s: %v", patchedTaskName, err)
	}
	if patchedTask.Annotations[labels.AnnotationDependencyBundleDigest] != digest {
		t.Fatalf("expected dependency digest annotation %q, got %q", digest, patchedTask.Annotations[labels.AnnotationDependencyBundleDigest])
	}
	patchedTask.UID = types.UID("patched-task-uid")

	verifyJob, err := jb.Build(ctx, patchedTask, nil, nil)
	if err != nil {
		t.Fatalf("build offline verify job failed: %v", err)
	}
	assertOfflineVerifyJobBundleMount(t, verifyJob, digest)
	assertOfflineVerifyJobRejectsTamperedBundleBindings(t, verifyJob, patchedTask, scan, depSpec, patchedSHA, digest)

	patchedTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	reconciler.ResultStore = &stubPrePushResultStore{}
	saveVerificationOutput(t, reconciler.ResultStore, patchedTask, "{\"Action\":\"run\",\"Package\":\"pkg\",\"Test\":\"TestSum\"}\n{\"Action\":\"pass\",\"Package\":\"pkg\",\"Test\":\"TestSum\"}")
	if err := k8sClient.Update(ctx, patchedTask); err != nil {
		t.Fatal(err)
	}
	pending, verification, problem, err := reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseSHA, patchedSHA, plan)
	if err != nil || problem != "" || pending {
		t.Fatalf("expected verified completion, got pending=%v problem=%q err=%v", pending, problem, err)
	}
	if verification == nil || verification.DependencyDigest != digest || verification.PatchedEvidence == nil || verification.PatchedEvidence.DependencyDigest != digest {
		t.Fatalf("expected dependency digest %q recorded in verification evidence, got %+v", digest, verification)
	}

	depPending, depDigest, depProblem, depErr := reconciler.ensureDependencyBundleResolved(ctx, scan, depSpec, patchVerifyPhasePatched, patchedSHA, true, time.Time{})
	if depErr != nil || depPending || depProblem != "" || depDigest != digest {
		t.Fatalf("expected shared dependency resolver task reuse without mismatch, got pending=%v digest=%q problem=%q err=%v", depPending, depDigest, depProblem, depErr)
	}
}

func assertDependencyResolverJobMount(t *testing.T, resolverJob *batchv1.Job) {
	t.Helper()
	foundBoundedTmp := false
	for _, v := range resolverJob.Spec.Template.Spec.Volumes {
		if v.Name == runtimePoolTempVolume && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil && v.EmptyDir.SizeLimit.Cmp(repositoryValidationTmpSizeLimit) == 0 {
			foundBoundedTmp = true
		}
	}
	if !foundBoundedTmp {
		t.Fatalf("expected bounded /tmp EmptyDir (%s) on dependency resolver Job, got %+v", repositoryValidationTmpSizeLimit.String(), resolverJob.Spec.Template.Spec.Volumes)
	}
	for _, m := range resolverJob.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == dependencyBundleVolumeName && m.MountPath == security.DependencyBundleMountPath && !m.ReadOnly {
			return
		}
	}
	t.Fatalf("expected writable dependency bundle mount on separate resolver Job, got %+v", resolverJob.Spec.Template.Spec.Containers[0].VolumeMounts)
}

func assertOfflineVerifyJobBundleMount(t *testing.T, verifyJob *batchv1.Job, digest string) {
	t.Helper()
	foundROBundle := false
	for _, m := range verifyJob.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == dependencyBundleVolumeName && m.MountPath == security.DependencyBundleMountPath && m.ReadOnly && m.SubPath == security.DependencyBundleSubDir(digest) {
			foundROBundle = true
		}
	}
	foundOfflineGoMod := false
	foundLocalFileProxy := false
	for _, e := range verifyJob.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "GOMODCACHE" && e.Value == "/tmp/orka-gomodcache" {
			foundOfflineGoMod = true
		}
		if e.Name == "GOPROXY" && e.Value == "file://"+security.DependencyBundleMountPath+"/mod/cache/download" {
			foundLocalFileProxy = true
		}
	}
	if !foundROBundle || !foundOfflineGoMod || !foundLocalFileProxy {
		t.Fatalf("expected read-only subPath bundle mount, local GOMODCACHE, and file:// GOPROXY env on verification Job")
	}
	for _, initC := range verifyJob.Spec.Template.Spec.InitContainers {
		if strings.Contains(initC.Name, "deps") || strings.Contains(initC.Name, "resolver") {
			t.Fatalf("offline verification Pod must never embed dependency resolver init container: %s", initC.Name)
		}
	}
	for _, v := range verifyJob.Spec.Template.Spec.Volumes {
		if v.Name == dependencyBundleVolumeName && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "tenant-a-deps" && v.PersistentVolumeClaim.ReadOnly {
			return
		}
	}
	t.Fatalf("expected read-only PVC volume on offline verify job: %+v", verifyJob.Spec.Template.Spec.Volumes)
}

func assertOfflineVerifyJobRejectsTamperedBundleBindings(
	t *testing.T,
	verifyJob *batchv1.Job,
	patchedTask *corev1alpha1.Task,
	scan *corev1alpha1.RepositoryScan,
	depSpec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	patchedSHA string,
	digest string,
) {
	t.Helper()
	if !pocPodSpecMatchesTask(verifyJob.Spec.Template.Spec, patchedTask) {
		t.Fatal("expected pocPodSpecMatchesTask to accept read-only dependency bundle mount and env")
	}
	wrongClaimSpec := verifyJob.Spec.Template.Spec.DeepCopy()
	for i := range wrongClaimSpec.Volumes {
		if wrongClaimSpec.Volumes[i].Name == dependencyBundleVolumeName && wrongClaimSpec.Volumes[i].PersistentVolumeClaim != nil {
			wrongClaimSpec.Volumes[i].PersistentVolumeClaim.ClaimName = "other-tenant-deps"
		}
	}
	if pocPodSpecMatchesTask(*wrongClaimSpec, patchedTask) {
		t.Fatal("expected pocPodSpecMatchesTask to reject Pod referencing a different dependency bundle PVC")
	}
	rwClaimSpec := verifyJob.Spec.Template.Spec.DeepCopy()
	for i := range rwClaimSpec.Volumes {
		if rwClaimSpec.Volumes[i].Name == dependencyBundleVolumeName && rwClaimSpec.Volumes[i].PersistentVolumeClaim != nil {
			rwClaimSpec.Volumes[i].PersistentVolumeClaim.ReadOnly = false
		}
	}
	if pocPodSpecMatchesTask(*rwClaimSpec, patchedTask) {
		t.Fatal("expected pocPodSpecMatchesTask to reject Pod with writable dependency bundle PVC")
	}
	omittedMountSpec := verifyJob.Spec.Template.Spec.DeepCopy()
	filteredMounts := omittedMountSpec.Containers[0].VolumeMounts[:0]
	for _, m := range omittedMountSpec.Containers[0].VolumeMounts {
		if m.MountPath != security.DependencyBundleMountPath {
			filteredMounts = append(filteredMounts, m)
		}
	}
	omittedMountSpec.Containers[0].VolumeMounts = filteredMounts
	if pocPodSpecMatchesTask(*omittedMountSpec, patchedTask) {
		t.Fatal("expected pocPodSpecMatchesTask to reject Pod omitting the declared dependency bundle mount")
	}
	omittedEnvSpec := verifyJob.Spec.Template.Spec.DeepCopy()
	filteredEnv := omittedEnvSpec.Containers[0].Env[:0]
	for _, e := range omittedEnvSpec.Containers[0].Env {
		if e.Name != "GOMODCACHE" {
			filteredEnv = append(filteredEnv, e)
		}
	}
	omittedEnvSpec.Containers[0].Env = filteredEnv
	if pocPodSpecMatchesTask(*omittedEnvSpec, patchedTask) {
		t.Fatal("expected pocPodSpecMatchesTask to reject Pod omitting required offline dependency env vars")
	}
	_, frozenDigest, err := buildDesiredDependencyResolverTaskWithSubPath(scan, depSpec, patchVerifyPhasePatched, patchedSHA, "services/frozen", false)
	if err != nil {
		t.Fatalf("buildDesiredDependencyResolverTaskWithSubPath failed: %v", err)
	}
	if frozenDigest == digest {
		t.Fatalf("expected differing frozen and live subPaths to produce distinct bundle digests, both got %q", digest)
	}
}

func TestEffectivePatchVerificationPlansPropagatesDependencyResolutionToSeparatePoCStep(t *testing.T) {
	depSpec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
		Ecosystem:       security.DependencyEcosystemGoMod,
		MirrorURL:       "https://proxy.internal.example",
		ResolverImage:   testPatchVerificationImage,
		BundleClaimName: "tenant-a-deps",
	}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-poc-deps", Namespace: "tenant-a"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image:                testPatchVerificationImage,
				Command:              "go test -json ./...",
				DependencyResolution: depSpec,
			},
			PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
				Image:            testPatchVerificationImage,
				AllowedHarnesses: []string{security.PoCHarnessGoTest},
			},
		},
	}
	commitSHA := strings.Repeat("a", 40)
	valJSON, err := json.Marshal(security.ValidationArtifact{
		Version:   1,
		FindingID: "fnd-poc",
		Status:    findingValidationStatusValidated,
		Summary:   "Confirmed",
		PoC: &security.ValidationPoC{
			Harness:          security.PoCHarnessGoTest,
			Command:          "go test -json ./pkg/auth -run TestAuthBypass",
			ExpectedExitCode: 1,
		},
		PoCVerification: &security.ValidationPoCVerification{
			Status:       pocVerifyStatusVerified,
			Harness:      security.PoCHarnessGoTest,
			CommitSHA:    commitSHA,
			PolicyDigest: pocExecutionPolicyDigest(scan),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	finding := &store.Finding{
		ID:             "fnd-poc",
		CommitSHA:      commitSHA,
		ValidationJSON: string(valJSON),
	}
	plans, problem := effectivePatchVerificationPlansWithCatalog(scan, finding, nil)
	if problem != "" {
		t.Fatalf("effectivePatchVerificationPlansWithCatalog failed: %s", problem)
	}
	if len(plans) != 2 {
		t.Fatalf("expected 2 non-merged plans (configured + PoC), got %d", len(plans))
	}
	if !plans[1].fromPoC || plans[1].dependencyResolution == nil || plans[1].dependencyResolution.BundleClaimName != depSpec.BundleClaimName {
		t.Fatalf("expected separate PoC plan to inherit dependencyResolution policy, got %+v", plans[1])
	}
}

func TestRequireApprovedDependencyBundleClaim(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	claim := func(name string, claimLabels map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-a", Labels: claimLabels}}
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		claim("orka-store", nil),
		claim("bundles", map[string]string{labels.LabelDependencyBundles: "true"}),
	).Build()
	reconciler := &TaskReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "tenant-a", UID: "scan-uid"},
		Spec:       corev1alpha1.RepositoryScanSpec{RepoURL: "https://github.com/orka-agents/example", Branch: "main"},
	}
	for name, approved := range map[string]bool{"bundles": true, "orka-store": false, "missing": false} {
		t.Run(name, func(t *testing.T) {
			spec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
				Ecosystem: security.DependencyEcosystemGoMod, MirrorURL: "https://proxy.internal.example",
				ResolverImage: testPatchVerificationImage, BundleClaimName: name,
			}
			resolver, digest, err := buildDesiredDependencyResolverTask(scan, spec, patchVerifyPhaseBase, strings.Repeat("a", 40), false)
			if err != nil {
				t.Fatal(err)
			}
			verify := buildDesiredPatchVerifyTask(scan, &corev1alpha1.Task{}, &store.Finding{ID: "fnd"}, patchVerifyPhaseBase,
				strings.Repeat("a", 40), testPatchVerificationImage, "go test ./...", 0, false)
			applyDependencyBundleAnnotations(verify, spec, digest)
			for _, task := range []*corev1alpha1.Task{resolver, verify} {
				err := reconciler.requireApprovedDependencyBundleClaim(ctx, task)
				if approved != (err == nil) || (err != nil && !errors.Is(err, errDependencyBundleClaimNotApproved)) {
					t.Fatalf("stage %s claim %s: err = %v, want approved %v", task.Labels[labels.LabelSecurityStage], name, err, approved)
				}
			}
		})
	}
}

func TestDependencyResolverRetriesAndRefreshes(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "tenant-a", UID: "scan-uid"},
		Spec:       corev1alpha1.RepositoryScanSpec{RepoURL: "https://github.com/orka-agents/example", Branch: "main"},
	}
	spec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
		Ecosystem: security.DependencyEcosystemGoMod, MirrorURL: "https://proxy.internal.example",
		ResolverImage: testPatchVerificationImage, BundleClaimName: "bundles",
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme}
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	ensure := func(requestedAt time.Time) (bool, string) {
		t.Helper()
		pending, _, problem, err := reconciler.ensureDependencyBundleResolved(ctx, scan, spec, patchVerifyPhaseBase, strings.Repeat("a", 40), false, requestedAt)
		if err != nil {
			t.Fatal(err)
		}
		return pending, problem
	}
	finish := func(want int, phase corev1alpha1.TaskPhase, at time.Time) {
		t.Helper()
		var tasks corev1alpha1.TaskList
		if err := k8sClient.List(ctx, &tasks); err != nil {
			t.Fatal(err)
		}
		if len(tasks.Items) != want {
			t.Fatalf("resolver tasks = %d, want %d", len(tasks.Items), want)
		}
		for i := range tasks.Items {
			if len(tasks.Items[i].Name) > patchVerifyMaxTaskNameBytes {
				t.Fatalf("task name %q is too long", tasks.Items[i].Name)
			}
			if tasks.Items[i].Status.Phase.IsTerminal() {
				continue
			}
			tasks.Items[i].Status = corev1alpha1.TaskStatus{Phase: phase, Message: "mirror 502", CompletionTime: new(metav1.NewTime(at))}
			if err := k8sClient.Update(ctx, &tasks.Items[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	expect := func(requestedAt time.Time, wantPending bool, wantProblem string) {
		t.Helper()
		pending, problem := ensure(requestedAt)
		if pending != wantPending || (wantProblem == "") != (problem == "") || !strings.Contains(problem, wantProblem) {
			t.Fatalf("pending=%v problem=%q, want pending=%v problem %q", pending, problem, wantPending, wantProblem)
		}
	}

	expect(start, true, "")
	finish(1, corev1alpha1.TaskPhaseFailed, start.Add(time.Minute))
	expect(start, true, "")
	finish(2, corev1alpha1.TaskPhaseFailed, start.Add(2*time.Minute))
	expect(start, false, "mirror 502")
	finish(2, corev1alpha1.TaskPhaseFailed, start)

	later := start.Add(time.Hour)
	expect(later, true, "")
	finish(3, corev1alpha1.TaskPhaseSucceeded, later.Add(time.Minute))
	expect(later, false, "")
	expect(start, false, "mirror 502")

	nextWeek := later.Add(7 * 24 * time.Hour)
	expect(nextWeek, true, "")
	finish(4, corev1alpha1.TaskPhaseCancelled, nextWeek.Add(time.Minute))
	expect(nextWeek, false, "mirror 502")
	finish(4, corev1alpha1.TaskPhaseFailed, nextWeek)
}

func TestCargoResolverJobChecksTheWorkspaceFirst(t *testing.T) {
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "tenant-a", UID: "scan-uid"},
		Spec:       corev1alpha1.RepositoryScanSpec{RepoURL: "https://github.com/orka-agents/example", Branch: "main", SubPath: "crates/app"},
	}
	for ecosystem, want := range map[string]bool{security.DependencyEcosystemCargoHome: true, security.DependencyEcosystemGoMod: false} {
		task, _, err := buildDesiredDependencyResolverTask(scan, &corev1alpha1.RepositoryScanDependencyResolutionSpec{
			Ecosystem: ecosystem, MirrorURL: "https://mirror.example", ResolverImage: testPatchVerificationImage, BundleClaimName: "bundles",
		}, patchVerifyPhaseBase, strings.Repeat("a", 40), false)
		if err != nil {
			t.Fatal(err)
		}
		task.UID = "resolver-uid"
		job, err := setupJobBuilder().Build(context.Background(), task, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, mount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
			if mount.MountPath == workspaceRootPath && !mount.ReadOnly {
				t.Fatalf("%s: the resolver can change the checkout", ecosystem)
			}
		}
		if stage := job.Spec.Template.Labels[labels.LabelSecurityStage]; stage != security.StageDependencyResolve {
			t.Fatalf("%s: resolver Pod stage label = %q", ecosystem, stage)
		}
		inits := job.Spec.Template.Spec.InitContainers
		last := inits[len(inits)-1]
		if (last.Name == dependencyResolverCargoCheckName) != want {
			t.Fatalf("%s: last init container = %s", ecosystem, last.Name)
		}
		if want && !slices.Equal(last.Args, []string{dependencyResolverCargoCheckMode, workspaceRootPath, workspaceRootPath + "/crates/app"}) {
			t.Fatalf("unexpected check arguments %v", last.Args)
		}
	}
}

func TestPatchedResolverFailureKeepsBaselineEvidence(t *testing.T) {
	ctx := context.Background()
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	baseSHA, patchedSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	spec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
		Ecosystem: security.DependencyEcosystemGoMod, MirrorURL: "https://proxy.internal.example",
		ResolverImage: testPatchVerificationImage, BundleClaimName: "bundles",
	}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "tenant-a", UID: "scan-uid"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example", Branch: "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image: testPatchVerificationImage, Command: "go test ./...", RequireFailBeforePass: true, DependencyResolution: spec,
			},
		},
	}
	plan, problem := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, nil)
	if problem != "" {
		t.Fatal(problem)
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	results := &stubPoCResultStore{results: map[string][]byte{}}
	reconciler := &RepositoryScanReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme, ResultStore: results}
	patchTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "patch", Namespace: "tenant-a"}}
	var verification *security.PatchControllerVerification
	for range 8 {
		var pending bool
		var err error
		pending, verification, problem, err = reconciler.evaluatePatchVerificationStep(ctx, scan, patchTask, &store.Finding{ID: "fnd"}, baseSHA, patchedSHA, plan)
		if err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
		var tasks corev1alpha1.TaskList
		if err := k8sClient.List(ctx, &tasks); err != nil {
			t.Fatal(err)
		}
		for i := range tasks.Items {
			task := &tasks.Items[i]
			if task.Status.Phase.IsTerminal() {
				continue
			}
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			if !isRepositoryScanDependencyResolverTask(task) {
				task.Status.Phase = corev1alpha1.TaskPhaseFailed
				task.Status.Message = "job failed: container exited with code 1 (reason=Error)"
				task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
				results.results[task.Name] = goTestJSONRun("fail", "TestVuln")
			} else if task.Labels[labels.LabelSecurityMode] == patchVerifyPhasePatched {
				task.Status.Phase = corev1alpha1.TaskPhaseFailed
				task.Status.Message = "mirror 502"
			}
			if err := k8sClient.Update(ctx, task); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.Contains(problem, "mirror 502") || verification == nil || verification.BaseEvidence == nil ||
		!verification.BaseEvidence.ValidAssertionProof || verification.BaseTaskName == "" || verification.BasePassed == nil {
		t.Fatalf("problem = %q, verification = %+v; want the baseline evidence kept", problem, verification)
	}
}
