package controller

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const askTestAuthorPermissionPath = "/repos/orka-agents/orka/collaborators/maintainer/permission"

type askTestRevocation struct {
	access    askTestAuthorAccess
	configure func(*corev1alpha1.RepositoryMonitor)
}

func (r askTestRevocation) apply(env *askTestEnv) {
	env.github.setAuthorAccess(r.access)
	if r.configure != nil {
		r.configure(env.monitor)
	}
}

func askTestRevocations() map[string]askTestRevocation {
	return map[string]askTestRevocation{
		"no longer a collaborator":      {access: askTestAuthorAccess{code: http.StatusNotFound}},
		"no permission":                 {access: askTestAuthorAccess{permission: "none"}},
		"read":                          {access: askTestAuthorAccess{permission: "read", role: "read"}},
		"triage role":                   {access: askTestAuthorAccess{permission: "read", role: "triage"}},
		"write below the default":       {access: askTestAuthorAccess{permission: "write", role: "write"}},
		"custom role with a write base": {access: askTestAuthorAccess{permission: "write", role: "release-captain"}},
		"minimum raised after the ask": {configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Triggers.GitHub.Comments.RequireActorPermission = "admin"
		}},
		"policy tightened after the ask": {configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Policy.AllowedRepositoryPermissions = []string{"admin"}
		}},
	}
}

func requireAskRefusedForAuthor(t *testing.T, env *askTestEnv, id string) {
	t.Helper()
	action := env.action(t, id)
	if action.Status != repositoryMonitorWorkActionStatusBlocked ||
		action.BlockedReason != "comment author is no longer authorized for comment commands" {
		t.Fatalf("action = %#v, want a generic refusal", action)
	}
	command := env.command(t, id)
	if command.Status != repositoryMonitorCommandProcessed || command.Error != action.BlockedReason {
		t.Fatalf("command = %#v, want processed with the refusal", command)
	}
	if command.Author != "maintainer" || command.Source != repositoryMonitorCommandSourceComment {
		t.Fatalf("command = %#v, want its author and source kept", command)
	}
	if replies := env.github.replyBodies(); len(replies) != 0 {
		t.Fatalf("replies = %#v, want none for a refused author", replies)
	}
	requireNoAskReplyMutation(t, env, id)
}

func requireNoAskReplyMutation(t *testing.T, env *askTestEnv, id string) {
	t.Helper()
	mutationID := repositoryMonitorAskReplyMutationID(&store.CommandEvent{ID: id})
	if mutation, err := env.store.GetGitHubMutationRecord(context.Background(), env.monitor.Namespace, mutationID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("mutation = %#v err = %v, want no reply mutation recorded", mutation, err)
	}
}

func TestRepositoryMonitorAskRechecksTheAuthorBeforeStarting(t *testing.T) {
	for name, revocation := range askTestRevocations() {
		t.Run(name, func(t *testing.T) {
			env := newAskTestEnv(t)
			env.addAsk(t, "cmd-ask-revoked", repositoryMonitorIssueKind, 77, "summarize")
			revocation.apply(env)
			if env.reconcile(t) {
				t.Fatal("a refused ask must not stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none for a refused author", len(tasks))
			}
			requireAskRefusedForAuthor(t, env, "cmd-ask-revoked")

			env.github.setAuthorAccess(askTestAuthorAccess{permission: "admin", role: "admin"})
			env.reconcile(t)
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want a refused ask to stay settled once access returns", len(tasks))
			}
		})
	}
}

func TestRepositoryMonitorAskRechecksTheAuthorBeforeReplying(t *testing.T) {
	for name, revocation := range askTestRevocations() {
		t.Run(name, func(t *testing.T) {
			env := newAskTestEnv(t)
			startAskAndFinishTask(t, env, "cmd-ask-revoked", nil)
			revocation.apply(env)
			if env.reconcile(t) {
				t.Fatal("a refused ask must not stay pending")
			}
			requireAskRefusedForAuthor(t, env, "cmd-ask-revoked")

			env.github.setAuthorAccess(askTestAuthorAccess{permission: "admin", role: "admin"})
			env.reconcile(t)
			if replies := env.github.replyBodies(); len(replies) != 0 {
				t.Fatalf("replies = %#v, want a refused ask to stay settled once access returns", replies)
			}
		})
	}
}

func TestRepositoryMonitorAskAllowedAuthorIsCheckedAtStartAndReply(t *testing.T) {
	for name, tc := range map[string]struct {
		access  askTestAuthorAccess
		minimum string
		policy  []string
	}{
		"maintain by default":              {access: askTestAuthorAccess{permission: "write", role: "maintain"}},
		"admin by default":                 {access: askTestAuthorAccess{permission: "admin", role: "admin"}},
		"write when the minimum is write":  {access: askTestAuthorAccess{permission: "write", role: "write"}, minimum: "write"},
		"custom role with an allowed base": {access: askTestAuthorAccess{permission: "write", role: "release-captain"}, minimum: "write"},
		"admin when the minimum is admin":  {access: askTestAuthorAccess{permission: "admin", role: "admin"}, minimum: "admin"},
		"listed by the policy":             {access: askTestAuthorAccess{permission: "write", role: "maintain"}, policy: []string{"maintain"}},
	} {
		t.Run(name, func(t *testing.T) {
			env := newAskTestEnv(t)
			env.monitor.Spec.Triggers.GitHub.Comments.RequireActorPermission = tc.minimum
			env.monitor.Spec.Policy.AllowedRepositoryPermissions = tc.policy
			env.github.setAuthorAccess(tc.access)
			startAskAndFinishTask(t, env, "cmd-ask-allowed", nil)
			if checks := env.github.permissionCheckPaths(); !slices.Equal(checks, []string{askTestAuthorPermissionPath}) {
				t.Fatalf("permission checks before the Task = %q, want one for the comment author", checks)
			}
			env.reconcile(t)
			env.reconcile(t)
			if checks := env.github.permissionCheckPaths(); !slices.Equal(checks, []string{askTestAuthorPermissionPath, askTestAuthorPermissionPath}) {
				t.Fatalf("permission checks = %q, want one more before the reply", checks)
			}
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want exactly one", len(replies))
			}
			if action := env.action(t, "cmd-ask-allowed"); action.Status != repositoryMonitorWorkActionStatusSucceeded {
				t.Fatalf("action = %#v, want succeeded", action)
			}
		})
	}
}

func TestRepositoryMonitorAskRetriesWhenTheAuthorLookupFails(t *testing.T) {
	for name, code := range map[string]int{
		"server error": http.StatusInternalServerError,
		"rate limited": http.StatusTooManyRequests,
		"forbidden":    http.StatusForbidden,
	} {
		t.Run(name+" at start", func(t *testing.T) {
			env := newAskTestEnv(t)
			env.addAsk(t, "cmd-ask-unverified", repositoryMonitorIssueKind, 77, "summarize")
			env.github.setAuthorAccess(askTestAuthorAccess{code: code})
			if !env.reconcile(t) {
				t.Fatal("an ask whose author could not be verified must stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none while the author is unverified", len(tasks))
			}
			if action := env.action(t, "cmd-ask-unverified"); action.Status != repositoryMonitorWorkActionStatusQueued {
				t.Fatalf("action = %#v, want still queued", action)
			}
			env.github.setAuthorAccess(askTestAuthorAccess{})
			env.reconcile(t)
			if tasks := env.tasks(t); len(tasks) != 1 {
				t.Fatalf("tasks = %d, want the ask started once the author is verified", len(tasks))
			}
		})
		t.Run(name+" at reply", func(t *testing.T) {
			env := newAskTestEnv(t)
			startAskAndFinishTask(t, env, "cmd-ask-unverified", nil)
			env.github.setAuthorAccess(askTestAuthorAccess{code: code})
			if !env.reconcile(t) {
				t.Fatal("an answer whose author could not be verified must stay pending")
			}
			if replies := env.github.replyBodies(); len(replies) != 0 {
				t.Fatalf("replies = %#v, want none while the author is unverified", replies)
			}
			requireNoAskReplyMutation(t, env, "cmd-ask-unverified")
			if action := env.action(t, "cmd-ask-unverified"); action.Status != repositoryMonitorWorkActionStatusRunning {
				t.Fatalf("action = %#v, want still running", action)
			}
			env.github.setAuthorAccess(askTestAuthorAccess{})
			env.reconcile(t)
			env.reconcile(t)
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want the held answer posted once", len(replies))
			}
			if tasks := env.tasks(t); len(tasks) != 1 {
				t.Fatalf("tasks = %d, want the finished Task reused", len(tasks))
			}
		})
	}
}

func TestRepositoryMonitorAskRecoveredTaskOfARevokedAuthorIsNotAnswered(t *testing.T) {
	env := newAskTestEnv(t)
	failing := &askFailingRunningStore{RepositoryMonitorStore: env.store, fail: true}
	env.reconciler.Store = failing
	env.addAsk(t, "cmd-ask-recovered", repositoryMonitorIssueKind, 77, "summarize")
	env.reconcile(t)
	tasks := env.tasks(t)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want one unrecorded ask Task", len(tasks))
	}
	failing.fail = false
	env.github.setAuthorAccess(askTestAuthorAccess{code: http.StatusNotFound})
	env.reconcile(t)
	if action := env.action(t, "cmd-ask-recovered"); action.Status != repositoryMonitorWorkActionStatusRunning || action.TaskName != tasks[0].Name {
		t.Fatalf("action = %#v, want the existing Task adopted", action)
	}
	env.finishTask(t, tasks[0].Name, corev1alpha1.TaskPhaseSucceeded, `{"answer":"an answer"}`)
	env.reconcile(t)
	if got := len(env.tasks(t)); got != 1 {
		t.Fatalf("tasks = %d, want no second Task", got)
	}
	requireAskRefusedForAuthor(t, env, "cmd-ask-recovered")
}

func TestRepositoryMonitorAskDoesNotReplaceATaskForARevokedAuthor(t *testing.T) {
	env := newAskTestEnv(t)
	failing := &askFailingRunningStore{RepositoryMonitorStore: env.store, fail: true}
	env.reconciler.Store = failing
	env.addAsk(t, "cmd-ask-replaced", repositoryMonitorIssueKind, 77, "summarize")
	env.reconcile(t)
	tasks := env.tasks(t)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want one unrecorded ask Task", len(tasks))
	}
	failing.fail = false
	writable := tasks[0].DeepCopy()
	writable.Spec.Workspace.PushBranch = "orka/ask"
	if err := env.reconciler.Update(context.Background(), writable); err != nil {
		t.Fatalf("update task: %v", err)
	}
	env.reconcile(t)
	if got := len(env.tasks(t)); got != 0 {
		t.Fatalf("tasks = %d, want the writable Task deleted", got)
	}
	env.github.setAuthorAccess(askTestAuthorAccess{permission: "read", role: "read"})
	env.reconcile(t)
	if got := len(env.tasks(t)); got != 0 {
		t.Fatalf("tasks = %d, want no replacement for a revoked author", got)
	}
	requireAskRefusedForAuthor(t, env, "cmd-ask-replaced")
}

func TestRepositoryMonitorAskReplayOfAPostedReplySurvivesRevocation(t *testing.T) {
	env := newAskTestEnv(t)
	startAskAndFinishTask(t, env, "cmd-ask-posted", nil)
	if err := env.store.CreateGitHubMutationRecord(context.Background(), &store.GitHubMutationRecord{
		ID: repositoryMonitorAskReplyMutationID(&store.CommandEvent{ID: "cmd-ask-posted"}), MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name,
		CommandEventID: "cmd-ask-posted", Operation: repositoryMonitorAskReplyOperation, Status: repositoryMonitorRunPhaseSucceeded, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateGitHubMutationRecord() error = %v", err)
	}
	env.github.setAuthorAccess(askTestAuthorAccess{code: http.StatusNotFound})
	if env.reconcile(t) {
		t.Fatal("an ask whose reply was already posted must settle")
	}
	if replies := env.github.replyBodies(); len(replies) != 0 {
		t.Fatalf("replies = %#v, want the recorded reply not posted again", replies)
	}
	if action := env.action(t, "cmd-ask-posted"); action.Status != repositoryMonitorWorkActionStatusSucceeded {
		t.Fatalf("action = %#v, want succeeded from the recorded reply", action)
	}
}

func TestRepositoryMonitorAskWithoutACommentAuthorIsBlocked(t *testing.T) {
	for name, change := range map[string]func(*store.CommandEvent){
		"other source": func(command *store.CommandEvent) { command.Source = "api" },
		"no source":    func(command *store.CommandEvent) { command.Source = "" },
		"no author":    func(command *store.CommandEvent) { command.Author = " " },
	} {
		t.Run(name, func(t *testing.T) {
			env := newAskTestEnv(t)
			command := &store.CommandEvent{ID: "cmd-ask-unattributed", Source: repositoryMonitorCommandSourceComment, Author: "maintainer"}
			change(command)
			err := env.reconciler.authorizeRepositoryMonitorAskAuthor(context.Background(), env.monitor, command, "orka-agents", "orka", "test-token")
			if _, ok := errors.AsType[*errRepositoryMonitorAskTarget](err); !ok {
				t.Fatalf("authorizeRepositoryMonitorAskAuthor() error = %v, want a refusal", err)
			}
			if checks := env.github.permissionCheckPaths(); len(checks) != 0 {
				t.Fatalf("permission checks = %q, want none without a comment author", checks)
			}
		})
	}
}

type competingAskStore struct{ store.RepositoryMonitorStore }

func (s competingAskStore) CreateGitHubMutationRecord(ctx context.Context, record *store.GitHubMutationRecord) error {
	already := *record
	already.Status = repositoryMonitorRunPhaseSucceeded
	if err := s.RepositoryMonitorStore.CreateGitHubMutationRecord(ctx, &already); err != nil {
		return err
	}
	return s.RepositoryMonitorStore.CreateGitHubMutationRecord(ctx, record)
}

func TestRepositoryMonitorAskConcurrentSuccessDoesNotRepost(t *testing.T) {
	env := newAskTestEnv(t)
	const id = "cmd-ask-competing"
	startAskAndFinishTask(t, env, id, nil)
	env.reconciler.Store = competingAskStore{env.reconciler.Store}
	env.reconcile(t)
	if len(env.github.replyBodies()) != 0 || env.action(t, id).Status != repositoryMonitorWorkActionStatusSucceeded {
		t.Fatal("expected the existing reply to settle the ask without posting again")
	}
}

func TestRepositoryMonitorAskDisabledBeforeReply(t *testing.T) {
	env := newAskTestEnv(t)
	const id = "cmd-ask-disabled"
	startAskAndFinishTask(t, env, id, nil)
	env.monitor.Spec.Triggers.GitHub.Comments.Enabled = false
	env.reconcile(t)
	if len(env.github.replyBodies()) != 0 || env.action(t, id).Status != repositoryMonitorWorkActionStatusBlocked {
		t.Fatal("expected disabled comments to block the pending reply")
	}
	requireNoAskReplyMutation(t, env, id)
}
