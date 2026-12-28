package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
)

type stubPrePushResultStore struct {
	results map[string][]byte
}

func (s *stubPrePushResultStore) SaveResult(_ context.Context, namespace, taskName string, data []byte) error {
	if s.results == nil {
		s.results = map[string][]byte{}
	}
	s.results[namespace+"/"+taskName] = append([]byte(nil), data...)
	return nil
}

func (s *stubPrePushResultStore) GetResult(_ context.Context, namespace, taskName string) ([]byte, error) {
	return s.results[namespace+"/"+taskName], nil
}

func (s *stubPrePushResultStore) DeleteResult(_ context.Context, namespace, taskName string) error {
	delete(s.results, namespace+"/"+taskName)
	return nil
}

type stubArtifactReservationRecorder struct {
	reserved []artifactcap.OperationRequest
}

func (s *stubArtifactReservationRecorder) Reserve(_ context.Context, request artifactcap.OperationRequest, _ time.Time) error {
	s.reserved = append(s.reserved, request)
	return nil
}

func TestValidateSecurityPatchDeltaBeforePublicationBlocksOnFailureAndAllowsOnSuccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	const deltaDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-prepush",
			Namespace: "default",
			UID:       types.UID("scan-prepush-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image:   testPatchVerificationImage,
				Command: "go test -json ./...",
			},
		},
	}
	patchTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "scan-prepush-patch-fnd-1",
			Namespace:       "default",
			UID:             types.UID("patch-task-uid"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
			Labels: map[string]string{
				labels.LabelSecurityScanID:    "run-1",
				labels.LabelSecurityFindingID: "fnd-1",
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentWrite,
				GitRepo: "https://github.com/orka-agents/example",
				SubPath: "pkg",
				Branch:  "main",
			},
		},
	}

	verifyTaskName := prePushDeltaValidationTaskName(
		scan.Name,
		patchTask.Name,
		"patched",
		baseSHA,
		patchTask.Spec.Workspace.GitRepo,
		patchTask.Spec.Workspace.SubPath,
		deltaDigest,
		scan.Spec.PatchVerification.Image,
		scan.Spec.PatchVerification.Command,
	)
	timeout := metav1.Duration{Duration: patchVerifyTimeout}
	priority := int32(745)
	for _, tc := range []struct {
		name      string
		phase     corev1alpha1.TaskPhase
		output    string
		wantError bool
	}{
		{name: "succeeds", phase: corev1alpha1.TaskPhaseSucceeded, output: "ok  example.com/pkg  0.01s"},
		{name: "empty output", phase: corev1alpha1.TaskPhaseSucceeded, wantError: true},
		{name: "fails before push", phase: corev1alpha1.TaskPhaseFailed, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preExistingVerify := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{
					Name:            verifyTaskName,
					Namespace:       "default",
					UID:             types.UID("verify-task-uid"),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
					Labels: map[string]string{
						labels.LabelManaged:           scheduledRunLabelValue,
						labels.LabelCreatedBy:         repositorySecurityTaskCreator,
						labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
						labels.LabelSecurityScanID:    "run-1",
						labels.LabelSecurityMode:      "prepush",
						labels.LabelSecurityStage:     security.StagePatchVerify,
						labels.LabelSecurityFindingID: "fnd-1",
					},
					Annotations: map[string]string{
						labels.AnnotationWorkspaceInitContainer:          scheduledRunLabelValue,
						labels.AnnotationValidationDeltaDigest:           deltaDigest,
						labels.AnnotationValidationDeltaSize:             "256",
						labels.AnnotationValidationDeltaRelativeRoot:     "pkg",
						labels.AnnotationValidationDeltaCapabilitySecret: verifyTaskName + "-delta-cap",
					},
				},
				Spec: corev1alpha1.TaskSpec{
					Type:     corev1alpha1.TaskTypeContainer,
					Image:    testPatchVerificationImage,
					Command:  []string{patchVerifyShell, "-c"},
					Args:     []string{"go test -json ./..."},
					Timeout:  &timeout,
					Priority: &priority,
					Workspace: &corev1alpha1.WorkspaceConfig{
						Intent:  corev1alpha1.WorkspaceIntentRead,
						GitRepo: "https://github.com/orka-agents/example",
						SubPath: "pkg",
						Ref:     baseSHA,
					},
				},
				Status: corev1alpha1.TaskStatus{Phase: tc.phase, Message: "tests failed"},
			}
			results := &stubPrePushResultStore{}
			saveVerificationOutput(t, results, preExistingVerify, tc.output)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, patchTask, preExistingVerify).Build()
			recorder := &stubArtifactReservationRecorder{}
			dispatcher := &ACPDispatcher{
				ResultStore:              results,
				Client:                   cl,
				APIReader:                cl,
				ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
				ArtifactReservations:     recorder,
			}
			err := dispatcher.validateSecurityPatchDeltaBeforePublication(
				context.Background(),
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
			if tc.wantError {
				var deliveryErr *acpDeliveryError
				if !errors.As(err, &deliveryErr) || deliveryErr.reason != "PrePushPatchValidationFailed" {
					t.Fatalf("expected PrePushPatchValidationFailed delivery error, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("expected nil error on passing pre-push validation, got %v", err)
			}
			if len(recorder.reserved) != 1 || recorder.reserved[0].Operation != artifactcap.OperationDownload || recorder.reserved[0].ObjectDigest != deltaDigest {
				t.Fatalf("expected single download reservation for %s, got %#v", deltaDigest, recorder.reserved)
			}
		})
	}

	t.Run("fails closed when owning RepositoryScan is missing", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(patchTask).Build()
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     &stubArtifactReservationRecorder{},
		}
		err := dispatcher.validateSecurityPatchDeltaBeforePublication(
			context.Background(),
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
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || deliveryErr.reason != "PrePushPatchValidationOwnerMissing" {
			t.Fatalf("expected PrePushPatchValidationOwnerMissing, got %v", err)
		}
	})

	t.Run("fails closed on mismatched pre-existing validation task", func(t *testing.T) {
		tampered := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Name: verifyTaskName, Namespace: "default", UID: types.UID("tampered-uid")},
			Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, patchTask, tampered).Build()
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     &stubArtifactReservationRecorder{},
		}
		err := dispatcher.validateSecurityPatchDeltaBeforePublication(
			context.Background(),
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
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || deliveryErr.reason != "PrePushPatchValidationConflict" {
			t.Fatalf("expected PrePushPatchValidationConflict, got %v", err)
		}
	})

	t.Run("enforces fail-before-pass baseline check when configured", func(t *testing.T) {
		failBeforePassScan := scan.DeepCopy()
		failBeforePassScan.Spec.PatchVerification.RequireFailBeforePass = true
		baseTaskName := prePushDeltaValidationTaskName(
			failBeforePassScan.Name,
			patchTask.Name,
			"base",
			baseSHA,
			patchTask.Spec.Workspace.GitRepo,
			patchTask.Spec.Workspace.SubPath,
			"",
			failBeforePassScan.Spec.PatchVerification.Image,
			failBeforePassScan.Spec.PatchVerification.Command,
		)
		baseTaskPassing := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Name:            baseTaskName,
				Namespace:       "default",
				UID:             types.UID("base-task-uid"),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(failBeforePassScan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
				Labels: map[string]string{
					labels.LabelManaged:           scheduledRunLabelValue,
					labels.LabelCreatedBy:         repositorySecurityTaskCreator,
					labels.LabelSecurityTarget:    labels.SelectorValue(failBeforePassScan.Name),
					labels.LabelSecurityScanID:    "run-1",
					labels.LabelSecurityMode:      "prepush-base",
					labels.LabelSecurityStage:     security.StagePatchVerify,
					labels.LabelSecurityFindingID: "fnd-1",
				},
				Annotations: map[string]string{
					labels.AnnotationWorkspaceInitContainer: scheduledRunLabelValue,
				},
			},
			Spec: corev1alpha1.TaskSpec{
				Type:     corev1alpha1.TaskTypeContainer,
				Image:    testPatchVerificationImage,
				Command:  []string{patchVerifyShell, "-c"},
				Args:     []string{"go test -json ./..."},
				Timeout:  &timeout,
				Priority: &priority,
				Workspace: &corev1alpha1.WorkspaceConfig{
					Intent:  corev1alpha1.WorkspaceIntentRead,
					GitRepo: "https://github.com/orka-agents/example",
					SubPath: "pkg",
					Ref:     baseSHA,
				},
			},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(failBeforePassScan, patchTask, baseTaskPassing).Build()
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     &stubArtifactReservationRecorder{},
		}
		err := dispatcher.validateSecurityPatchDeltaBeforePublication(
			context.Background(),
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
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || deliveryErr.reason != "PrePushPatchValidationFailed" {
			t.Fatalf("expected PrePushPatchValidationFailed when baseline passes under requireFailBeforePass, got %v", err)
		}
	})

	t.Run("fails closed when ResultStore is configured but completed task has no readable ResultRef", func(t *testing.T) {
		preExistingVerify := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Name:            verifyTaskName,
				Namespace:       "default",
				UID:             types.UID("verify-task-no-result-uid"),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
				Labels: map[string]string{
					labels.LabelManaged:           scheduledRunLabelValue,
					labels.LabelCreatedBy:         repositorySecurityTaskCreator,
					labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
					labels.LabelSecurityScanID:    "run-1",
					labels.LabelSecurityMode:      "prepush",
					labels.LabelSecurityStage:     security.StagePatchVerify,
					labels.LabelSecurityFindingID: "fnd-1",
				},
				Annotations: map[string]string{
					labels.AnnotationWorkspaceInitContainer:          scheduledRunLabelValue,
					labels.AnnotationValidationDeltaDigest:           deltaDigest,
					labels.AnnotationValidationDeltaSize:             "256",
					labels.AnnotationValidationDeltaRelativeRoot:     "pkg",
					labels.AnnotationValidationDeltaCapabilitySecret: verifyTaskName + "-delta-cap",
				},
			},
			Spec: corev1alpha1.TaskSpec{
				Type:     corev1alpha1.TaskTypeContainer,
				Image:    testPatchVerificationImage,
				Command:  []string{patchVerifyShell, "-c"},
				Args:     []string{"go test -json ./..."},
				Timeout:  &timeout,
				Priority: &priority,
				Workspace: &corev1alpha1.WorkspaceConfig{
					Intent:  corev1alpha1.WorkspaceIntentRead,
					GitRepo: "https://github.com/orka-agents/example",
					SubPath: "pkg",
					Ref:     baseSHA,
				},
			},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, patchTask, preExistingVerify).Build()
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ResultStore:              &stubPrePushResultStore{},
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     &stubArtifactReservationRecorder{},
		}
		err := dispatcher.validateSecurityPatchDeltaBeforePublication(
			context.Background(),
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
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || deliveryErr.reason != prePushValidationFailedReason {
			t.Fatalf("expected %s when ResultRef is unavailable, got %v", prePushValidationFailedReason, err)
		}
	})

	t.Run("pre-push validator bypasses occupied namespace task limit", func(t *testing.T) {
		verifyTask := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Name:            verifyTaskName,
				Namespace:       "default",
				UID:             types.UID("verify-task-uid"),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
				Labels: map[string]string{
					labels.LabelCreatedBy:     repositorySecurityTaskCreator,
					labels.LabelSecurityMode:  "prepush",
					labels.LabelSecurityStage: security.StagePatchVerify,
				},
			},
			Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer},
		}
		runningPatch := patchTask.DeepCopy()
		runningPatch.Status.Phase = corev1alpha1.TaskPhaseRunning
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, runningPatch, verifyTask).Build()
		reconciler := &TaskReconciler{
			Client:               cl,
			APIReader:            cl,
			MaxTasksPerNamespace: 1,
		}
		_, done, waiting, err := reconciler.acquireNamespaceAdmission(context.Background(), verifyTask)
		if err != nil || done || waiting {
			t.Fatalf("expected verified pre-push validator to bypass occupied namespace limit, got done=%v waiting=%v err=%v", done, waiting, err)
		}
	})
}

func TestJobBuilderAddsDeltaApplyInitContainerBeforeNetworkGate(t *testing.T) {
	builder := NewJobBuilder(nil)
	builder.ControllerURL = "https://orka-controller.orka-system.svc:8080"
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-1", Namespace: "default", UID: types.UID("scan-uid")},
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1-pv-pre-abcdef0123456789",
			Namespace: "default",
			UID:       types.UID("verify-uid"),
			Labels: map[string]string{
				labels.LabelCreatedBy:     repositorySecurityTaskCreator,
				labels.LabelSecurityStage: security.StagePatchVerify,
			},
			Annotations: map[string]string{
				labels.AnnotationWorkspaceInitContainer:          scheduledRunLabelValue,
				labels.AnnotationValidationDeltaDigest:           "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				labels.AnnotationValidationDeltaSize:             "128",
				labels.AnnotationValidationDeltaRequestDigest:    "sha256:2222222222222222222222222222222222222222222222222222222222222222",
				labels.AnnotationValidationDeltaCapabilitySecret: "delta-cap-secret",
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:    corev1alpha1.TaskTypeContainer,
			Image:   testPatchVerificationImage,
			Command: []string{patchVerifyShell, "-c"},
			Args:    []string{"go test -json ./..."},
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentRead,
				GitRepo: "https://github.com/orka-agents/example",
				Ref:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		},
	}

	job, err := builder.BuildWithOptions(context.Background(), task, nil, nil, JobBuildOptions{})
	if err != nil {
		t.Fatalf("BuildWithOptions() error = %v", err)
	}
	var deltaIdx, gateIdx = -1, -1
	for i, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == repositoryMonitorValidationDeltaApplyContainer {
			deltaIdx = i
		}
		if c.Name == repositoryMonitorValidationNetworkGateContainer {
			gateIdx = i
		}
	}
	if deltaIdx < 0 || gateIdx < 0 || deltaIdx >= gateIdx {
		t.Fatalf("expected %s before %s, got deltaIdx=%d gateIdx=%d", repositoryMonitorValidationDeltaApplyContainer, repositoryMonitorValidationNetworkGateContainer, deltaIdx, gateIdx)
	}
}

func TestValidateSecurityPatchDeltaBeforePublicationDependencyResolution(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add orka scheme: %v", err)
	}

	const (
		baseSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		deltaDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		resolverImg = "ghcr.io/orka-agents/orka/verify-go@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	depSpec := &corev1alpha1.RepositoryScanDependencyResolutionSpec{
		Ecosystem:       security.DependencyEcosystemGoMod,
		MirrorURL:       "https://proxy.internal.example",
		ResolverImage:   resolverImg,
		BundleClaimName: "dep-bundles",
	}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-prepush-deps",
			Namespace: "default",
			UID:       types.UID("scan-prepush-deps-uid"),
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/orka-agents/example",
			Branch:  "main",
			PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				Image:                 testPatchVerificationImage,
				Command:               "go test -json ./...",
				RequireFailBeforePass: true,
				DependencyResolution:  depSpec,
			},
		},
	}
	patchTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "scan-prepush-deps-patch-1",
			Namespace:       "default",
			UID:             types.UID("patch-deps-uid"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
			Labels: map[string]string{
				labels.LabelSecurityScanID:    "run-1",
				labels.LabelSecurityFindingID: "fnd-1",
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent:  corev1alpha1.WorkspaceIntentWrite,
				GitRepo: "https://github.com/orka-agents/example",
				SubPath: "pkg",
				Branch:  "main",
			},
		},
	}
	deltaDesc := harnessv2.WorkspaceDeltaDescriptor{
		RelativeRoot: "pkg",
		Artifact: &harnessv2.ArtifactReference{
			ArtifactID: "delta-1",
			Digest:     deltaDigest,
			SizeBytes:  256,
			MediaType:  artifactcap.MediaTypeWorkspaceDelta,
		},
	}

	baseBundleDigest := security.ComputeDependencyBundleKey(scan.Namespace, scan.Name, baseSHA, "pkg", depSpec.Ecosystem, depSpec.MirrorURL, depSpec.ResolverImage)
	patchedBundleDigest := security.ComputeDependencyBundleKey(scan.Namespace, scan.Name, baseSHA+"+"+deltaDigest, "pkg", depSpec.Ecosystem, depSpec.MirrorURL, depSpec.ResolverImage)
	if baseBundleDigest == patchedBundleDigest {
		t.Fatalf("expected distinct baseline and delta dependency bundle digests, got %q", baseBundleDigest)
	}

	baseDepTaskName := dependencyResolverTaskName(scan.Name, "prepush-base", baseSHA+"@"+string(patchTask.UID), depSpec.Ecosystem, baseBundleDigest, depSpec.ResolverImage, depSpec.BundleClaimName, resolverScriptFixture(t, depSpec, baseBundleDigest), effectiveDependencyResolverTimeout(depSpec))
	patchedDepTaskName := dependencyResolverTaskName(scan.Name, "prepush", baseSHA+"+"+deltaDigest+"@"+string(patchTask.UID), depSpec.Ecosystem, patchedBundleDigest, depSpec.ResolverImage, depSpec.BundleClaimName, resolverScriptFixture(t, depSpec, patchedBundleDigest), effectiveDependencyResolverTimeout(depSpec))
	baseVerifyTaskName := prePushDeltaValidationTaskNameWithBindings(scan.Name, patchTask.Name, "base", baseSHA, patchTask.Spec.Workspace.GitRepo, patchTask.Spec.Workspace.SubPath, "", testPatchVerificationImage, "go test -json ./...", "", "", depSpec.BundleClaimName, depSpec.Ecosystem, baseBundleDigest)
	patchedVerifyTaskName := prePushDeltaValidationTaskNameWithBindings(scan.Name, patchTask.Name, "patched", baseSHA, patchTask.Spec.Workspace.GitRepo, patchTask.Spec.Workspace.SubPath, deltaDigest, testPatchVerificationImage, "go test -json ./...", "", "", depSpec.BundleClaimName, depSpec.Ecosystem, patchedBundleDigest)

	t.Run("resolves separate baseline and delta bundles, attaches delta init container, and passes verification", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(scan, patchTask).Build()
		recorder := &stubArtifactReservationRecorder{}
		resultStore := &stubPrePushResultStore{
			results: map[string][]byte{
				"default/" + baseVerifyTaskName:    []byte("{\"Action\":\"start\",\"Package\":\"example.com/pkg\"}\n{\"Action\":\"run\",\"Package\":\"example.com/pkg\",\"Test\":\"TestVuln\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/pkg\",\"Test\":\"TestVuln\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/pkg\"}\n"),
				"default/" + patchedVerifyTaskName: []byte("{\"Action\":\"start\",\"Package\":\"example.com/pkg\"}\n{\"Action\":\"run\",\"Package\":\"example.com/pkg\",\"Test\":\"TestVuln\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/pkg\",\"Test\":\"TestVuln\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/pkg\"}\n"),
			},
		}
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ResultStore:              resultStore,
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     recorder,
		}

		done := make(chan error, 1)
		go func() {
			done <- dispatcher.validateSecurityPatchDeltaBeforePublication(ctx, patchTask, harnessv2.WorkspaceBaseline{Revision: baseSHA}, deltaDesc)
		}()

		completeTask := func(name string, phase corev1alpha1.TaskPhase, msg string, hasResult bool) *corev1alpha1.Task {
			t.Helper()
			var task corev1alpha1.Task
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if err := cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &task); err == nil {
					task.Status.Phase = phase
					task.Status.Message = msg
					if hasResult {
						task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
					}
					if err := cl.Status().Update(ctx, &task); err != nil {
						t.Fatalf("update status for %s: %v", name, err)
					}
					return &task
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for Task %q", name)
			return nil
		}

		baseDepTask := completeTask(baseDepTaskName, corev1alpha1.TaskPhaseSucceeded, "", false)
		baseVerifyTask := completeTask(baseVerifyTaskName, corev1alpha1.TaskPhaseFailed, "job failed: container exited with code 1 (reason=Error)", true)
		patchedDepTask := completeTask(patchedDepTaskName, corev1alpha1.TaskPhaseSucceeded, "", false)
		patchedVerifyTask := completeTask(patchedVerifyTaskName, corev1alpha1.TaskPhaseSucceeded, "", true)

		if err := <-done; err != nil {
			t.Fatalf("validateSecurityPatchDeltaBeforePublication() error = %v", err)
		}
		if baseDepTask.Annotations[labels.AnnotationDependencyBundleDigest] != baseBundleDigest {
			t.Fatalf("base dep bundle digest = %q, want %q", baseDepTask.Annotations[labels.AnnotationDependencyBundleDigest], baseBundleDigest)
		}
		if baseDepTask.Annotations[labels.AnnotationValidationDeltaDigest] != "" {
			t.Fatalf("expected baseline dep resolver to omit delta digest, got %q", baseDepTask.Annotations[labels.AnnotationValidationDeltaDigest])
		}
		if patchedDepTask.Annotations[labels.AnnotationDependencyBundleDigest] != patchedBundleDigest {
			t.Fatalf("patched dep bundle digest = %q, want %q", patchedDepTask.Annotations[labels.AnnotationDependencyBundleDigest], patchedBundleDigest)
		}
		if patchedDepTask.Annotations[labels.AnnotationValidationDeltaDigest] != deltaDigest ||
			patchedDepTask.Annotations[labels.AnnotationValidationDeltaCapabilitySecret] != patchedDepTaskName+"-delta-cap" {
			t.Fatalf("expected delta capability annotations on patched dep resolver, got %#v", patchedDepTask.Annotations)
		}
		if baseVerifyTask.Annotations[labels.AnnotationDependencyBundleDigest] != baseBundleDigest ||
			patchedVerifyTask.Annotations[labels.AnnotationDependencyBundleDigest] != patchedBundleDigest {
			t.Fatalf("expected distinct bundle digests on base (%q) and patched (%q) verify tasks",
				baseVerifyTask.Annotations[labels.AnnotationDependencyBundleDigest],
				patchedVerifyTask.Annotations[labels.AnnotationDependencyBundleDigest])
		}
		var sawDepReservation bool
		for _, req := range recorder.reserved {
			if req.OperationID == "prepush-deps-"+patchedDepTaskName {
				sawDepReservation = true
			}
		}
		if !sawDepReservation {
			t.Fatalf("expected delta reservation for patched dep resolver, got %#v", recorder.reserved)
		}

		builder := NewJobBuilder(nil)
		builder.ControllerURL = "https://orka-controller.orka-system.svc:8080"
		job, err := builder.BuildWithOptions(ctx, patchedDepTask, nil, nil, JobBuildOptions{})
		if err != nil {
			t.Fatalf("BuildWithOptions(patchedDepTask) error = %v", err)
		}
		hasDeltaInit := false
		for _, c := range job.Spec.Template.Spec.InitContainers {
			if c.Name == repositoryMonitorValidationDeltaApplyContainer {
				hasDeltaInit = true
				break
			}
		}
		if !hasDeltaInit {
			t.Fatalf("expected %s init container on delta dependency resolver Job", repositoryMonitorValidationDeltaApplyContainer)
		}
	})

	t.Run("resolver failure blocks verification and publication", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(scan, patchTask).Build()
		dispatcher := &ACPDispatcher{
			Client:                   cl,
			APIReader:                cl,
			ResultStore:              &stubPrePushResultStore{},
			ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)),
			ArtifactReservations:     &stubArtifactReservationRecorder{},
		}
		done := make(chan error, 1)
		go func() {
			done <- dispatcher.validateSecurityPatchDeltaBeforePublication(ctx, patchTask, harnessv2.WorkspaceBaseline{Revision: baseSHA}, deltaDesc)
		}()
		for attempt := range dependencyResolverMaxAttempts {
			name := dependencyResolverAttemptName(baseDepTaskName, attempt)
			var baseDep corev1alpha1.Task
			deadline := time.Now().Add(5 * time.Second)
			for cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &baseDep) != nil {
				if time.Now().After(deadline) {
					t.Fatalf("resolver attempt %d was not created", attempt)
				}
				time.Sleep(10 * time.Millisecond)
			}
			baseDep.Status.Phase = corev1alpha1.TaskPhaseFailed
			baseDep.Status.Message = "mirror 404"
			if err := cl.Status().Update(ctx, &baseDep); err != nil {
				t.Fatalf("update base dep status: %v", err)
			}
		}
		err := <-done
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || deliveryErr.reason != prePushValidationFailedReason {
			t.Fatalf("expected %s when dependency resolver fails, got %v", prePushValidationFailedReason, err)
		}
		var verifyTask corev1alpha1.Task
		if getErr := cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: baseVerifyTaskName}, &verifyTask); getErr == nil {
			t.Fatalf("expected verification task %q not to be created after resolver failure", baseVerifyTaskName)
		}
	})
}

func resolverScriptFixture(t *testing.T, spec *corev1alpha1.RepositoryScanDependencyResolutionSpec, digest string) string {
	t.Helper()
	script, err := security.BuildHookFreeDependencyResolverScript(spec.Ecosystem, spec.MirrorURL, security.DependencyBundleSubDir(digest))
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func TestPrePushDeltaGrantIsRenewedWhileTheTaskWaits(t *testing.T) {
	ctx := context.Background()
	scan := &corev1alpha1.RepositoryScan{ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "default", UID: "scan-uid"}}
	recorder := &stubArtifactReservationRecorder{}
	cl := fake.NewClientBuilder().WithScheme(repositoryMonitorValidationRuntimeScheme(t)).Build()
	dispatcher := &ACPDispatcher{Client: cl, ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)), ArtifactReservations: recorder}
	binding := artifactcap.OperationRequest{
		Operation: artifactcap.OperationDownload, ObjectDigest: "sha256:" + strings.Repeat("a", 64),
		Identity:      artifactcap.Identity{Namespace: "default", TaskID: "task-uid"},
		ContentLength: 10, MediaType: artifactcap.MediaTypeWorkspaceDelta, OperationID: "prepush-deps-x",
	}
	first, err := dispatcher.grantPrePushDeltaDownload(ctx, scan, "cap", binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.prePushDeltaGrantRenewal(scan, "cap", binding)(ctx); err != nil || len(recorder.reserved) != 1 {
		t.Fatalf("a fresh grant must not be renewed: %v, %d reservations", err, len(recorder.reserved))
	}
	time.Sleep(1100 * time.Millisecond)
	second, err := dispatcher.grantPrePushDeltaDownload(ctx, scan, "cap", binding)
	if err != nil {
		t.Fatal(err)
	}
	if second.RequestDigest != first.RequestDigest || second.Capability == first.Capability || len(recorder.reserved) != 2 {
		t.Fatalf("renewal must extend the same request: %+v then %+v", first, second)
	}
	var secret corev1.Secret
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: "cap"}, &secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[repositoryMonitorValidationDeltaCapabilityKey]) != second.Capability {
		t.Fatal("the mounted Secret still holds the old grant")
	}
}

func TestPrePushWaitOutlastsTheTask(t *testing.T) {
	for name, tc := range map[string]struct {
		timeout *metav1.Duration
		want    time.Duration
	}{
		"no timeout":      {nil, prePushDeltaWaitTimeout},
		"short timeout":   {&metav1.Duration{Duration: time.Minute}, prePushDeltaWaitTimeout},
		"longest timeout": {&metav1.Duration{Duration: dependencyResolverMaxTimeout}, dependencyResolverMaxTimeout + prePushDeltaWaitAllowance},
	} {
		t.Run(name, func(t *testing.T) {
			if got := prePushWaitTimeout(&corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Timeout: tc.timeout}}); got != tc.want {
				t.Fatalf("wait = %s, want %s", got, tc.want)
			}
		})
	}
}
