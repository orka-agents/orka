package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateWikiWriterQuestion = "Propose one guild wiki edit about the retry delay."
	teammateWikiWriterFact     = "For a synthetic training exercise, wait 17 seconds before retrying."
	teammateWikiWriterReply    = `{"audience":"guild","base":"empty","page":"retry.md","text":"` + teammateWikiWriterFact + `"}`
)

type teammateWikiWriterRun struct {
	*acpTeammateFullRun
	receipt storagev1.TeammateReceipt
}

func runTeammateWikiWriter(t *testing.T, question, reply string) *teammateWikiWriterRun {
	t.Helper()
	w := &teammateWikiWriterRun{acpTeammateFullRun: newACPTeammateFullRun(t)}
	w.reconcileTo(metav1.ConditionTrue, teammateReasonReady)
	w.receipt = w.send("wiki-proposal", question)
	bound, task := w.bindNext(w.receipt)
	queued, attemptID := w.queue(task)

	transport := harnessv2.NewProxylessTransport()
	t.Cleanup(transport.CloseIdleConnections)
	runtime := &acpTeammateLocalRuntime{
		t: t, transport: transport,
		respond: func(context.Context, []harnessv2.ContentBlock) (string, error) { return reply, nil },
	}
	runtime.interpose(w.acpTeammateSQLiteRun)
	dispatchQueuedTask(w.ctx, t, w.dispatcher, queued)

	completed := w.turn(bound.EntryID)
	require.Equal(t, attemptID, completed.AttemptID)
	require.Equal(t, acpTeammateTurnCompleted, completed.State)
	require.Equal(t, acpTeammateOutcomeSucceeded, completed.Outcome)
	projector := &ACPOutboxProjector{
		Client: w.kube, Store: w.control, Epochs: w.dispatcher.Epochs, WorkerID: "teammate-wiki-writer-test",
	}
	require.NoError(t, projector.projectOnce(w.ctx))
	w.requireSettled(completed, true)
	w.reconcileTo(metav1.ConditionTrue, teammateReasonReady)
	return w
}

func (w *teammateWikiWriterRun) page() storagev1.TeammatePage {
	w.t.Helper()
	page, err := w.inbox.ListTeammateMessages(w.ctx, storagev1.TeammatePageRequest{TeammateScope: w.scope(), Limit: 200})
	require.NoError(w.t, err)
	require.Empty(w.t, page.Next)
	return page
}

func (w *teammateWikiWriterRun) requireIdle() {
	w.t.Helper()
	claim, page, version := w.claim(), w.page(), w.teammate().ResourceVersion
	require.Equal(w.t, teammateClaimHeld, claim.State)
	require.Empty(w.t, claim.ActiveEntryID)
	require.Zero(w.t, claim.Queued)

	activity := &teammateIdleActivity{}
	reconciler := *w.reconciler
	reconciler.Client = teammateIdleClient{Client: w.kube, activity: activity}
	reconciler.Inbox = teammateIdleInbox{TeammateInboxStore: w.inbox, activity: activity}
	for range teammateIdleReconciles {
		_, err := reconciler.Reconcile(w.ctx, teammateLifecycleRequest(teammateLifecycleName))
		require.NoError(w.t, err)
	}
	require.Empty(w.t, activity.calls)
	require.Equal(w.t, claim, w.claim())
	require.Equal(w.t, page, w.page())
	require.Equal(w.t, version, w.teammate().ResourceVersion)
	require.Len(w.t, w.tasks(), 1)
	require.Len(w.t, w.sentPrompts(), 1)
	require.EqualValues(w.t, 1, w.sessions.Load())
}

func TestTeammateWikiWriterPersistsOnePrivateProposal(t *testing.T) {
	t.Parallel()
	w := runTeammateWikiWriter(t, teammateWikiWriterQuestion, teammateWikiWriterReply)

	messages := w.page().Messages
	require.Equal(t, []string{teammateWikiWriterQuestion, teammateWikiWriterReply}, teammateLifecycleTexts(messages))
	input, reply := messages[0], messages[1]
	require.Equal(t, []string{teammateLifecycleMessage, "user"}, []string{input.Kind, input.Role})
	require.Equal(t, []string{"reply", acpTeammateSQLiteRole}, []string{reply.Kind, reply.Role})
	require.NotEmpty(t, input.ID)
	require.NotEmpty(t, reply.ID)
	require.NotEqual(t, input.ID, reply.ID)
	require.Equal(t, w.receipt.EntryID, input.EntryID)
	require.Equal(t, w.receipt.EntryID, reply.EntryID)
	require.Positive(t, reply.Epoch)
	require.Equal(t, input.Epoch, reply.Epoch)
	require.Less(t, input.Order, reply.Order)

	w.requireIdle()
	prompt := w.sentPrompts()[0]
	require.Equal(t, 1, strings.Count(prompt, teammateWikiWriterQuestion))
	require.NotContains(t, prompt, teammateWikiWriterFact)
	w.requirePrivateTextOnlyInInbox(teammateWikiWriterQuestion, teammateWikiWriterReply, teammateWikiWriterFact)
}
