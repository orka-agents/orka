package controller

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (f *externalRuntimePoolFixture) replaceWorkload(t *testing.T, mutate func(*workspacev1alpha1.WorkloadRequest)) {
	t.Helper()
	ctx := context.Background()
	workspace := f.currentWorkspace(t)
	status := workspace.Status.DeepCopy()
	mutate(workspace.Spec.Workload)
	if err := f.r.Update(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	workspace.Status = *status
	if err := f.r.Status().Update(ctx, workspace); err != nil {
		t.Fatal(err)
	}
}

func TestExternalRuntimePoolClosesAdmissionForUntrustedState(t *testing.T) {
	t.Parallel()
	sealed := func(t *testing.T, mutate func(*workspacev1alpha1.WorkloadRequest)) func(*workspacev1alpha1.WorkloadRequest) {
		return func(request *workspacev1alpha1.WorkloadRequest) {
			mutate(request)
			revision, err := workspacev1alpha1.WorkloadRevision(*request)
			if err != nil {
				t.Fatal(err)
			}
			request.Revision = revision
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *externalRuntimePoolFixture)
	}{
		{name: "workload without its seal", mutate: func(t *testing.T, f *externalRuntimePoolFixture) {
			f.replaceWorkload(t, func(r *workspacev1alpha1.WorkloadRequest) { r.Revision = "sha256:" + strings.Repeat("9", 64) })
		}},
		{name: "workload with an extra container", mutate: func(t *testing.T, f *externalRuntimePoolFixture) {
			f.replaceWorkload(t, sealed(t, func(r *workspacev1alpha1.WorkloadRequest) {
				spec := &r.Runtime.Template.Spec
				spec.Containers = append(spec.Containers, corev1.Container{Name: "extra", Image: spec.Containers[0].Image})
			}))
		}},
		{name: "workload of another pool", mutate: func(t *testing.T, f *externalRuntimePoolFixture) {
			f.replaceWorkload(t, sealed(t, func(r *workspacev1alpha1.WorkloadRequest) { r.Runtime.PoolBinding.UID = "foreign-pool-uid" }))
		}},
		{name: "provider changed since binding", mutate: func(t *testing.T, f *externalRuntimePoolFixture) {
			provider := &workspacev1alpha1.ExecutionWorkspaceProvider{}
			if err := f.r.Get(context.Background(), client.ObjectKeyFromObject(f.provider), provider); err != nil {
				t.Fatal(err)
			}
			provider.Generation++
			if err := f.r.Update(context.Background(), provider); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "Pod changed while a Task attaches", mutate: func(t *testing.T, f *externalRuntimePoolFixture) {
			f.attachWithGenerationLag(t, nil)
			reference := f.currentWorkspace(t).Status.Allocation.Startup.Pod
			pod := &corev1.Pod{}
			if err := f.r.Get(context.Background(), client.ObjectKey{Namespace: reference.Namespace, Name: reference.Name}, pod); err != nil {
				t.Fatal(err)
			}
			pod.Spec.Containers[0].Image = "unapproved:latest"
			if err := f.r.Update(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := servedExternalPool(t)
			before := runtimePoolTestGetPool(t, f.r, f.pool).Status.ActiveInstance.DeepCopy()
			test.mutate(t, f)
			runtimePoolReconcile(t, f.r, f.pool)
			status := runtimePoolTestGetPool(t, f.r, f.pool).Status
			if status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed {
				t.Errorf("admission = %s: %s", status.AdmissionState, status.Message)
			}
			if status.ActiveInstance == nil || status.ActiveInstance.PodUID != before.PodUID {
				t.Errorf("the record of the running instance was lost: %#v", status.ActiveInstance)
			}
			if f.currentWorkspace(t).Spec.Retirement != nil {
				t.Error("untrusted state authorized stopping the runtime")
			}
		})
	}
}

func TestExternalRuntimePoolReplacesWorkloadOnlyAfterProvenStop(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		foreignRevision bool
		podRemains      bool
		wantReplacement bool
	}{
		{name: "proven stop", wantReplacement: true},
		{name: "stop reported for another request", foreignRevision: true},
		{name: "Pod still present", podRemains: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newExternalRuntimePoolFixture(t)
			workspace, pod := f.serve(t)
			auth := runtimePoolTestPrivateAuthSecret(t, f.r, f.pool)
			workspace.Status.Allocation.State = workspacev1alpha1.AllocationStopped
			workspace.Status.Allocation.Startup = nil
			if test.foreignRevision {
				workspace.Status.Allocation.Identity.RequestRevision = "sha256:" + strings.Repeat("9", 64)
			}
			if err := f.r.Status().Update(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			if !test.podRemains {
				if err := f.r.Delete(ctx, &pod); err != nil {
					t.Fatal(err)
				}
			}
			for range 6 {
				runtimePoolReconcile(t, f.r, f.pool)
			}
			replaced := f.currentWorkspace(t).Spec.Workload.Sequence != workspace.Spec.Workload.Sequence
			if replaced != test.wantReplacement {
				t.Errorf("replacement published = %v, want %v", replaced, test.wantReplacement)
			}
			current := runtimePoolTestPrivateAuthSecret(t, f.r, f.pool)
			rotated := !bytes.Equal(auth.Data[runtimePoolControllerTokenKey], current.Data[runtimePoolControllerTokenKey])
			if rotated != test.wantReplacement {
				t.Errorf("credentials rotated = %v, want %v", rotated, test.wantReplacement)
			}
		})
	}
}

func TestExternalRuntimePoolStaysClosedUntilCredentialsAreInstalled(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.materialize(t)
	f.r.WorkspaceCredentialSeeder = func(context.Context, string, string, []byte, harnessv2.CredentialBootstrapRequest) (bool, error) {
		return false, errors.New("bootstrap unavailable")
	}
	runtimePoolReconcile(t, f.r, f.pool)
	if status := runtimePoolTestGetPool(t, f.r, f.pool).Status; status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed || status.ActiveInstance != nil {
		t.Fatalf("a runtime without credentials was admitted: %#v", status)
	}
}

func TestExternalNativeWorkerEvictionStartsWhileATaskAttaches(t *testing.T) {
	t.Parallel()
	f, _, pod, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	f.supervisor.probe = runtimePoolValidProbe(f.pool, &pod, "native-recycle-boot", false)
	runtimePoolReconcile(t, f.r, f.pool)
	f.attachWithGenerationLag(t, nil)
	terminateNativeWorker(t, f, worker)
	runtimePoolReconcile(t, f.r, f.pool)
	if record := evictionRecord(t, f); record == nil || record.Source != externalEvictionSourceWorker {
		t.Fatalf("worker eviction record = %#v", record)
	}
}
