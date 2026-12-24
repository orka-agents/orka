package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/operatoraccess"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestSettleACPClassWorkspaceKeepsWorkspaceItMayNotDelete(t *testing.T) {
	t.Parallel()
	const retain = workspacev1alpha1.WorkspaceDeletionAction("Retain")
	for _, test := range []struct {
		name     string
		mutate   func(*workspacev1alpha1.ExecutionWorkspace, *corev1alpha1.Task)
		wantDone bool
	}{
		{name: "Task action outside the workspace policy", mutate: func(_ *workspacev1alpha1.ExecutionWorkspace, task *corev1alpha1.Task) {
			task.Status.Execution = nil
			task.Spec.Execution.Workspace.OnDetach = corev1alpha1.WorkspaceOnDetachPolicy(workspacev1alpha1.WorkspaceOnDetachSuspend)
		}},
		{name: "unknown recorded action", mutate: func(w *workspacev1alpha1.ExecutionWorkspace, _ *corev1alpha1.Task) {
			w.Annotations[acpWorkspaceDetachActionAnnotation] = "Hibernate"
		}},
		{name: "retained provider resources", mutate: func(w *workspacev1alpha1.ExecutionWorkspace, _ *corev1alpha1.Task) {
			w.Spec.Lifecycle.DeletionPolicy.ProviderResources = retain
		}},
		{name: "retained volumes", mutate: func(w *workspacev1alpha1.ExecutionWorkspace, _ *corev1alpha1.Task) {
			w.Spec.Lifecycle.DeletionPolicy.PersistentVolumes = retain
		}},
		{name: "retained checkpoints of a tainted workspace", mutate: func(w *workspacev1alpha1.ExecutionWorkspace, _ *corev1alpha1.Task) {
			w.Annotations[operatoraccess.TaintAnnotation] = "x"
			w.Spec.Lifecycle.DeletionPolicy.Checkpoints = retain
		}},
		{name: "quarantined workspace", wantDone: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace, _ *corev1alpha1.Task) {
			w.Spec.DesiredState = workspacev1alpha1.ExecutionWorkspaceDesiredQuarantined
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			workspace := acpAdapterWorkspace(t, "")
			task := acpClassTestTask(func(task *corev1alpha1.Task) {
				task.Labels = map[string]string{acpExecutionWorkspaceLinkLabel: workspace.Name}
				task.Annotations = map[string]string{acpExecutionWorkspaceUIDAnnotation: string(workspace.UID)}
				task.Status.Execution = &corev1alpha1.TaskExecutionStatus{RuntimePoolName: acpTestSessionPoolName}
			})
			workspace.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: corev1alpha1.GroupVersion.String(), Kind: taskResourceKind, Name: task.Name, UID: task.UID,
			}}
			test.mutate(workspace, task)
			r := acpClassTestReconciler(t, workspace, task)
			done, err := r.settleACPClassWorkspace(ctx, task)
			if done != test.wantDone || (err == nil) != test.wantDone {
				t.Errorf("settle = %v, %v, want done %v", done, err, test.wantDone)
			}
			current := &workspacev1alpha1.ExecutionWorkspace{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(workspace), current); err != nil {
				t.Fatalf("settlement removed a workspace it may not delete: %v", err)
			}
			if !current.DeletionTimestamp.IsZero() || current.Spec.DesiredState != workspace.Spec.DesiredState {
				t.Fatalf("settlement changed the workspace: deleting=%v desired=%s", current.DeletionTimestamp, current.Spec.DesiredState)
			}
		})
	}
}

func TestSettleACPClassWorkspaceRecoversLinkOnlyForOwnSession(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		sessionUID string
		want       workspacev1alpha1.ExecutionWorkspaceDesiredState
	}{
		{name: "own Session", sessionUID: suspendTestSessionUID, want: workspacev1alpha1.ExecutionWorkspaceDesiredSuspended},
		{name: "replaced Session", sessionUID: "other-session-uid", want: workspacev1alpha1.ExecutionWorkspaceDesiredReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			workspace := acpAdapterWorkspace(t, "")
			workspace.Spec.SessionRef = &workspacev1alpha1.ObjectIdentityReference{Name: acpTestSessionName, UID: types.UID(suspendTestSessionUID)}
			workspace.Spec.Lifecycle.AllowedOnDetach = append(workspace.Spec.Lifecycle.AllowedOnDetach, workspacev1alpha1.WorkspaceOnDetachSuspend)
			workspace.Annotations[acpWorkspaceDetachActionAnnotation] = string(workspacev1alpha1.WorkspaceOnDetachSuspend)
			workspace.Annotations[acpWorkspaceDurableSessionCommittedAnnotation] = "1"
			task := retentionSettlementTask("lost-link", "lost-link-uid", workspace, workspacev1alpha1.WorkspaceOnDetachSuspend)
			delete(task.Annotations, acpExecutionWorkspaceUIDAnnotation)
			r := acpClassTestReconciler(t, append(suspendableSubstrateFixture(t).objects(), workspace, task)...)
			task = bindSuspendableSessionTaskForSettlement(t, r, task)
			attachQuotaSessionStores(r, map[string]string{acpTestSessionName: test.sessionUID})
			if done, err := r.settleACPClassWorkspace(ctx, task); err != nil || !done {
				t.Fatalf("settle = %v, %v", done, err)
			}
			current := &workspacev1alpha1.ExecutionWorkspace{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(workspace), current); err != nil {
				t.Fatal(err)
			}
			if current.Spec.DesiredState != test.want {
				t.Fatalf("desired state = %s, want %s", current.Spec.DesiredState, test.want)
			}
		})
	}
}

func TestEnsureACPClassWorkspaceFailsOnlyWhenRecoveryIsImpossible(t *testing.T) {
	t.Parallel()
	denied := func(reason string, generationLag int64) func(*workspacev1alpha1.ExecutionWorkspace) {
		return func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.Conditions = []metav1.Condition{{Type: string(workspacev1alpha1.ConditionWorkspaceAdmitted), Status: metav1.ConditionFalse,
				Reason: reason, ObservedGeneration: w.Generation - generationLag}}
		}
	}
	for _, test := range []struct {
		name     string
		mutate   func(*workspacev1alpha1.ExecutionWorkspace)
		terminal bool
	}{
		{name: "suspension failed without a checkpoint", terminal: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Spec.DesiredState = workspacev1alpha1.ExecutionWorkspaceDesiredSuspended
			w.Status.State = workspacev1alpha1.ExecutionWorkspaceStateFailed
		}},
		{name: "denial of an older generation", mutate: denied("ClassNotFound", 1)},
		{name: "temporary denial", mutate: denied("ProviderNotReady", 0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			task := suspendableSessionTask()
			r := acpClassTestReconciler(t, append(suspendableSubstrateFixture(t).objects(), task)...)
			resolved, err := r.resolveACPWorkspaceClass(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			binding, err := resolveACPWorkspaceBindingWithClass(task, suspendTestSessionUID, resolved)
			if err != nil {
				t.Fatal(err)
			}
			plan := ACPRuntimePlan{PoolName: acpTestSessionPoolName, Workspace: binding}
			if _, _, err := r.ensureACPClassWorkspace(ctx, task, plan); err != nil {
				t.Fatal(err)
			}
			workspace := &workspacev1alpha1.ExecutionWorkspace{}
			key := types.NamespacedName{Namespace: task.Namespace, Name: acpClassWorkspaceName(task, binding)}
			if err := r.Get(ctx, key, workspace); err != nil {
				t.Fatal(err)
			}
			admitTestACPWorkspace(t, r, workspace)
			test.mutate(workspace)
			status := workspace.Status.DeepCopy()
			if err := r.Update(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			workspace.Status = *status
			if err := r.Status().Update(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			_, ready, err := r.ensureACPClassWorkspace(ctx, task, plan)
			if ready || errors.Is(err, errACPWorkspaceBindingConflict) != test.terminal || (err != nil) != test.terminal {
				t.Errorf("ensure = %v, %v, want terminal %v", ready, err, test.terminal)
			}
			if err := r.Get(ctx, key, workspace); err != nil {
				t.Fatal(err)
			}
			if workspace.Spec.Attachment != nil {
				t.Error("an unusable workspace was attached")
			}
		})
	}
}

func TestACPWorkspaceRetentionHoldKeepsWorkspaceAndReleasesQuota(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*workspacev1alpha1.ExecutionWorkspace)
	}{
		{name: "attached", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.Status.AttachedEpoch = 1 }},
		{name: "idle timeout pending", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceLastDetachedAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
		}},
		{name: "unknown recorded action", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceDetachActionAnnotation] = "Hibernate"
		}},
		{name: "unknown class default", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Spec.Lifecycle.DefaultOnDetach = "Hibernate"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			workspace := retentionTestWorkspace(t, "acp-ws-retention-hold", func(w *workspacev1alpha1.ExecutionWorkspace) {
				w.Annotations[acpWorkspaceMaxSuspendedAnnotation] = "1"
				test.mutate(w)
			})
			c := acpAdapterTestClient(t, workspace)
			if err := c.Get(ctx, client.ObjectKeyFromObject(workspace), workspace); err != nil {
				t.Fatal(err)
			}
			lease, err := newACPSuspendQuotaLease(workspace, acpSuspendQuotaClaims{
				string(workspace.UID): {WorkspaceName: workspace.Name, ResourceVersion: "abandoned"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Create(ctx, lease); err != nil {
				t.Fatal(err)
			}
			if result := reconcileRetention(t, c, workspace); result.RequeueAfter <= 0 {
				t.Errorf("a held workspace must be checked again, got %+v", result)
			}
			current := &workspacev1alpha1.ExecutionWorkspace{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(workspace), current); err != nil {
				t.Fatal(err)
			}
			if !current.DeletionTimestamp.IsZero() || current.Spec.DesiredState != workspacev1alpha1.ExecutionWorkspaceDesiredReady {
				t.Errorf("held workspace changed: deleting=%v desired=%s", current.DeletionTimestamp, current.Spec.DesiredState)
			}
			held := &coordinationv1.Lease{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(lease), held); err != nil {
				t.Fatal(err)
			}
			claims, err := readACPSuspendQuotaClaims(held, workspace.Spec.ClassBinding.Name, workspace.Spec.ClassBinding.UID)
			if err != nil {
				t.Fatal(err)
			}
			if len(claims) != 0 {
				t.Errorf("the abandoned claim still blocks other suspensions: %#v", claims)
			}
		})
	}
}
