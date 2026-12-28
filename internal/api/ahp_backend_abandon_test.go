/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/ahphost"
	"github.com/orka-agents/orka/internal/liveevents"
)

func TestAHPBackendEndsAQueuedTurnWhoseTokenNoLongerPasses(t *testing.T) {
	for name, invalidate := range map[string]func(t *testing.T, env *ahpTestEnv, clock *atomic.Int64, dispatcher ahphost.MintedToken){
		"revoked": func(t *testing.T, env *ahpTestEnv, _ *atomic.Int64, dispatcher ahphost.MintedToken) {
			require.NoError(t, env.tokens.Revoke(context.Background(), "https://issuer.example", "alice", dispatcher.ID))
		},
		"expired": func(_ *testing.T, _ *ahpTestEnv, clock *atomic.Int64, _ ahphost.MintedToken) {
			clock.Add(int64(48 * time.Hour))
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newAHPTestEnv(t)
			var clock atomic.Int64
			env.tokens.Now = func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }
			entered, unblock := make(chan struct{}, 1), make(chan struct{})
			env.backend.decideApproval = func(context.Context, *UserInfo, string, string, string, bool) error {
				entered <- struct{}{}
				<-unblock
				return nil
			}
			c, dispatcherToken := env.connectFor("alice", "client-alice", 24*time.Hour)
			observer, _ := env.connectFor("alice", "observer", 72*time.Hour)
			ctx := ahpCtx(t)
			alice := ahphost.UserKey("https://issuer.example", "alice")

			chat := env.setUpSession(c, "manual")
			_, chatSub, err := c.Subscribe(ctx, chat)
			require.NoError(t, err)
			_, err = c.Dispatch(ctx, chat, ahpUserTurn("turn-1", "run it"))
			require.NoError(t, err)
			var first ahpSession
			require.NoError(t, env.backend.getRecord(ctx, alice, ahpRecordSession, ahpTestSession, &first))
			firstTask := first.OrkaSession + "-t1"
			env.waitForTask(firstTask)
			env.live.Publish(liveevents.Event{Namespace: ahpTestNamespace, Task: firstTask, Approval: &liveevents.Approval{
				ID: "approval-1", State: liveevents.ApprovalPending, ToolCallID: "tool-1", ToolName: "bash", Title: "Run",
			}})
			waitForActionType(t, chatSub, "chat/toolCallReady")

			provider := "copilot"
			require.NoError(t, c.Request(ctx, "createSession", ahptypes.CreateSessionParams{
				Channel: "ahp-session:/two", Provider: &provider, WorkingDirectories: []string{ahpTestDir},
				Config: map[string]json.RawMessage{"branch": json.RawMessage(`"feature-two"`)},
			}, nil))
			second, _, err := observer.Subscribe(ctx, "ahp-session:/two")
			require.NoError(t, err)
			secondChat := second.Snapshot.State.Session.Chats[0].Resource
			_, secondSub, err := observer.Subscribe(ctx, secondChat)
			require.NoError(t, err)

			_, err = c.Dispatch(ctx, chat, ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{
				Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "turn-1", ToolCallId: "tool-1", Approved: true,
			}})
			require.NoError(t, err)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the approval never started deciding")
			}
			_, err = c.Dispatch(ctx, secondChat, ahpUserTurn("turn-2", "second"))
			require.NoError(t, err)
			waitForActionType(t, secondSub, "chat/turnStarted")

			invalidate(t, env, &clock, dispatcherToken)
			close(unblock)

			var ended ahptypes.ChatErrorAction
			require.NoError(t, json.Unmarshal(waitForActionType(t, secondSub, "chat/error"), &ended))
			require.Equal(t, "turn-2", ended.TurnId)
			require.Contains(t, ended.Part.Error.Message, "did not run")
			snapshot, _, err := observer.Subscribe(ctx, secondChat)
			require.NoError(t, err)
			require.Nil(t, snapshot.Snapshot.State.Chat.ActiveTurn, "no connection shows a turn that never runs")

			var record ahpSession
			require.NoError(t, env.backend.getRecord(ctx, alice, ahpRecordSession, "ahp-session:/two", &record))
			require.Empty(t, record.ActiveTurn)
			err = env.kube.Get(ctx, types.NamespacedName{Namespace: ahpTestNamespace, Name: record.OrkaSession + "-t1"}, &corev1alpha1.Task{})
			require.True(t, apierrors.IsNotFound(err), "the turn's Task was never created")
			require.True(t, env.backend.reserveTurn(alice, "ahp-session:/two"), "the turn's reservation is released")
			env.backend.releaseTurn(alice, "ahp-session:/two")
		})
	}
}

func TestAHPBackendShowsWhatIsStoredForAnAbandonedChange(t *testing.T) {
	env := newAHPTestEnv(t)
	c, minted := env.connectFor("alice", "client-alice", 0)
	ctx := ahpCtx(t)
	chat := env.setUpSession(c, "manual")
	principal, err := env.tokens.Verify(ctx, minted.Token)
	require.NoError(t, err)
	kept := ahptypes.Message{Text: "kept", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
	later := ahptypes.Message{Text: "later", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
	require.NoError(t, env.backend.updateSession(ctx, principal.UserKey, ahpTestSession, func(s *ahpSession) {
		s.Pending = []ahpPending{
			{ID: "kept", Kind: string(ahptypes.PendingMessageKindQueued), Message: kept},
			{ID: "later", Kind: string(ahptypes.PendingMessageKindQueued), Message: later},
		}
	}))
	allowAll, _ := json.Marshal(ahpApprovalAllowAll)
	manual, _ := json.Marshal("manual")

	for name, tc := range map[string]struct {
		channel string
		action  ahptypes.StateAction
		want    []ahptypes.StateAction
	}{
		"a queued message is taken back": {
			channel: chat,
			action: ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
				Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindQueued, Id: "new", Message: kept,
			}},
			want: []ahptypes.StateAction{{Value: &ahptypes.ChatPendingMessageRemovedAction{
				Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindQueued, Id: "new",
			}}},
		},
		"a removed first message is shown again in its place": {
			channel: chat,
			action: ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
				Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindQueued, Id: "kept",
			}},
			want: []ahptypes.StateAction{{Value: &ahptypes.ChatPendingMessageSetAction{
				Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindQueued, Id: "kept", Message: kept,
			}}, {Value: &ahptypes.ChatQueuedMessagesReorderedAction{
				Type: ahptypes.ActionTypeChatQueuedMessagesReordered, Order: []string{"kept", "later"},
			}}},
		},
		"the stored order is shown again": {
			channel: chat,
			action: ahptypes.StateAction{Value: &ahptypes.ChatQueuedMessagesReorderedAction{
				Type: ahptypes.ActionTypeChatQueuedMessagesReordered, Order: []string{"later", "kept"},
			}},
			want: []ahptypes.StateAction{{Value: &ahptypes.ChatQueuedMessagesReorderedAction{
				Type: ahptypes.ActionTypeChatQueuedMessagesReordered, Order: []string{"kept", "later"},
			}}},
		},
		"the stored approval mode is shown again": {
			channel: ahpTestSession,
			action: ahptypes.StateAction{Value: &ahptypes.SessionConfigChangedAction{
				Type: ahptypes.ActionTypeSessionConfigChanged, Config: map[string]json.RawMessage{ahpConfigApprovalMode: allowAll},
			}},
			want: []ahptypes.StateAction{{Value: &ahptypes.SessionConfigChangedAction{
				Type: ahptypes.ActionTypeSessionConfigChanged, Config: map[string]json.RawMessage{ahpConfigApprovalMode: manual, ahpConfigEffectiveMode: manual},
			}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			emitter := &ahpActionsEmitter{}
			env.backend.AbandonClientAction(ctx, principal, tc.channel, tc.action, "the token is gone", emitter)
			want, err := json.Marshal(tc.want)
			require.NoError(t, err)
			got, err := json.Marshal(emitter.actions)
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(got))
			var record ahpSession
			require.NoError(t, env.backend.getRecord(ctx, principal.UserKey, ahpRecordSession, ahpTestSession, &record))
			require.Equal(t, "manual", record.ApprovalMode, "nothing the action asked for was stored")
			require.Len(t, record.Pending, 2)
			require.Equal(t, "kept", record.Pending[0].ID)
		})
	}
}

type ahpReservationEmitter struct {
	held func() bool
	mu   sync.Mutex
	seen []bool
}

func (e *ahpReservationEmitter) Emit(context.Context, string, ...ahptypes.StateAction) error {
	held := e.held()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, held)
	return nil
}

func TestAHPBackendHoldsAnAbandonedTurnsReservationUntilItIsShownEnded(t *testing.T) {
	env := newAHPTestEnv(t)
	c, minted := env.connectFor("alice", "client-alice", 0)
	ctx := ahpCtx(t)
	chat := env.setUpSession(c, "manual")
	principal, err := env.tokens.Verify(ctx, minted.Token)
	require.NoError(t, err)
	require.True(t, env.backend.reserveTurn(principal.UserKey, ahpTestSession))

	emitter := &ahpReservationEmitter{held: func() bool {
		env.backend.mu.Lock()
		defer env.backend.mu.Unlock()
		_, held := env.backend.reserved[ahpTurnKey(principal.UserKey, ahpTestSession)]
		return held
	}}
	env.backend.AbandonClientAction(ctx, principal, chat, ahpUserTurn("turn-1", "run it"), "the token is gone", emitter)

	require.NotEmpty(t, emitter.seen)
	for i, held := range emitter.seen {
		require.True(t, held, "emission %d ran after the reservation was released", i)
	}
	require.True(t, env.backend.reserveTurn(principal.UserKey, ahpTestSession), "the reservation is released once the turn is shown ended")
}
