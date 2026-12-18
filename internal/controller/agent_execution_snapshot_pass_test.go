/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestValidatedAgentExecutionSnapshotPassHandsOnOnce(t *testing.T) {
	binding := &corev1alpha1.AgentExecutionBinding{
		Task:          corev1alpha1.AgentExecutionBindingTaskRef{UID: "task-uid"},
		BindingDigest: "binding-digest",
		Snapshot:      corev1alpha1.AgentExecutionSnapshotRef{Digest: "snapshot-digest"},
	}
	verified := &verifiedAgentExecution{binding: binding, snapshot: &store.AgentExecutionSnapshot{}}
	key := validatedAgentExecutionSnapshotKeyFor(binding)

	handOnValidatedAgentExecutionSnapshot(context.Background(), verified)
	if takeValidatedAgentExecutionSnapshot(context.Background(), key) != nil {
		t.Fatal("a validated snapshot was reused outside a reconcile pass")
	}

	pass := withValidatedAgentExecutionSnapshotPass(context.Background())
	handOnValidatedAgentExecutionSnapshot(pass, verified)
	if takeValidatedAgentExecutionSnapshot(pass, key) == nil {
		t.Fatal("the validated snapshot was not handed on within the pass")
	}
	if takeValidatedAgentExecutionSnapshot(pass, key) != nil {
		t.Fatal("the validated snapshot was handed on twice")
	}

	for name, other := range map[string]validatedAgentExecutionSnapshotKey{
		"task":     {taskUID: "other", bindingDigest: key.bindingDigest, snapshotDigest: key.snapshotDigest},
		"binding":  {taskUID: key.taskUID, bindingDigest: "other", snapshotDigest: key.snapshotDigest},
		"snapshot": {taskUID: key.taskUID, bindingDigest: key.bindingDigest, snapshotDigest: "other"},
	} {
		handOnValidatedAgentExecutionSnapshot(pass, verified)
		if takeValidatedAgentExecutionSnapshot(pass, other) != nil {
			t.Fatalf("the validated snapshot was reused for a different %s", name)
		}
		if takeValidatedAgentExecutionSnapshot(pass, key) != nil {
			t.Fatalf("a mismatched %s lookup left the snapshot to hand on", name)
		}
	}

	if fresh := withValidatedAgentExecutionSnapshotPass(context.Background()); takeValidatedAgentExecutionSnapshot(fresh, key) != nil {
		t.Fatal("a new reconcile pass reused a snapshot validated in an earlier pass")
	}
}

func TestVerifiedAgentExecutionIsHandedOnOnceWithinOnePass(t *testing.T) {
	binding := &corev1alpha1.AgentExecutionBinding{
		Task:          corev1alpha1.AgentExecutionBindingTaskRef{UID: "task-uid"},
		BindingDigest: "binding-digest",
		Snapshot:      corev1alpha1.AgentExecutionSnapshotRef{Digest: "snapshot-digest"},
	}
	verified := &verifiedAgentExecution{binding: binding.DeepCopy(), snapshot: &store.AgentExecutionSnapshot{}}
	replaced := binding.DeepCopy()
	replaced.BindingDigest = "other"

	handOnValidatedAgentExecutionSnapshot(context.Background(), verified)
	if takeVerifiedAgentExecution(context.Background(), "task-uid", binding) != nil {
		t.Fatal("a verified execution was reused outside a reconcile pass")
	}
	pass := withValidatedAgentExecutionSnapshotPass(context.Background())
	handOnValidatedAgentExecutionSnapshot(pass, verified)
	if takeVerifiedAgentExecution(pass, "task-uid", binding) != verified {
		t.Fatal("the verified execution was not handed on within the pass")
	}
	if takeVerifiedAgentExecution(pass, "task-uid", binding) != nil ||
		takeValidatedAgentExecutionSnapshot(pass, validatedAgentExecutionSnapshotKeyFor(binding)) != nil {
		t.Fatal("the verified execution was handed on twice")
	}
	for name, other := range map[string]struct {
		taskUID types.UID
		binding *corev1alpha1.AgentExecutionBinding
	}{
		"replaced Task":    {taskUID: "other", binding: binding},
		"replaced binding": {taskUID: "task-uid", binding: replaced},
		"missing binding":  {taskUID: "task-uid"},
	} {
		handOnValidatedAgentExecutionSnapshot(pass, verified)
		if takeVerifiedAgentExecution(pass, other.taskUID, other.binding) != nil {
			t.Fatalf("a verified execution was reused for a %s", name)
		}
	}
}
