/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"testing"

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
