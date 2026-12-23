package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const recoveredAskReplacementPolicy = "replacement-reply-policy"

type askFailingCommandStore struct {
	store.RepositoryMonitorStore
}

func (askFailingCommandStore) UpdateCommandEvent(context.Context, *store.CommandEvent) error {
	return errors.New("injected command write failure")
}

func (e *gatedAskTestEnv) strand(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	e.reconciler.Store = &askFailingRunningStore{RepositoryMonitorStore: e.store, fail: true}
	task := e.start(t)
	e.restart()
	if action := e.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusQueued || action.TaskName != "" {
		t.Fatalf("action status = %q task = %q, want a queued ask with an unrecorded Task", action.Status, action.TaskName)
	}
	return task
}

func (e *gatedAskTestEnv) restart() {
	previous := e.reconciler
	e.reconciler = &RepositoryMonitorReconciler{
		Client: previous.Client, Scheme: previous.Scheme, Store: e.store, ResultStore: e.store,
		GitHubAPIBaseURL: previous.GitHubAPIBaseURL, HTTPClient: previous.HTTPClient,
	}
}

func (e *gatedAskTestEnv) createPolicy(t *testing.T, name string) {
	t.Helper()
	if err := e.reconciler.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.monitor.Namespace},
		Data:       map[string][]byte{replypolicy.DeniedTermsKey: []byte("an unrelated term")},
	}); err != nil {
		t.Fatalf("create policy Secret: %v", err)
	}
}

func (e *gatedAskTestEnv) usePolicy(name string) {
	e.monitor.Spec.Policy.AskReplyPolicySecretRef = &corev1.LocalObjectReference{Name: name}
}

func (e *gatedAskTestEnv) requireRecoveryRefused(t *testing.T) {
	t.Helper()
	e.requireNothingSent(t)
	if tasks := e.tasks(t); len(tasks) != 0 {
		t.Fatalf("tasks = %d, want the refused Task deleted and not replaced", len(tasks))
	}
	action, command := e.action(t, gatedAskID), e.command(t, gatedAskID)
	if action.Status != repositoryMonitorWorkActionStatusBlocked || action.CompletedAt == nil {
		t.Fatalf("action status = %q completed = %v, want a completed block", action.Status, action.CompletedAt)
	}
	if command.Status != repositoryMonitorCommandProcessed {
		t.Fatalf("command status = %q, want processed", command.Status)
	}
	if action.BlockedReason != "" || action.Error != "" || command.Error != "" {
		t.Fatalf("visible reasons = %q, %q, %q, want none for a policy refusal", action.BlockedReason, action.Error, command.Error)
	}
}

func TestRepositoryMonitorGatedAskRecoveryRefusesAReplacedPolicyReference(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *gatedAskTestEnv){
		"removed": func(_ *testing.T, env *gatedAskTestEnv) { env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil },
		"switched": func(t *testing.T, env *gatedAskTestEnv) {
			env.createPolicy(t, recoveredAskReplacementPolicy)
			env.usePolicy(recoveredAskReplacementPolicy)
		},
		"left without a name": func(_ *testing.T, env *gatedAskTestEnv) { env.usePolicy("") },
	} {
		for state, phase := range map[string]corev1alpha1.TaskPhase{"unfinished": "", "finished": corev1alpha1.TaskPhaseSucceeded} {
			t.Run(name+" with an "+state+" Task", func(t *testing.T) {
				env := newGatedAskTestEnv(t)
				task := env.strand(t)
				if phase != "" {
					env.finishTask(t, task.Name, phase, gatedAskSafeAnswer)
				}
				change(t, env)
				if env.reconcile(t) {
					t.Fatal("a refused recovery must settle the ask")
				}
				env.requireRecoveryRefused(t)

				env.usePolicy(gatedAskPolicySecret)
				for range 2 {
					env.restart()
					if env.reconcile(t) {
						t.Fatal("a refused ask must stay settled once its policy reference returns")
					}
					env.requireRecoveryRefused(t)
				}
			})
		}
	}
}

func TestRepositoryMonitorGatedAskRecoveryRefusalSurvivesACrash(t *testing.T) {
	refusals := map[string]struct {
		change func(*testing.T, *gatedAskTestEnv)
		undo   func(*testing.T, *gatedAskTestEnv)
	}{
		"policy reference switched": {
			change: func(t *testing.T, env *gatedAskTestEnv) {
				env.createPolicy(t, recoveredAskReplacementPolicy)
				env.usePolicy(recoveredAskReplacementPolicy)
			},
			undo: func(_ *testing.T, env *gatedAskTestEnv) { env.usePolicy(gatedAskPolicySecret) },
		},
		"policy Secret deleted": {
			change: func(t *testing.T, env *gatedAskTestEnv) { env.deletePolicy(t) },
			undo:   func(t *testing.T, env *gatedAskTestEnv) { env.createPolicy(t, gatedAskPolicySecret) },
		},
	}
	for refusal, tc := range refusals {
		t.Run(refusal+" before the block is stored", func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.strand(t)
			tc.change(t, env)
			env.reconciler.Store = askFailingBlockedStore{RepositoryMonitorStore: env.store}
			if !env.reconcile(t) {
				t.Fatal("an ask whose block was not stored must stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 1 {
				t.Fatalf("tasks = %d, want the Task kept until the block is stored", len(tasks))
			}
			env.restart()
			env.reconcile(t)
			env.requireRecoveryRefused(t)
		})
		t.Run(refusal+" before the Task is deleted", func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.strand(t)
			tc.change(t, env)
			underlying := env.reconciler.Client
			env.reconciler.Client = interceptor.NewClient(underlying.(client.WithWatch), interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return errors.New("injected delete failure")
				},
			})
			if !env.reconcile(t) {
				t.Fatal("an ask whose Task was not deleted must stay pending")
			}
			if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusBlocked {
				t.Fatalf("action status = %q, want the block stored before the delete", action.Status)
			}
			if command := env.command(t, gatedAskID); command.Status != repositoryMonitorCommandAccepted {
				t.Fatalf("command status = %q, want it accepted until the Task is deleted", command.Status)
			}
			env.reconciler.Client = underlying
			env.restart()
			tc.undo(t, env)
			env.reconcile(t)
			env.requireRecoveryRefused(t)
		})
		t.Run(refusal+" before the command is settled", func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.strand(t)
			tc.change(t, env)
			env.reconciler.Store = askFailingCommandStore{RepositoryMonitorStore: env.store}
			if !env.reconcile(t) {
				t.Fatal("an ask whose command was not settled must stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want the refused Task deleted", len(tasks))
			}
			env.restart()
			tc.undo(t, env)
			env.reconcile(t)
			env.requireRecoveryRefused(t)
		})
	}
}

func TestRepositoryMonitorGatedAskRecoveryAdoptsATaskWithItsPolicyReference(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.strand(t)
	if !env.reconcile(t) {
		t.Fatal("an adopted ask must stay pending")
	}
	if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusRunning || action.TaskName != task.Name {
		t.Fatalf("action status = %q task = %q, want running on the recovered Task", action.Status, action.TaskName)
	}
	if tasks := env.tasks(t); len(tasks) != 1 {
		t.Fatalf("tasks = %d, want the recovered Task only", len(tasks))
	}
}

func TestRepositoryMonitorGatedAskSettlingKeepsAnAdoptedTask(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), "Part of Project Nightfall.")
	env.reconciler.Store = askFailingCommandStore{RepositoryMonitorStore: env.store}
	if !env.reconcile(t) {
		t.Fatal("an ask whose command was not settled must stay pending")
	}
	env.restart()
	env.requireWithheld(t)
	if tasks := env.tasks(t); len(tasks) != 1 {
		t.Fatalf("tasks = %d, want the adopted Task kept after its reply was withheld", len(tasks))
	}
}

func TestRepositoryMonitorGatedAskRecoveryUsesLiveTask(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.strand(t)
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	underlying := env.reconciler.Client
	env.reconciler.APIReader = underlying
	env.reconciler.Client = interceptor.NewClient(underlying.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1alpha1.Task); ok {
				return errors.New("cached task reader unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if env.reconcile(t) {
		t.Fatal("expected a final refusal using the live Task")
	}
	env.requireRecoveryRefused(t)
}

func TestRepositoryMonitorAskRecoveryKeepsACancelledTask(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.strand(t)
	task.Annotations[labels.AnnotationCancelRequested] = "cancelled by a maintainer"
	if err := env.reconciler.Update(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	env.finishTask(t, task.Name, corev1alpha1.TaskPhaseCancelled, "")
	env.reconcile(t)
	env.reconcile(t)
	if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusFailed || action.TaskName != task.Name {
		t.Fatalf("status = %q task = %q, want failed on the original Task", action.Status, action.TaskName)
	}
	if tasks := env.tasks(t); len(tasks) != 1 || tasks[0].Status.Phase != corev1alpha1.TaskPhaseCancelled {
		t.Fatal("a cancelled Task must not be replaced")
	}
	env.requireNothingSent(t)
}

func TestRepositoryMonitorGatedAskKeepsADenialOfAnUnpinnedTask(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	env.usePolicy(gatedAskPolicySecret)
	env.interceptDecision(func(context.Context, *store.GitHubMutationRecord) error { return errors.New("injected record failure") })
	if !env.reconcile(t) {
		t.Fatal("an unrecorded denial must stay pending")
	}
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.restart()
	env.requireWithheld(t)
}
