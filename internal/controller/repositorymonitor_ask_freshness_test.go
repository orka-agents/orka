package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const freshnessReplacementPolicy = "live-replacement-policy"

func (e *gatedAskTestEnv) updateLiveMonitor(t *testing.T, change func(*corev1alpha1.RepositoryMonitor)) {
	t.Helper()
	var live corev1alpha1.RepositoryMonitor
	if err := e.reconciler.Get(t.Context(), client.ObjectKeyFromObject(e.monitor), &live); err != nil {
		t.Fatalf("get live monitor: %v", err)
	}
	change(&live)
	if err := e.reconciler.Update(t.Context(), &live); err != nil {
		t.Fatalf("update live monitor: %v", err)
	}
}

func (e *gatedAskTestEnv) afterApproval(t *testing.T, change func()) *string {
	t.Helper()
	approval := new(string)
	e.interceptDecision(func(ctx context.Context, record *store.GitHubMutationRecord) error {
		if record.Status != repositoryMonitorAutomergeStateStarted {
			t.Errorf("mutation status = %q, want an approved reply before the configuration changes", record.Status)
		}
		if err := e.store.CreateGitHubMutationRecord(ctx, record); err != nil {
			return err
		}
		*approval = record.ProvenanceJSON
		change()
		return nil
	})
	return approval
}

func (e *gatedAskTestEnv) requireStaleApprovalWithheld(t *testing.T, approval string) {
	t.Helper()
	e.requireNoReplies(t)
	mutation, provenance := e.decision(t)
	if mutation.Status != repositoryMonitorAutomergeStateBlocked || mutation.Error != "" {
		t.Fatalf("mutation status = %q error = %q, want blocked without a reason", mutation.Status, mutation.Error)
	}
	if approval == "" || mutation.ProvenanceJSON != approval || provenance.Result != repositoryMonitorAskReplyResultAllowed {
		t.Fatalf("provenance result = %q, want the stored approval unchanged", provenance.Result)
	}
	action, command := e.action(t, gatedAskID), e.command(t, gatedAskID)
	if action.Status != repositoryMonitorWorkActionStatusBlocked || action.CompletedAt == nil || action.BlockedReason != "" || action.Error != "" {
		t.Fatalf("action status = %q reason = %q error = %q, want a completed block without a reason", action.Status, action.BlockedReason, action.Error)
	}
	if command.Status != repositoryMonitorCommandProcessed || command.Error != "" {
		t.Fatalf("command status = %q error = %q, want processed without a reason", command.Status, command.Error)
	}
	if events := e.withheldEvents(t); len(events) != 1 {
		t.Fatalf("withheld events = %d, want one", len(events))
	}
}

func TestRepositoryMonitorGatedAskWithholdsAnApprovalWhoseConfigurationChanged(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *gatedAskTestEnv){
		"policy reference switched": func(t *testing.T, env *gatedAskTestEnv) {
			env.createPolicy(t, freshnessReplacementPolicy)
			env.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) {
				live.Spec.Policy.AskReplyPolicySecretRef = &corev1.LocalObjectReference{Name: freshnessReplacementPolicy}
			})
		},
		"policy reference removed": func(t *testing.T, env *gatedAskTestEnv) {
			env.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) {
				live.Spec.Policy.AskReplyPolicySecretRef = nil
			})
		},
		"policy rotated": func(t *testing.T, env *gatedAskTestEnv) { env.allowEveryAnswer(t) },
		"policy deleted": func(t *testing.T, env *gatedAskTestEnv) { env.deletePolicy(t) },
		"monitor suspended": func(t *testing.T, env *gatedAskTestEnv) {
			env.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) { live.Spec.Suspend = new(true) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), gatedAskPlainAnswer)
			approval := env.afterApproval(t, func() { change(t, env) })
			for range 2 {
				if env.reconcile(t) {
					t.Fatal("a stale approval must finish the ask and free its slot")
				}
				env.requireStaleApprovalWithheld(t, *approval)
				env.restart()
			}
		})
	}
}

func TestRepositoryMonitorGatedAskPostsAnApprovalWhoseConfigurationIsUnchanged(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	approval := env.afterApproval(t, func() {})
	for range 2 {
		if env.reconcile(t) {
			t.Fatal("an answered ask must not stay pending")
		}
		if replies := env.github.replyBodies(); len(replies) != 1 {
			t.Fatalf("replies = %d, want one", len(replies))
		}
		mutation, _ := env.decision(t)
		if mutation.Status != repositoryMonitorRunPhaseSucceeded || *approval == "" || mutation.ProvenanceJSON != *approval {
			t.Fatalf("mutation status = %q, want succeeded with the approval kept", mutation.Status)
		}
		if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusSucceeded {
			t.Fatalf("action status = %q, want succeeded", action.Status)
		}
		if events := env.withheldEvents(t); len(events) != 0 {
			t.Fatalf("withheld events = %d, want none", len(events))
		}
		env.restart()
	}
}

func TestRepositoryMonitorAskWithholdsWhenPolicyAddedBeforeSend(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	env.afterApproval(t, func() {
		env.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) {
			live.Spec.Policy.AskReplyPolicySecretRef = &corev1.LocalObjectReference{Name: gatedAskPolicySecret}
		})
	})
	for range 2 {
		if env.reconcile(t) {
			t.Fatal("expected a withheld reply to settle")
		}
		env.requireNoReplies(t)
		if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != "" {
			t.Fatal("expected a reason-free block after the policy was added")
		}
		env.restart()
	}
}
