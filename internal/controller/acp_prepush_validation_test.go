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
				Command: "go test ./...",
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
		wantError bool
	}{
		{name: "succeeds", phase: corev1alpha1.TaskPhaseSucceeded, wantError: false},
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
					Args:     []string{"go test ./..."},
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
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, patchTask, preExistingVerify).Build()
			recorder := &stubArtifactReservationRecorder{}
			dispatcher := &ACPDispatcher{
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
				Args:     []string{"go test ./..."},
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
				Args:     []string{"go test ./..."},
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
			Args:    []string{"go test ./..."},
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
