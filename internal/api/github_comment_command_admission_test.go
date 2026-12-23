package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const commentTestLaterMonitor = "aaa-later-monitor"

var commentTestCreated = time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)

type writeCountingStore struct {
	store.RepositoryMonitorStore
	monitorEvents int
	otherWrites   int
}

func (s *writeCountingStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	s.monitorEvents++
	return s.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

func (s *writeCountingStore) CreateCommandEvent(ctx context.Context, command *store.CommandEvent) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.CreateCommandEvent(ctx, command)
}

func (s *writeCountingStore) UpdateCommandEvent(ctx context.Context, command *store.CommandEvent) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.UpdateCommandEvent(ctx, command)
}

func (s *writeCountingStore) CreateWorkAction(ctx context.Context, action *store.WorkAction) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.CreateWorkAction(ctx, action)
}

func (s *writeCountingStore) UpdateWorkAction(ctx context.Context, action *store.WorkAction) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.UpdateWorkAction(ctx, action)
}

func (s *writeCountingStore) CreateMonitorRun(ctx context.Context, run *store.MonitorRun) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.CreateMonitorRun(ctx, run)
}

func (s *writeCountingStore) UpdateMonitorRun(ctx context.Context, run *store.MonitorRun) error {
	s.otherWrites++
	return s.RepositoryMonitorStore.UpdateMonitorRun(ctx, run)
}

func (g *commentTestGitHub) calls() int32 {
	return g.permissionCalls.Load() + g.identityCalls.Load() + g.unexpectedCalled.Load()
}

func (e *commentTestEnv) laterCommands(t *testing.T) []store.CommandEvent {
	t.Helper()
	commands, _, err := e.store.ListCommandEvents(t.Context(), store.CommandEventFilter{Namespace: e.monitor.Namespace, MonitorName: commentTestLaterMonitor, Limit: 100})
	if err != nil {
		t.Fatalf("ListCommandEvents(%s) error = %v", commentTestLaterMonitor, err)
	}
	return commands
}

func (e *commentTestEnv) rejectionsFor(t *testing.T, monitorName string) []store.MonitorEvent {
	t.Helper()
	events, _, err := e.store.ListMonitorEvents(t.Context(), store.MonitorEventFilter{Namespace: e.monitor.Namespace, MonitorName: monitorName, EventType: store.RepositoryMonitorEventCommandRejected, Limit: 100})
	if err != nil {
		t.Fatalf("ListMonitorEvents(%s) error = %v", monitorName, err)
	}
	return events
}

func (e *commentTestEnv) addLaterMonitor(t *testing.T, configure func(*corev1alpha1.RepositoryMonitor)) {
	t.Helper()
	later := e.monitor.DeepCopy()
	later.ObjectMeta = metav1.ObjectMeta{
		Name: commentTestLaterMonitor, Namespace: e.monitor.Namespace, CreationTimestamp: metav1.NewTime(commentTestCreated.Add(time.Hour)),
	}
	if configure != nil {
		configure(later)
	}
	if err := e.client.Create(t.Context(), later); err != nil {
		t.Fatalf("create later monitor: %v", err)
	}
}

func createdFirst(monitor *corev1alpha1.RepositoryMonitor) {
	monitor.CreationTimestamp = metav1.NewTime(commentTestCreated)
}

func TestGitHubCommentCommand_RejectedAssociationCostsNoCallsAndOneRecord(t *testing.T) {
	for _, association := range []string{"NONE", "CONTRIBUTOR", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "MANNEQUIN", "none"} {
		t.Run(association, func(t *testing.T) {
			var writes *writeCountingStore
			env := newCommentTestEnvWithStore(t, nil, func(inner store.RepositoryMonitorStore) store.RepositoryMonitorStore {
				writes = &writeCountingStore{RepositoryMonitorStore: inner}
				return writes
			})
			payloads := []commentTestPayload{
				{commentID: 1, author: "passerby", body: "/orka plan untrusted words"},
				{commentID: 1, author: "passerby", body: "/orka plan untrusted words"},
				{commentID: 2, author: "passerby", body: "/orka implement untrusted words"},
				{commentID: 3, author: "Passerby", body: "/orka plan untrusted words", labels: []string{"changed"}},
			}
			for _, payload := range payloads {
				payload.association = association
				status, response := env.deliver(t, "delivery-prefilter", payload)
				requireIgnored(t, status, response, "author association")
			}
			if calls := env.github.calls(); calls != 0 {
				t.Fatalf("GitHub calls = %d, want none for a rejected association", calls)
			}
			if writes.monitorEvents != 1 || writes.otherWrites != 0 {
				t.Fatalf("event writes = %d other writes = %d, want one event for repeated comments", writes.monitorEvents, writes.otherWrites)
			}
			events := env.rejectionsFor(t, env.monitor.Name)
			if len(events) != 1 || events[0].ItemNumber != commentTestIssue || !strings.Contains(events[0].MetadataJSON, repositoryMonitorCommandReasonAssociation) ||
				!strings.Contains(events[0].MetadataJSON, repositoryMonitorCommentAssociationPolicy) || !strings.Contains(events[0].MetadataJSON, "passerby") {
				t.Fatalf("rejections = %#v, want one naming the author, reason and policy", events)
			}
			if strings.Contains(events[0].MetadataJSON+events[0].Summary, "untrusted words") {
				t.Fatalf("rejection = %#v, want no comment text", events[0])
			}

			status, response := env.deliver(t, "delivery-other-author", commentTestPayload{commentID: 4, author: "someone-else", association: association, body: "/orka plan"})
			requireIgnored(t, status, response, "author association")
			if writes.monitorEvents != 2 || writes.otherWrites != 0 || env.github.calls() != 0 {
				t.Fatalf("event writes = %d other writes = %d calls = %d, want one event per author", writes.monitorEvents, writes.otherWrites, env.github.calls())
			}
		})
	}
}

func TestGitHubCommentCommand_PassingAssociationStillNeedsThePermissionLookup(t *testing.T) {
	cases := []struct {
		name    string
		payload commentTestPayload
	}{
		{name: "owner", payload: commentTestPayload{association: "OWNER"}},
		{name: "member", payload: commentTestPayload{association: "MEMBER"}},
		{name: "collaborator", payload: commentTestPayload{association: "COLLABORATOR"}},
		{name: "unrecognized", payload: commentTestPayload{association: "SOMETHING_NEW"}},
		{name: "blank", payload: commentTestPayload{association: " "}},
		{name: "missing", payload: commentTestPayload{omitAssociation: true}},
	}
	for _, tc := range cases {
		for permission, want := range map[string]string{githubPermissionRead: githubCommandStatusRejected, githubPermissionMaintain: githubCommandStatusAccepted} {
			t.Run(tc.name+" with "+permission, func(t *testing.T) {
				env := newCommentTestEnv(t, nil)
				env.github.permission = permission
				payload := tc.payload
				payload.body = "/orka plan"
				env.deliver(t, "delivery-lookup", payload)
				if calls := env.github.permissionCalls.Load(); calls != 1 {
					t.Fatalf("permission calls = %d, want one", calls)
				}
				if commands := env.commands(t); len(commands) != 1 || commands[0].Status != want || commands[0].Permission != permission {
					t.Fatalf("commands = %#v, want one %s by the looked-up permission", commands, want)
				}
			})
		}
	}
}

func TestGitHubCommentCommand_RecordedCommandIsFinishedDespiteItsAssociation(t *testing.T) {
	env := newCommentTestEnv(t, nil)
	commentID := "811"
	dedupe := repositoryMonitorCommentCommandDedupeKey(env.monitor, githubWebhookRepository{FullName: "sozercan/vekil"}, commentID)
	now := time.Now()
	if err := env.store.CreateCommandEvent(t.Context(), &store.CommandEvent{
		ID: repositoryMonitorCommandID(dedupe), MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Repo: "sozercan/vekil",
		Kind: repositoryMonitorTargetKindIssue, Number: commentTestIssue, Source: githubCommandEventSourceComment, CommentID: commentID,
		Author: commentTestAuthor, AuthorAssociation: "NONE", Command: commandIntentPlan, Intent: commandIntentPlan, DedupeKey: dedupe, IdempotencyKey: dedupe,
		Status: githubCommandStatusRecording, CreatedAt: now, ProcessedAt: &now,
	}); err != nil {
		t.Fatalf("CreateCommandEvent() error = %v", err)
	}
	if status, response := env.deliver(t, "delivery-recorded", commentTestPayload{commentID: 811, association: "NONE", body: "/orka plan"}); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want the recorded command finished", status, response)
	}
	if commands := env.commands(t); len(commands) != 1 || commands[0].Status != githubCommandStatusAccepted {
		t.Fatalf("commands = %#v, want the recorded command accepted", commands)
	}
	if events := env.rejectionsFor(t, env.monitor.Name); len(events) != 0 {
		t.Fatalf("rejections = %#v, want none", events)
	}
}

func TestGitHubCommentCommand_OnlyTheOldestMatchingMonitorAnswers(t *testing.T) {
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		createdFirst(monitor)
		withResearcher(monitor)
	})
	env.addLaterMonitor(t, nil)

	first := commentTestPayload{commentID: 1001, body: "/orka ask what is this"}
	status, response := env.deliver(t, "delivery-first", first)
	if status != http.StatusCreated || response["matchedMonitors"] != float64(1) || response["asksQueued"] != float64(1) {
		t.Fatalf("status = %d response = %#v, want one ask from one monitor", status, response)
	}
	if env.github.permissionCalls.Load() != 1 || env.github.identityCalls.Load() != 1 {
		t.Fatalf("GitHub calls = %d, want one identity and one permission lookup", env.github.calls())
	}
	status, response = env.deliver(t, "delivery-again", first)
	if status != http.StatusAccepted || response["monitorRunsCached"] != float64(1) {
		t.Fatalf("redelivery status = %d response = %#v, want a duplicate", status, response)
	}
	if owned, later := env.commands(t), env.laterCommands(t); len(owned) != 1 || len(later) != 0 {
		t.Fatalf("oldest commands = %#v later commands = %#v, want only the oldest monitor to record the comment", owned, later)
	}

	var monitor corev1alpha1.RepositoryMonitor
	if err := env.client.Get(t.Context(), crclient.ObjectKeyFromObject(env.monitor), &monitor); err != nil {
		t.Fatalf("get monitor: %v", err)
	}
	suspend := true
	monitor.Spec.Suspend = &suspend
	if err := env.client.Update(t.Context(), &monitor); err != nil {
		t.Fatalf("suspend monitor: %v", err)
	}
	status, response = env.deliver(t, "delivery-after-suspend", first)
	requireIgnored(t, status, response, "already handled")
	if later := env.laterCommands(t); len(later) != 0 {
		t.Fatalf("later commands = %#v, want a redelivered comment to stay with the monitor that recorded it", later)
	}
	if status, response := env.deliver(t, "delivery-new-comment", commentTestPayload{commentID: 1002, body: "/orka ask what now"}); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want the remaining monitor to answer a new comment", status, response)
	}
	if later := env.laterCommands(t); len(later) != 1 || later[0].CommentID != "1002" {
		t.Fatalf("later commands = %#v, want the new comment only", later)
	}
}

func TestGitHubCommentCommand_RejectionByTheOldestMonitorIsFinal(t *testing.T) {
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		createdFirst(monitor)
		monitor.Spec.Triggers.GitHub.Comments.RequireActorPermission = githubPermissionAdmin
	})
	env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Triggers.GitHub.Comments.RequireActorPermission = githubPermissionWrite
	})
	for _, delivery := range []string{"delivery-rejected", "delivery-rejected-again"} {
		env.deliver(t, delivery, commentTestPayload{body: "/orka plan"})
		if commands := env.commands(t); len(commands) != 1 || commands[0].Status != githubCommandStatusRejected {
			t.Fatalf("commands = %#v, want one rejection", commands)
		}
		if later := env.laterCommands(t); len(later) != 0 {
			t.Fatalf("later commands = %#v, want no second decision", later)
		}
	}

	status, response := env.deliver(t, "delivery-association", commentTestPayload{commentID: 1003, author: "passerby", association: "NONE", body: "/orka plan"})
	requireIgnored(t, status, response, "author association")
	if later := env.rejectionsFor(t, commentTestLaterMonitor); len(later) != 0 {
		t.Fatalf("later rejections = %#v, want the prefilter recorded once", later)
	}
}

func TestGitHubCommentCommand_OutOfScopeMonitorDoesNotSuppressAnother(t *testing.T) {
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		createdFirst(monitor)
		withResearcher(monitor)
	})
	env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		enabled := true
		monitor.Spec.Targets.PullRequests.Enabled = &enabled
	})
	if status, response := env.deliver(t, "delivery-pr-ask", commentTestPayload{pullRequest: true, body: "/orka ask what changed"}); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want the pull request monitor to answer", status, response)
	}
	if first, later := env.commands(t), env.laterCommands(t); len(first) != 0 || len(later) != 1 {
		t.Fatalf("issue monitor commands = %#v pull request monitor commands = %#v, want only the latter", first, later)
	}
}

func TestGitHubCommentCommand_RepairedMonitorDoesNotAnswerAfterFailover(t *testing.T) {
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		createdFirst(monitor)
		monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: "late-forge-secret"}
	})
	env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: githubWebhookTestGitSecret}
	})
	payload := commentTestPayload{body: "/orka plan"}
	if status, _ := env.deliver(t, "delivery-failover", payload); status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want the unverified monitor reported", status)
	}
	if later := env.laterCommands(t); len(later) != 1 || later[0].Status != githubCommandStatusAccepted {
		t.Fatalf("later commands = %#v, want the healthy monitor's command accepted", later)
	}
	secret := githubWebhookGitSecret()
	secret.Name = "late-forge-secret"
	if err := env.client.Create(t.Context(), secret); err != nil {
		t.Fatalf("create forge secret: %v", err)
	}
	status, response := env.deliver(t, "delivery-repaired", payload)
	if status != http.StatusAccepted || response["monitorRunsCached"] != float64(1) {
		t.Fatalf("status = %d response = %#v, want a duplicate", status, response)
	}
	if commands := env.commands(t); len(commands) != 0 {
		t.Fatalf("commands = %#v, want no second answer from the repaired monitor", commands)
	}
}

func TestCompareRepositoryMonitorCommentPrecedence(t *testing.T) {
	monitor := func(namespace, name string, age time.Duration) *corev1alpha1.RepositoryMonitor {
		return &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, CreationTimestamp: metav1.NewTime(commentTestCreated.Add(-age))}}
	}
	cases := []struct {
		name          string
		first, second *corev1alpha1.RepositoryMonitor
	}{
		{name: "older wins", first: monitor("z", "z", time.Hour), second: monitor("a", "a", 0)},
		{name: "namespace breaks a tie", first: monitor("a", "z", 0), second: monitor("b", "a", 0)},
		{name: "name breaks a namespace tie", first: monitor("a", "a", 0), second: monitor("a", "b", 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if compareRepositoryMonitorCommentPrecedence(tc.first, tc.second) >= 0 || compareRepositoryMonitorCommentPrecedence(tc.second, tc.first) <= 0 {
				t.Fatal("want the first monitor to take precedence in either order")
			}
		})
	}
}
