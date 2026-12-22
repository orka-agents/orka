package controller

import (
	"bytes"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const acpTeammateFullMonitor = "project"

type acpTeammateFullRun struct {
	*acpTeammateSQLiteRun
	reviews         *k8sfake.Clientset
	secretsReadable atomic.Bool
}

func newACPTeammateFullRun(t *testing.T) *acpTeammateFullRun {
	t.Helper()
	r := &acpTeammateFullRun{acpTeammateSQLiteRun: newACPTeammateSQLiteRun(t), reviews: k8sfake.NewClientset()}
	r.reviews.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		requested := review.Spec.ResourceAttributes
		switch requested.Resource {
		case teammateBrokerMonitorResource:
			review.Status.Allowed = requested.Name == acpTeammateFullMonitor && (requested.Verb == "get" || requested.Verb == "list")
		case "secrets":
			review.Status.Allowed = r.secretsReadable.Load()
		}
		return true, review, nil
	})

	require.NoError(t, r.kube.Create(r.ctx, &corev1alpha1.RepositoryMonitor{
		ObjectMeta: metav1.ObjectMeta{Namespace: teammateLifecycleNamespace, Name: acpTeammateFullMonitor},
		Spec:       corev1alpha1.RepositoryMonitorSpec{RepoURL: acpReadinessTestRepo, Branch: "main"},
	}))
	teammate := r.teammate()
	teammate.Spec.Purview.Monitors = []string{acpTeammateFullMonitor}
	require.NoError(t, r.kube.Update(r.ctx, teammate))

	owners, err := teammatepolicy.NewRegistry(r.owners...)
	require.NoError(t, err)
	turns, err := NewACPTeammateTurns(ACPTeammateTurnDependencies{
		Enabled: true, Store: r.inbox, Epochs: r.dispatcher.Epochs, Reader: r.kube, Owners: owners,
		ReviewAccess: teammatepolicy.NewEligibilityAccessReview(r.reviews),
	})
	require.NoError(t, err)
	r.queuer.TeammateTurns, r.dispatcher.TeammateTurns = turns, turns
	r.queuer.KubeClient, r.queuer.Mode = r.reviews, executionmode.HarnessV2
	r.reconciler.Hooks, err = NewTeammateHooks(TeammateHookOptions{
		Tasks: r.queuer, Inbox: r.inbox, Owners: owners,
		ProviderProxy: RuntimePoolProviderProxyConfig{
			BaseURL: "http://provider-auth-proxy.orka-system.svc:8080", Namespace: "orka-system",
			PodLabels:   map[string]string{"app.kubernetes.io/component": "provider-auth-proxy"},
			BearerToken: bytes.Clone(runtimePoolTestProviderToken),
		},
	})
	require.NoError(t, err)
	return r
}

func (r *acpTeammateFullRun) teammate() *corev1alpha1.Teammate {
	r.t.Helper()
	teammate := &corev1alpha1.Teammate{}
	require.NoError(r.t, r.kube.Get(
		r.ctx, client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: teammateLifecycleName}, teammate,
	))
	return teammate
}

func (r *acpTeammateFullRun) reconcileTo(status metav1.ConditionStatus, reason string) {
	r.t.Helper()
	r.reconcile()
	ready := meta.FindStatusCondition(r.teammate().Status.Conditions, teammateConditionReady)
	require.NotNil(r.t, ready)
	require.Equal(r.t, status, ready.Status, ready.Message)
	require.Equal(r.t, reason, ready.Reason, ready.Message)
}

func (r *acpTeammateFullRun) requireSettled(turn storagev1.TeammateTurn, expected bool) {
	r.t.Helper()
	settled, err := r.reconciler.Hooks.TurnSettled(r.ctx, r.teammate(), turn, r.task(turn.TaskName))
	require.NoError(r.t, err)
	require.Equal(r.t, expected, settled)
}

func (r *acpTeammateFullRun) requireRestrictiveReviews() {
	r.t.Helper()
	reviewed := make(map[string]struct{})
	for _, action := range r.reviews.Actions() {
		created, ok := action.(k8stesting.CreateAction)
		require.True(r.t, ok)
		review, ok := created.GetObject().(*authorizationv1.SubjectAccessReview)
		require.True(r.t, ok)
		require.Equal(r.t, "system:serviceaccount:"+teammateLifecycleNamespace+":"+teammateLifecycleAgent, review.Spec.User)
		requested := review.Spec.ResourceAttributes
		require.Equal(r.t, teammateLifecycleNamespace, requested.Namespace)
		reviewed[strings.TrimSpace(requested.Verb+" "+requested.Resource+" "+requested.Name)] = struct{}{}
	}
	for _, required := range []string{
		"get " + teammateBrokerMonitorResource + " " + acpTeammateFullMonitor,
		"list " + teammateBrokerMonitorResource + " " + acpTeammateFullMonitor,
		"create tasks", "update agents", "update " + teammateBrokerMonitorResource,
		"get secrets", "create pods", "create serviceaccounts",
	} {
		require.Contains(r.t, reviewed, required)
	}
}

func TestACPDispatcherRunsTeammateTurnsWithProductionHooksAndSQLite(t *testing.T) {
	t.Parallel()
	questions := []string{
		"Which harbor crane stopped overnight?",
		"Did the lighthouse relay recover afterwards?",
		"Should the ferry timetable change tomorrow?",
	}
	r := newACPTeammateFullRun(t)

	r.secretsReadable.Store(true)
	r.reconcileTo(metav1.ConditionFalse, teammateReasonPermissionsInvalid)
	_, err := r.inbox.ReconcileTeammateClaim(r.ctx, storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: teammateLifecycleNamespace, UID: teammateLifecycleUID},
		Action:        teammateActionInspect,
	})
	require.ErrorIs(t, err, storagev1.ErrNotFound)

	r.secretsReadable.Store(false)
	r.reconcileTo(metav1.ConditionTrue, teammateReasonReady)
	require.Equal(t, teammateClaimHeld, r.claim().State)

	projector := &ACPOutboxProjector{
		Client: r.kube, Store: r.control, Epochs: r.dispatcher.Epochs, WorkerID: "teammate-full-test",
	}
	for i, question := range questions[:2] {
		bound, task := r.bindNext(r.send(fmt.Sprintf("question-%d", i), question))
		r.reconcileTo(metav1.ConditionTrue, teammateReasonReady)
		require.Equal(t, bound, r.turn(""))
		require.Len(t, r.tasks(), i+1)
		r.requireSettled(bound, false)

		completed := r.dispatch(bound, task)
		r.requireSettled(completed, false)
		require.NoError(t, projector.projectOnce(r.ctx))
		r.requireSettled(completed, true)
		r.reconcileTo(metav1.ConditionTrue, teammateReasonReady)

		prompts := r.sentPrompts()
		require.Len(t, prompts, i+1)
		require.Contains(t, prompts[i], teammateLifecycleCharter)
		require.NotContains(t, prompts[i], TeammateTurnPrompt)
		require.Equal(t, i, countACPTeammateSQLiteReplies(prompts[i]))
		for _, included := range questions[:i+1] {
			require.Equal(t, 1, strings.Count(prompts[i], included))
		}
	}
	r.requireRestrictiveReviews()

	r.secretsReadable.Store(true)
	waiting := r.send("question-2", questions[2])
	r.reconcileTo(metav1.ConditionFalse, teammateReasonPermissionsInvalid)
	require.EqualValues(t, 1, r.claim().Queued)
	require.Empty(t, r.claim().ActiveEntryID)
	require.Empty(t, r.answers(waiting.EntryID))
	require.Len(t, r.tasks(), 2)
	require.Len(t, r.sentPrompts(), 2)
	r.requirePrivateTextOnlyInInbox(questions...)
}
