package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
)

const commentRequesterStatusReviewType = "ReviewRequestersReady"

func commentRequesterStatusCondition(conditionType string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: reason, ObservedGeneration: 2, LastTransitionTime: metav1.Unix(1700000000, 0)}
}

func newCommentRequesterStatusEnv(t *testing.T, requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec, funcs interceptor.Funcs, conditions ...metav1.Condition) (*commentTestEnv, *commentRequestersGitHub) {
	t.Helper()
	env, github := newCommentRequestersEnv(t, requesters, nil)
	monitor := env.monitor.DeepCopy()
	monitor.ResourceVersion = ""
	monitor.Generation = 2
	monitor.Status.Conditions = conditions
	env.client = fake.NewClientBuilder().
		WithScheme(env.client.Scheme()).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
		WithObjects(monitor, githubWebhookGitSecret()).
		WithInterceptorFuncs(funcs).
		Build()
	env.server = NewServer(env.client, nil, ServerConfig{RepositoryMonitorStore: env.store})
	return env, github
}

func commentRequesterStatusMonitor(t *testing.T, env *commentTestEnv) *corev1alpha1.RepositoryMonitor {
	t.Helper()
	monitor := &corev1alpha1.RepositoryMonitor{}
	if err := env.client.Get(t.Context(), crclient.ObjectKeyFromObject(env.monitor), monitor); err != nil {
		t.Fatalf("get monitor: %v", err)
	}
	return monitor
}

func requireCommentRequesterStatus(t *testing.T, env *commentTestEnv, status metav1.ConditionStatus, reason string) {
	t.Helper()
	monitor := commentRequesterStatusMonitor(t, env)
	got := meta.FindStatusCondition(monitor.Status.Conditions, controller.RepositoryMonitorCommentRequestersConditionType)
	if got == nil || got.Status != status || got.Reason != reason || got.ObservedGeneration != monitor.Generation {
		t.Fatalf("condition = %+v, want %s %s at generation %d", got, status, reason, monitor.Generation)
	}
	if strings.Contains(got.Message, commentTestAuthor) || strings.Contains(got.Message, "lookup refused") {
		t.Fatalf("message = %q, want neither the requester nor the GitHub response", got.Message)
	}
}

func requireReviewRequesterStatus(t *testing.T, env *commentTestEnv, want metav1.Condition) {
	t.Helper()
	got := meta.FindStatusCondition(commentRequesterStatusMonitor(t, env).Status.Conditions, commentRequesterStatusReviewType)
	if got == nil || got.Status != want.Status || got.Reason != want.Reason || got.Message != want.Message || !got.LastTransitionTime.Equal(&want.LastTransitionTime) {
		t.Fatalf("review condition = %+v, want %+v", got, want)
	}
}

func TestGitHubCommentRequesterStatusReportsAndClears(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failure    int
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{name: "CODEOWNERS missing", failure: http.StatusNotFound, wantStatus: metav1.ConditionFalse, wantReason: "CodeOwnersUnavailable"},
		{name: "CODEOWNERS refused", failure: http.StatusForbidden, wantStatus: metav1.ConditionFalse, wantReason: "GitHubPermissionMissing"},
		{name: "server error", failure: http.StatusBadGateway, wantStatus: metav1.ConditionUnknown, wantReason: "RequesterLookupFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := commentRequesterStatusCondition(commentRequesterStatusReviewType, metav1.ConditionFalse, "TeamNotVisible")
			env, github := newCommentRequesterStatusEnv(t, commentRequestersCodeOwners(), interceptor.Funcs{}, review)
			spec := commentRequesterStatusMonitor(t, env).Spec
			payload := commentTestPayload{body: "/orka ask what is this"}

			github.failures[commentRequestersTestOwnersPath] = tc.failure
			if status, response := env.deliver(t, "delivery-unavailable", payload); status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d response = %#v, want the command held", status, response)
			}
			requireCommentRequesterStatus(t, env, tc.wantStatus, tc.wantReason)
			requireReviewRequesterStatus(t, env, review)

			clear(github.failures)
			if status, response := env.deliver(t, "delivery-recovered", payload); status != http.StatusCreated {
				t.Fatalf("status = %d response = %#v, want the command accepted", status, response)
			}
			requireCommentRequesterStatus(t, env, metav1.ConditionTrue, "RequestersReadable")
			requireReviewRequesterStatus(t, env, review)
			if got := commentRequesterStatusMonitor(t, env).Spec; !reflect.DeepEqual(got, spec) {
				t.Fatalf("spec = %#v, want it unchanged", got)
			}
		})
	}
}

func TestGitHubCommentRequesterStatusNeverAdmits(t *testing.T) {
	ready := commentRequesterStatusCondition(controller.RepositoryMonitorCommentRequestersConditionType, metav1.ConditionTrue, "RequestersReadable")
	env, github := newCommentRequesterStatusEnv(t, commentRequestersTeams(), interceptor.Funcs{}, ready)
	github.members = map[string]string{}
	env.deliver(t, "delivery-refused", commentTestPayload{body: "/orka plan"})
	requireCommentRequesterRefused(t, env)
	requireCommentRequesterStatus(t, env, metav1.ConditionTrue, "RequestersReadable")
}

func TestGitHubCommentRequesterStatusIsRemovedWhenUnset(t *testing.T) {
	review := commentRequesterStatusCondition(commentRequesterStatusReviewType, metav1.ConditionFalse, "TeamNotVisible")
	stale := commentRequesterStatusCondition(controller.RepositoryMonitorCommentRequestersConditionType, metav1.ConditionFalse, "CodeOwnersUnavailable")
	env, github := newCommentRequesterStatusEnv(t, nil, interceptor.Funcs{}, review, stale)
	if status, response := env.deliver(t, "delivery-unset", commentTestPayload{body: "/orka plan"}); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want the command accepted", status, response)
	}
	if got := meta.FindStatusCondition(commentRequesterStatusMonitor(t, env).Status.Conditions, stale.Type); got != nil {
		t.Fatalf("condition = %+v, want it removed", got)
	}
	requireReviewRequesterStatus(t, env, review)
	if len(github.paths) != 0 {
		t.Fatalf("requester lookups = %q, want none", github.paths)
	}
}

func TestGitHubCommentRequesterStatusSkipsAnOutdatedMonitor(t *testing.T) {
	env, _ := newCommentRequesterStatusEnv(t, commentRequestersCodeOwners(), interceptor.Funcs{})
	handlers := &Handlers{client: env.client}
	for name, change := range map[string]func(*corev1alpha1.RepositoryMonitor){
		"generation": func(monitor *corev1alpha1.RepositoryMonitor) { monitor.Generation-- },
		"identity":   func(monitor *corev1alpha1.RepositoryMonitor) { monitor.UID = "replaced" },
	} {
		checked := commentRequesterStatusMonitor(t, env)
		change(checked)
		handlers.reportRepositoryMonitorCommentRequesters(t.Context(), checked, false, true, nil)
		if got := commentRequesterStatusMonitor(t, env).Status.Conditions; len(got) != 0 {
			t.Fatalf("%s: conditions = %+v, want none from an outdated check", name, got)
		}
	}
}

func TestGitHubCommentRequesterStatusKeepsAConcurrentReviewUpdate(t *testing.T) {
	before := commentRequesterStatusCondition(commentRequesterStatusReviewType, metav1.ConditionTrue, "RequestersReadable")
	after := commentRequesterStatusCondition(commentRequesterStatusReviewType, metav1.ConditionFalse, "TeamNotVisible")
	patches := 0
	funcs := interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c crclient.Client, subResource string, obj crclient.Object, patch crclient.Patch, opts ...crclient.SubResourcePatchOption) error {
		patches++
		if patches == 1 {
			latest := &corev1alpha1.RepositoryMonitor{}
			if err := c.Get(ctx, crclient.ObjectKeyFromObject(obj), latest); err != nil {
				return err
			}
			latest.Status.Conditions = []metav1.Condition{after}
			if err := c.Status().Update(ctx, latest); err != nil {
				return err
			}
		}
		return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
	}}
	env, _ := newCommentRequesterStatusEnv(t, commentRequestersCodeOwners(), funcs, before)
	env.deliver(t, "delivery-conflict", commentTestPayload{body: "/orka plan"})
	if patches != 2 {
		t.Fatalf("status patches = %d, want one conflict and one retry", patches)
	}
	requireCommentRequesterStatus(t, env, metav1.ConditionTrue, "RequestersReadable")
	requireReviewRequesterStatus(t, env, after)
}

func TestGitHubCommentRequesterStatusFailureDoesNotChangeAdmission(t *testing.T) {
	funcs := interceptor.Funcs{SubResourcePatch: func(context.Context, crclient.Client, string, crclient.Object, crclient.Patch, ...crclient.SubResourcePatchOption) error {
		return errors.New("status unavailable")
	}}
	env, _ := newCommentRequesterStatusEnv(t, commentRequestersCodeOwners(), funcs)
	if status, response := env.deliver(t, "delivery-status-failure", commentTestPayload{body: "/orka plan"}); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want the admitted command accepted", status, response)
	}
}

func TestGitHubCommentRequesterStatusHiddenTeamBeforeMember(t *testing.T) {
	requesters := commentRequestersTeams()
	requesters.Teams = []string{"acme/hidden", commentRequestersTestTeam}
	env, _ := newCommentRequesterStatusEnv(t, requesters, interceptor.Funcs{})
	status, _ := env.deliver(t, "delivery-hidden", commentTestPayload{body: "/orka ask"})
	if status != http.StatusServiceUnavailable || len(env.commands(t)) != 0 {
		t.Fatalf("status = %d, want unavailable and no accepted commands", status)
	}
	requireCommentRequesterStatus(t, env, metav1.ConditionFalse, "TeamNotVisible")
}
