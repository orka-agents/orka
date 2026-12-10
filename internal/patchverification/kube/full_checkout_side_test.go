package kube

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	pv "github.com/orka-agents/orka/internal/patchverification"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

func TestFullCheckoutSideJobRunsOneJobPerSideWithNetworkCutoffGate(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, networkingv1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}
	counter := 0
	ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				counter++
				if obj.GetUID() == "" {
					obj.SetUID(types.UID("uid-" + string(rune('a'+counter))))
				}
				obj.SetCreationTimestamp(metav1.Now())
				return c.Create(ctx, obj, opts...)
			},
		}).Build()

	kubeClientset := kubernetesfake.NewSimpleClientset()

	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store := sqlite.NewStore(db, ":memory:")

	generalDigest := pv.Digest([]byte("general-image"))
	helperDigest := pv.Digest([]byte("helper-image"))
	toolDigest := pv.Digest([]byte("tool-image"))
	service, err := New(ctrlClient, ctrlClient, kubeClientset, store, scheme, Config{
		Enabled: true, Namespace: "default",
		HelperImage: "example/helper@" + helperDigest, HelperImageID: helperDigest,
		ToolImage: "example/tool@" + toolDigest, ToolImageID: toolDigest,
		Platform: "linux/amd64", Profile: pv.Offline,
		NodeSelectorKey: "orka.ai/validation-sandbox", NodeSelectorValue: pv.Offline,
	})
	require.NoError(t, err)
	service.SetJobRenderer(service.BuildValidationJob)

	runScript := pv.FrozenFile{Path: "run.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Executable: true}
	runScript.Digest = pv.Digest(runScript.Content)
	delta := []byte("synthetic-delta-tar")
	diff := []byte("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n")
	meta := &pv.ApplicationSourceMetadata{
		Version:  pv.ApplicationProtocolVersion,
		Original: pv.ApplicationArchiveMetadata{ArchiveDigest: pv.Digest([]byte("orig-meta")), ArchiveBytes: 1 << 20, ContentBytes: 800 << 10, Entries: 70},
		Patched:  &pv.ApplicationArchiveMetadata{ArchiveDigest: pv.Digest([]byte("patch-meta")), ArchiveBytes: 1 << 20, ContentBytes: 800 << 10, Entries: 70},
	}
	metaBytes, err := json.Marshal(meta)
	require.NoError(t, err)

	manifest := pv.Manifest{
		Version: pv.SchemaVersion, Action: pv.VerifyPatch, Problem: "wrong key diagnostic",
		Scope:           []string{"repro and normal"},
		DeclaredChanges: []pv.DeclaredChange{{Kind: "source", Paths: []string{"a.go"}, Description: "fix key"}},
		Files:           []pv.FrozenFile{runScript},
		Sources: pv.Sources{
			Repository:  "https://github.com/example/keda",
			Original:    pv.SourceIdentity{Commit: strings.Repeat("1", 40), Tree: strings.Repeat("2", 40), ArchiveDigest: meta.Original.ArchiveDigest},
			Patched:     pv.SourceIdentity{Tree: strings.Repeat("3", 40), ArchiveDigest: meta.Patched.ArchiveDigest},
			PatchDigest: pv.Digest(diff),
			DiffDigest:  pv.Digest(diff),
			DeltaDigest: pv.Digest(delta),
		},
		ApplicationSourceMetadata: meta,
		Environment: pv.Environment{
			Image: service.config.ToolImage, ImageID: service.config.ToolImageID,
			Platform: "linux/amd64", Profile: pv.Offline,
			Dependencies: map[string]string{
				"orka.kubernetes.policy":            pv.KubernetesPolicyVersion,
				pv.FullCheckoutPolicyKey:            pv.FullCheckoutPolicy,
				helperImageKey:                      service.config.HelperImage,
				helperImageIDKey:                    service.config.HelperImageID,
				"orka.remediation.general-image":    "example/general@" + generalDigest,
				"orka.remediation.general-image-id": generalDigest,
			},
		},
		Checks: []pv.Check{
			{ID: "repro-1", Kind: pv.Reproduction, Command: []string{"/checks/run.sh", "1"}, Healthy: pv.Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: pv.Expectation{ExitCode: 1, Stdout: "bad\n"}, TimeoutSeconds: 10},
			{ID: "repro-2", Kind: pv.Reproduction, Command: []string{"/checks/run.sh", "2"}, Healthy: pv.Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: pv.Expectation{ExitCode: 1, Stdout: "bad\n"}, TimeoutSeconds: 10},
			{ID: "normal-1", Kind: pv.Normal, Command: []string{"/checks/run.sh", "3"}, Healthy: pv.Expectation{ExitCode: 0, Stdout: "ok\n"}, Failure: pv.Expectation{ExitCode: 1, Stdout: "bad\n"}, TimeoutSeconds: 10},
		},
	}
	manifest.ReportDigest, err = pv.StableReportDigest(manifest.Problem, manifest.Scope)
	require.NoError(t, err)
	require.NoError(t, pv.ValidateManifest(manifest))

	provenance := map[string][]byte{
		pv.Digest(metaBytes): metaBytes,
		runScript.Digest:     runScript.Content,
		pv.Digest(diff):      diff,
		pv.Digest(delta):     delta,
	}
	submission, err := service.Submit(t.Context(), "default", "operator", manifest, provenance)
	require.NoError(t, err)
	require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
	require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))

	loaded, err := store.GetKubernetesValidationSubmission(t.Context(), "default", submission.RequestID)
	require.NoError(t, err)
	require.NotNil(t, loaded.Binding)

	origJobName := validationJobName(loaded.RunID, pv.Original, pv.SideDispatchCheckID)
	origJob := &batchv1.Job{}
	require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, origJob))
	require.Len(t, origJob.Spec.Template.Spec.InitContainers, 2)
	require.Equal(t, checkoutContainerName, origJob.Spec.Template.Spec.InitContainers[0].Name)

	gate := &corev1.ConfigMap{}
	require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName + "-gate"}, gate))
	require.Equal(t, "false", gate.Data["ready"])

	netpol := &networkingv1.NetworkPolicy{}
	err = ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, netpol)
	require.True(t, apierrors.IsNotFound(err))

	origPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: origJobName + "-pod", Namespace: "default", UID: "pod-orig-uid",
			Labels:          origJob.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(origJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: origJob.Spec.Template.Spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: checkoutContainerName, ContainerID: "c-checkout", ImageID: generalDigest, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				{Name: "install-runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	origPod.Labels["job-name"] = origJobName
	require.NoError(t, ctrlClient.Create(t.Context(), origPod))

	require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
	require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, netpol))
	require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName + "-gate"}, gate))
	require.Equal(t, "true", gate.Data["ready"])

	patchedJobName := validationJobName(loaded.RunID, pv.Patched, pv.SideDispatchCheckID)
	patchedInput := &corev1.ConfigMap{}
	err = ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: patchedJobName + "-input"}, patchedInput)
	require.True(t, apierrors.IsNotFound(err))

	now := time.Now().UTC()
	makeSideReport := func(side, taskUID, podUID, tree string) pv.PodReport {
		ev := make([]pv.ExecutionEvidence, 0, len(manifest.Checks))
		for _, ch := range manifest.Checks {
			exp := ch.Healthy
			if side == pv.Original && ch.Kind == pv.Reproduction {
				exp = ch.Failure
			}
			obs := pv.Observation{
				RunID: loaded.RunID, AttemptID: loaded.AttemptID, TaskID: taskUID,
				ManifestDigest: loaded.Binding.ManifestDigest, Side: side, CheckID: ch.ID,
				SourceTree: tree, ImageID: manifest.Environment.ImageID, Origin: "runner",
				PodUID: podUID, StartedAt: now, FinishedAt: now.Add(time.Second),
				Executed: true, ExitCode: new(exp.ExitCode),
				StdoutDigest: pv.Digest([]byte(exp.Stdout)), StdoutBytes: len(exp.Stdout),
				StderrDigest: pv.Digest(nil),
			}
			ev = append(ev, pv.ExecutionEvidence{
				Observation: obs,
				Blobs:       map[string][]byte{obs.StdoutDigest: []byte(exp.Stdout), obs.StderrDigest: {}},
			})
		}
		return pv.PodReport{Version: pv.PodProtocolVersion, TaskUID: taskUID, PodUID: podUID, CheckEvidence: ev}
	}
	origReport := makeSideReport(pv.Original, loaded.OriginalTaskUID, string(origPod.UID), manifest.Sources.Original.Tree)
	require.Len(t, origReport.CheckEvidence, 3)

	require.NoError(t, ctrlClient.Delete(t.Context(), netpol))
	require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
	dispatch, err := store.GetKubernetesValidationDispatch(t.Context(), loaded.RunID, pv.Original, pv.SideDispatchCheckID)
	require.NoError(t, err)
	require.Equal(t, pv.DispatchFailed, dispatch.State)
	require.Contains(t, dispatch.Failure, "NetworkPolicy disappeared")
	err = ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, &networkingv1.NetworkPolicy{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestFullCheckoutSideGateRefusesOverlappingAllowNetworkPolicyBeforeAndAfterRelease(t *testing.T) {
	t.Run("before-gate-release", func(t *testing.T) {
		scheme := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, networkingv1.AddToScheme} {
			require.NoError(t, add(scheme))
		}
		counter := 0
		ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).
			WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				counter++
				if obj.GetUID() == "" {
					obj.SetUID(types.UID("uid-" + string(rune('a'+counter))))
				}
				obj.SetCreationTimestamp(metav1.Now())
				return c.Create(ctx, obj, opts...)
			}}).Build()
		db, err := sqlite.NewDB(":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		store := sqlite.NewStore(db, ":memory:")
		digest := pv.Digest([]byte("img"))
		service, err := New(ctrlClient, ctrlClient, kubernetesfake.NewSimpleClientset(), store, scheme, Config{
			Enabled: true, Namespace: "default",
			HelperImage: "example/helper@" + digest, HelperImageID: digest,
			ToolImage: "example/tool@" + digest, ToolImageID: digest,
			Platform: "linux/amd64", Profile: pv.Offline,
			NodeSelectorKey: "orka.ai/validation", NodeSelectorValue: "dedicated",
		})
		require.NoError(t, err)
		service.SetJobRenderer(service.BuildValidationJob)

		manifest, _ := testManifest(t, service)
		manifest.Action = pv.ValidateReport
		manifest.DeclaredChanges = nil
		manifest.Sources.Repository = "https://github.com/example/keda"
		manifest.Sources.Patched = pv.SourceIdentity{}
		manifest.Sources.DiffDigest = ""
		manifest.Sources.Original.ArchiveDigest = pv.Digest([]byte("meta"))
		manifest.ApplicationSourceMetadata = &pv.ApplicationSourceMetadata{
			Version: pv.ApplicationProtocolVersion,
			Original: pv.ApplicationArchiveMetadata{
				ArchiveDigest: manifest.Sources.Original.ArchiveDigest,
				Entries:       1, ArchiveBytes: 512, ContentBytes: 10,
			},
		}
		metaBytes, err := json.Marshal(manifest.ApplicationSourceMetadata)
		require.NoError(t, err)
		provenance := map[string][]byte{pv.Digest(metaBytes): metaBytes}
		manifest.Environment.Dependencies[pv.FullCheckoutPolicyKey] = pv.FullCheckoutPolicy
		manifest.Environment.Dependencies["orka.remediation.general-image"] = "example/general@" + digest
		manifest.Environment.Dependencies["orka.remediation.general-image-id"] = digest
		manifest.Files = []pv.FrozenFile{{Path: "check", Content: []byte("#!/bin/sh\n"), Digest: pv.Digest([]byte("#!/bin/sh\n")), Executable: true},
			{Path: "normal", Content: []byte("#!/bin/sh\n"), Digest: pv.Digest([]byte("#!/bin/sh\n")), Executable: true}}
		for _, f := range manifest.Files {
			provenance[f.Digest] = f.Content
		}
		require.NoError(t, pv.ValidateManifest(manifest))

		submission, err := service.Submit(t.Context(), "default", "user", manifest, provenance)
		require.NoError(t, err)
		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		loaded, err := service.GetSubmission(t.Context(), "default", submission.RequestID)
		require.NoError(t, err)

		origJobName := validationJobName(loaded.RunID, pv.Original, pv.SideDispatchCheckID)
		origJob := &batchv1.Job{}
		require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, origJob))

		require.NoError(t, ctrlClient.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "allow-egress", Namespace: "default"},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{validationRequestLabel: submission.RequestID}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{}},
			},
		}))

		origPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: origJobName + "-pod", Namespace: "default", UID: "pod-orig-uid",
				Labels:          origJob.Spec.Template.Labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(origJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
			},
			Spec: origJob.Spec.Template.Spec,
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{Name: checkoutContainerName, ContainerID: "c-checkout", ImageID: digest, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				},
			},
		}
		origPod.Labels["job-name"] = origJobName
		require.NoError(t, ctrlClient.Create(t.Context(), origPod))

		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		gate := &corev1.ConfigMap{}
		require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName + "-gate"}, gate))
		require.Equal(t, "false", gate.Data["ready"])
		dispatch, err := store.GetKubernetesValidationDispatch(t.Context(), loaded.RunID, pv.Original, pv.SideDispatchCheckID)
		require.NoError(t, err)
		require.Equal(t, pv.DispatchFailed, dispatch.State)
		require.Contains(t, dispatch.Failure, "overlapping NetworkPolicy")
	})

	t.Run("after-gate-release", func(t *testing.T) {
		scheme := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, networkingv1.AddToScheme} {
			require.NoError(t, add(scheme))
		}
		counter := 0
		ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).
			WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				counter++
				if obj.GetUID() == "" {
					obj.SetUID(types.UID("uid-" + string(rune('a'+counter))))
				}
				obj.SetCreationTimestamp(metav1.Now())
				return c.Create(ctx, obj, opts...)
			}}).Build()
		db, err := sqlite.NewDB(":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		store := sqlite.NewStore(db, ":memory:")
		digest := pv.Digest([]byte("img"))
		service, err := New(ctrlClient, ctrlClient, kubernetesfake.NewSimpleClientset(), store, scheme, Config{
			Enabled: true, Namespace: "default",
			HelperImage: "example/helper@" + digest, HelperImageID: digest,
			ToolImage: "example/tool@" + digest, ToolImageID: digest,
			Platform: "linux/amd64", Profile: pv.Offline,
			NodeSelectorKey: "orka.ai/validation", NodeSelectorValue: "dedicated",
		})
		require.NoError(t, err)
		service.SetJobRenderer(service.BuildValidationJob)

		manifest, _ := testManifest(t, service)
		manifest.Action = pv.ValidateReport
		manifest.DeclaredChanges = nil
		manifest.Sources.Repository = "https://github.com/example/keda"
		manifest.Sources.Patched = pv.SourceIdentity{}
		manifest.Sources.DiffDigest = ""
		manifest.Sources.Original.ArchiveDigest = pv.Digest([]byte("meta"))
		manifest.ApplicationSourceMetadata = &pv.ApplicationSourceMetadata{
			Version: pv.ApplicationProtocolVersion,
			Original: pv.ApplicationArchiveMetadata{
				ArchiveDigest: manifest.Sources.Original.ArchiveDigest,
				Entries:       1, ArchiveBytes: 512, ContentBytes: 10,
			},
		}
		metaBytes, err := json.Marshal(manifest.ApplicationSourceMetadata)
		require.NoError(t, err)
		provenance := map[string][]byte{pv.Digest(metaBytes): metaBytes}
		manifest.Environment.Dependencies[pv.FullCheckoutPolicyKey] = pv.FullCheckoutPolicy
		manifest.Environment.Dependencies["orka.remediation.general-image"] = "example/general@" + digest
		manifest.Environment.Dependencies["orka.remediation.general-image-id"] = digest
		manifest.Files = []pv.FrozenFile{{Path: "check", Content: []byte("#!/bin/sh\n"), Digest: pv.Digest([]byte("#!/bin/sh\n")), Executable: true},
			{Path: "normal", Content: []byte("#!/bin/sh\n"), Digest: pv.Digest([]byte("#!/bin/sh\n")), Executable: true}}
		for _, f := range manifest.Files {
			provenance[f.Digest] = f.Content
		}
		require.NoError(t, pv.ValidateManifest(manifest))

		submission, err := service.Submit(t.Context(), "default", "user", manifest, provenance)
		require.NoError(t, err)
		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		loaded, err := service.GetSubmission(t.Context(), "default", submission.RequestID)
		require.NoError(t, err)

		origJobName := validationJobName(loaded.RunID, pv.Original, pv.SideDispatchCheckID)
		origJob := &batchv1.Job{}
		require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName}, origJob))

		origPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: origJobName + "-pod", Namespace: "default", UID: "pod-orig-uid",
				Labels:          origJob.Spec.Template.Labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(origJob, batchv1.SchemeGroupVersion.WithKind("Job"))},
			},
			Spec: origJob.Spec.Template.Spec,
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{Name: checkoutContainerName, ContainerID: "c-checkout", ImageID: digest, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				},
			},
		}
		origPod.Labels["job-name"] = origJobName
		require.NoError(t, ctrlClient.Create(t.Context(), origPod))

		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		gate := &corev1.ConfigMap{}
		require.NoError(t, ctrlClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: origJobName + "-gate"}, gate))
		require.Equal(t, "true", gate.Data["ready"])

		require.NoError(t, ctrlClient.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "late-allow-egress", Namespace: "default"},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{}},
			},
		}))

		require.NoError(t, service.Advance(t.Context(), "default", submission.RequestID))
		dispatch, err := store.GetKubernetesValidationDispatch(t.Context(), loaded.RunID, pv.Original, pv.SideDispatchCheckID)
		require.NoError(t, err)
		require.Equal(t, pv.DispatchFailed, dispatch.State)
		require.Contains(t, dispatch.Failure, "overlapping NetworkPolicy")
	})
}
