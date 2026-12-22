package controller

import (
	"errors"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	RepositoryMonitorCommentRequestersConditionType = "CommentRequestersReady"

	repositoryMonitorRequestersReasonLookupFailed  = "RequesterLookupFailed"
	repositoryMonitorRequestersReasonNotAllChecked = "SourcesNotAllChecked"
)

func ApplyRepositoryMonitorCommentRequestersCondition(monitor *corev1alpha1.RepositoryMonitor, kind string, admitted bool, checkErr error) {
	requesters := monitor.Spec.Triggers.GitHub.Comments.Requesters
	if requesters == nil {
		meta.RemoveStatusCondition(&monitor.Status.Conditions, RepositoryMonitorCommentRequestersConditionType)
		return
	}
	condition := repositoryMonitorCommentRequestersCondition(requesters, kind, admitted, checkErr)
	condition.ObservedGeneration = monitor.Generation
	existing := meta.FindStatusCondition(monitor.Status.Conditions, RepositoryMonitorCommentRequestersConditionType)
	if existing != nil && existing.ObservedGeneration == monitor.Generation && condition.Status == metav1.ConditionUnknown {
		keepReady := existing.Status == metav1.ConditionTrue && condition.Reason == repositoryMonitorRequestersReasonNotAllChecked
		keepProblem := existing.Status == metav1.ConditionFalse && !admitted
		if keepReady || keepProblem {
			return
		}
	}
	meta.SetStatusCondition(&monitor.Status.Conditions, condition)
}

func repositoryMonitorCommentRequestersCondition(requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec, kind string, admitted bool, checkErr error) metav1.Condition {
	condition := metav1.Condition{Type: RepositoryMonitorCommentRequestersConditionType}
	if checkErr != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = repositoryMonitorCommentRequestersProblemReason(checkErr)
		switch condition.Reason {
		case repositoryMonitorRequestersReasonCodeOwners:
			condition.Message = "No readable CODEOWNERS file was found for the comment target"
		case repositoryMonitorRequestersReasonTeam:
			condition.Message = "A requester team is not visible to the monitor credential"
		case repositoryMonitorRequestersReasonPermission:
			condition.Message = "GitHub refused a requester lookup made with the monitor credential"
		default:
			condition.Status = metav1.ConditionUnknown
			condition.Reason = repositoryMonitorRequestersReasonLookupFailed
			condition.Message = "The latest comment requester check did not complete"
		}
		return condition
	}
	if !repositoryMonitorCommentRequestersAllChecked(requesters, kind, admitted) {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = repositoryMonitorRequestersReasonNotAllChecked
		condition.Message = "The latest comment requester check finished without confirming every configured source"
		return condition
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = repositoryMonitorRequestersReasonReady
	condition.Message = "Comment requesters were checked against GitHub"
	return condition
}

func repositoryMonitorCommentRequestersProblemReason(err error) string {
	if problem, ok := errors.AsType[*repositoryMonitorRequestersError](err); ok {
		return problem.reason
	}
	if problem := repositoryMonitorRequestersProblem(err, "check the comment requester"); problem != nil {
		return problem.reason
	}
	return repositoryMonitorRequestersReasonLookupFailed
}

func repositoryMonitorCommentRequestersAllChecked(requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec, kind string, admitted bool) bool {
	codeOwners := strings.TrimSpace(requesters.CodeOwners) == repositoryMonitorCodeOwnersRepository
	if !admitted {
		return !codeOwners || kind != repositoryMonitorPullRequestKind
	}
	if codeOwners {
		return len(requesters.Teams) == 0
	}
	return len(requesters.Teams) == 1
}
