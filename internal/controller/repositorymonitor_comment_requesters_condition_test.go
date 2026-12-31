package controller

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestApplyRepositoryMonitorCommentRequestersCondition(t *testing.T) {
	const detail = "private-detail"
	codeOwners := commentRequestersTestCodeOwners()
	oneTeam := commentRequestersTestTeams()
	mixed := &corev1alpha1.RepositoryMonitorReviewRequestersSpec{CodeOwners: repositoryMonitorCodeOwnersRepository, Teams: []string{commentRequestersTestTeam}}
	missing := &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonCodeOwners, message: detail}
	hidden := &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonTeam, message: detail}
	forbidden := &repositoryMonitorGitHubAPIError{StatusCode: http.StatusForbidden, Body: detail}
	limited := &repositoryMonitorGitHubAPIError{StatusCode: http.StatusForbidden, Body: detail, RateLimited: true}
	unavailable := &repositoryMonitorGitHubAPIError{StatusCode: http.StatusBadGateway, Body: detail}
	ready := &metav1.Condition{Status: metav1.ConditionTrue, Reason: repositoryMonitorRequestersReasonReady, ObservedGeneration: 2}
	broken := &metav1.Condition{Status: metav1.ConditionFalse, Reason: repositoryMonitorRequestersReasonCodeOwners, ObservedGeneration: 2}
	staleReady := &metav1.Condition{Status: metav1.ConditionTrue, Reason: repositoryMonitorRequestersReasonReady, ObservedGeneration: 1}
	staleBroken := &metav1.Condition{Status: metav1.ConditionFalse, Reason: repositoryMonitorRequestersReasonCodeOwners, ObservedGeneration: 1}

	for _, tc := range []struct {
		name       string
		requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec
		skipped    bool
		existing   *metav1.Condition
		admitted   bool
		err        error
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{name: "missing CODEOWNERS", requesters: codeOwners, err: missing, wantStatus: metav1.ConditionFalse, wantReason: repositoryMonitorRequestersReasonCodeOwners},
		{name: "hidden team", requesters: oneTeam, err: hidden, wantStatus: metav1.ConditionFalse, wantReason: repositoryMonitorRequestersReasonTeam},
		{name: "refused lookup", requesters: codeOwners, err: forbidden, wantStatus: metav1.ConditionFalse, wantReason: repositoryMonitorRequestersReasonPermission},
		{name: "rate limited", requesters: codeOwners, err: limited, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonLookupFailed},
		{name: "other error", requesters: codeOwners, err: errors.New(detail), wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonLookupFailed},
		{name: "transient replaces ready", requesters: codeOwners, existing: ready, err: unavailable, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonLookupFailed},
		{name: "transient keeps a known problem", requesters: codeOwners, existing: broken, err: unavailable, wantStatus: metav1.ConditionFalse, wantReason: repositoryMonitorRequestersReasonCodeOwners},
		{name: "transient replaces a problem from an older generation", requesters: codeOwners, existing: staleBroken, err: unavailable, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonLookupFailed},
		{name: "admission clears", requesters: codeOwners, existing: broken, admitted: true, wantStatus: metav1.ConditionTrue, wantReason: repositoryMonitorRequestersReasonReady},
		{name: "refusal after a full check clears", requesters: mixed, existing: broken, wantStatus: metav1.ConditionTrue, wantReason: repositoryMonitorRequestersReasonReady},
		{name: "mixed admission clears without claiming readiness", requesters: mixed, existing: broken, admitted: true, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonNotAllChecked},
		{name: "mixed admission keeps ready", requesters: mixed, existing: ready, admitted: true, wantStatus: metav1.ConditionTrue, wantReason: repositoryMonitorRequestersReasonReady},
		{name: "mixed admission replaces ready from an older generation", requesters: mixed, existing: staleReady, admitted: true, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonNotAllChecked},
		{name: "completed pull request refusal confirms availability", requesters: codeOwners, wantStatus: metav1.ConditionTrue, wantReason: repositoryMonitorRequestersReasonReady},
		{name: "pull request refusal may skip CODEOWNERS", requesters: codeOwners, skipped: true, wantStatus: metav1.ConditionUnknown, wantReason: repositoryMonitorRequestersReasonNotAllChecked},
		{name: "pull request refusal keeps a known problem", requesters: codeOwners, skipped: true, existing: broken, wantStatus: metav1.ConditionFalse, wantReason: repositoryMonitorRequestersReasonCodeOwners},
		{name: "unset removes", existing: broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			monitor := &corev1alpha1.RepositoryMonitor{}
			monitor.Generation = 2
			monitor.Spec.Triggers.GitHub.Comments.Requesters = tc.requesters
			review := metav1.Condition{Type: repositoryMonitorReviewRequestersConditionType, Status: metav1.ConditionFalse, Reason: repositoryMonitorRequestersReasonTeam, Message: "review", ObservedGeneration: 1}
			monitor.Status.Conditions = []metav1.Condition{review}
			if tc.existing != nil {
				existing := *tc.existing
				existing.Type = RepositoryMonitorCommentRequestersConditionType
				monitor.Status.Conditions = append(monitor.Status.Conditions, existing)
			}
			ApplyRepositoryMonitorCommentRequestersCondition(monitor, tc.skipped, tc.admitted, tc.err)

			if got := meta.FindStatusCondition(monitor.Status.Conditions, repositoryMonitorReviewRequestersConditionType); got == nil || *got != review {
				t.Fatalf("review condition = %+v, want %+v", got, review)
			}
			got := meta.FindStatusCondition(monitor.Status.Conditions, RepositoryMonitorCommentRequestersConditionType)
			if tc.wantStatus == "" {
				if got != nil {
					t.Fatalf("condition = %+v, want none", got)
				}
				return
			}
			if got == nil || got.Status != tc.wantStatus || got.Reason != tc.wantReason || got.ObservedGeneration != monitor.Generation {
				t.Fatalf("condition = %+v, want %s %s at generation %d", got, tc.wantStatus, tc.wantReason, monitor.Generation)
			}
			if strings.Contains(got.Message, detail) {
				t.Fatalf("message = %q, want no lookup detail", got.Message)
			}
		})
	}
}
