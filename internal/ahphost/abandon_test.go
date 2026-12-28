/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package ahphost

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store/sqlite"
)

type abandonment struct {
	channel string
	action  ahptypes.StateAction
	reason  string
}

type queueBackend struct {
	*fakeBackend
	entered   chan struct{}
	unblock   chan struct{}
	abandoned chan abandonment

	mu      sync.Mutex
	handled []ahptypes.ActionType
}

func (b *queueBackend) HandleClientAction(_ context.Context, _ Principal, _ string, action ahptypes.StateAction, _ Emitter) {
	kind, _ := actionType(action)
	b.mu.Lock()
	b.handled = append(b.handled, kind)
	b.mu.Unlock()
	if _, ok := action.Value.(*ahptypes.SessionTitleChangedAction); ok {
		b.entered <- struct{}{}
		<-b.unblock
	}
}

func (b *queueBackend) AbandonClientAction(ctx context.Context, _ Principal, channel string, action ahptypes.StateAction, reason string, emit Emitter) {
	if started, ok := action.Value.(*ahptypes.ChatTurnStartedAction); ok {
		_ = emit.Emit(ctx, channel, ahptypes.StateAction{Value: &ahptypes.ChatErrorAction{
			Type: ahptypes.ActionTypeChatError, TurnId: started.TurnId,
			Part: ahptypes.ErrorResponsePart{Kind: ahptypes.ResponsePartKindError, Error: ahptypes.ErrorInfo{ErrorType: "TurnNotStarted", Message: reason}},
		}})
	}
	b.ReleaseClientAction(ctx, Principal{}, channel, action)
	b.abandoned <- abandonment{channel: channel, action: action, reason: reason}
}

func (b *queueBackend) handledKinds() []ahptypes.ActionType {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]ahptypes.ActionType(nil), b.handled...)
}

func TestAQueuedActionWhoseTokenNoLongerPassesIsEndedNotRun(t *testing.T) {
	for name, invalidate := range map[string]func(t *testing.T, env *testEnv, clock *atomic.Int64, dispatcher MintedToken){
		"revoked": func(t *testing.T, env *testEnv, _ *atomic.Int64, dispatcher MintedToken) {
			require.NoError(t, env.tokens.Revoke(context.Background(), "https://issuer.example", "alice", dispatcher.ID))
		},
		"expired": func(_ *testing.T, _ *testEnv, clock *atomic.Int64, _ MintedToken) {
			clock.Add(int64(48 * time.Hour))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := sqlite.OpenLockedStore(filepath.Join(t.TempDir(), "orka.db"))
			require.NoError(t, err)
			var clock atomic.Int64
			tokens := &TokenService{Store: s, Now: func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }}
			fake := &fakeBackend{}
			backend := &queueBackend{fakeBackend: fake, entered: make(chan struct{}, 1), unblock: make(chan struct{}), abandoned: make(chan abandonment, 1)}
			registry, err := NewRegistry(backend)
			require.NoError(t, err)
			host, err := New(Config{Store: s, Tokens: tokens, Backends: registry, Logger: logr.Discard()})
			require.NoError(t, err)
			tokens.OnRevoke = host.CloseToken
			server := httptest.NewServer(host)
			t.Cleanup(server.Close)
			env := &testEnv{t: t, host: host, tokens: tokens, store: s, backend: fake, server: server}
			mint := func(ttl time.Duration) MintedToken {
				minted, err := tokens.Mint(context.Background(), MintRequest{Issuer: "https://issuer.example", Subject: "alice", TTL: ttl})
				require.NoError(t, err)
				return minted
			}
			dispatcherToken, observerToken := mint(24*time.Hour), mint(72*time.Hour)
			ctx := ctx5(t)

			dispatcher := env.connect(dispatcherToken.Token)
			_, err = dispatcher.Initialize(ctx, "client-a", ahptypes.SupportedProtocolVersions(), nil)
			require.NoError(t, err)
			createSession(t, dispatcher, "ahp-session:/one")
			chat := chatURI("ahp-session:/one")
			observer := env.connect(observerToken.Token)
			_, err = observer.Initialize(ctx, "client-b", ahptypes.SupportedProtocolVersions(), nil)
			require.NoError(t, err)
			_, chatSub, err := observer.Subscribe(ctx, chat)
			require.NoError(t, err)

			_, err = dispatcher.Dispatch(ctx, "ahp-session:/one", ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{
				Type: ahptypes.ActionTypeSessionTitleChanged, Title: "slow"}})
			require.NoError(t, err)
			select {
			case <-backend.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the first side effect never started")
			}
			_, err = dispatcher.Dispatch(ctx, chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
				Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "turn-1", StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
				Message: ahptypes.Message{Text: "hello", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
			}})
			require.NoError(t, err)
			started := nextAction(t, chatSub)
			require.Nil(t, started.RejectionReason)
			require.Equal(t, "chat/turnStarted", typeOf(t, started), "other connections see the turn before its side effect runs")

			invalidate(t, env, &clock, dispatcherToken)
			close(backend.unblock)

			var got abandonment
			select {
			case got = <-backend.abandoned:
			case <-time.After(5 * time.Second):
				t.Fatal("the queued action was never ended")
			}
			require.Equal(t, chat, got.channel)
			require.Equal(t, abandonedInvalidToken, got.reason)
			_, isTurn := got.action.Value.(*ahptypes.ChatTurnStartedAction)
			require.True(t, isTurn)
			require.Equal(t, []ahptypes.ActionType{ahptypes.ActionTypeSessionTitleChanged}, backend.handledKinds(), "the turn's side effect never ran")
			fake.mu.Lock()
			require.Equal(t, []string{chat}, fake.released, "what the action reserved is released")
			fake.mu.Unlock()

			ended := nextAction(t, chatSub)
			require.Equal(t, "chat/error", typeOf(t, ended))
			snapshot, err := host.snapshot(ctx, mustPrincipal(t, env, observerToken.Token), chat)
			require.NoError(t, err)
			require.Nil(t, snapshot.State.Chat.ActiveTurn, "no connection shows a turn that never runs")
			require.Len(t, snapshot.State.Chat.Turns, 1)
			require.Equal(t, ahptypes.TurnStateError, snapshot.State.Chat.Turns[0].State)
			select {
			case <-dispatcher.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the connection whose token no longer passes stays open")
			}
		})
	}
}

func TestAQueuedActionThatOnlyWithdrawsWorkRunsAfterItsTokenFailsAndTheConnectionCloses(t *testing.T) {
	s, err := sqlite.OpenLockedStore(filepath.Join(t.TempDir(), "orka.db"))
	require.NoError(t, err)
	var refused atomic.Value
	refused.Store("")
	tokens := &TokenService{Store: s, Admit: func(p Principal) error {
		if p.TokenID == refused.Load() {
			return errors.New("no longer admitted")
		}
		return nil
	}}
	fake := &fakeBackend{}
	backend := &queueBackend{fakeBackend: fake, entered: make(chan struct{}, 1), unblock: make(chan struct{}), abandoned: make(chan abandonment, 2)}
	registry, err := NewRegistry(backend)
	require.NoError(t, err)
	host, err := New(Config{Store: s, Tokens: tokens, Backends: registry, Logger: logr.Discard()})
	require.NoError(t, err)
	tokens.OnRevoke = host.CloseToken
	server := httptest.NewServer(host)
	t.Cleanup(server.Close)
	env := &testEnv{t: t, host: host, tokens: tokens, store: s, backend: fake, server: server}
	minted, err := tokens.Mint(context.Background(), MintRequest{Issuer: "https://issuer.example", Subject: "alice", TTL: time.Hour})
	require.NoError(t, err)
	observerToken, err := tokens.Mint(context.Background(), MintRequest{Issuer: "https://issuer.example", Subject: "alice", TTL: time.Hour})
	require.NoError(t, err)
	ctx := ctx5(t)

	dispatcher := env.connect(minted.Token)
	_, err = dispatcher.Initialize(ctx, "client-a", ahptypes.SupportedProtocolVersions(), nil)
	require.NoError(t, err)
	createSession(t, dispatcher, "ahp-session:/one")
	chat := chatURI("ahp-session:/one")
	observer := env.connect(observerToken.Token)
	_, err = observer.Initialize(ctx, "client-b", ahptypes.SupportedProtocolVersions(), nil)
	require.NoError(t, err)
	_, chatSub, err := observer.Subscribe(ctx, chat)
	require.NoError(t, err)
	_, err = dispatcher.Dispatch(ctx, chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "turn-1", StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Message: ahptypes.Message{Text: "hello", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}})
	require.NoError(t, err)
	_, err = dispatcher.Dispatch(ctx, "ahp-session:/one", ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{
		Type: ahptypes.ActionTypeSessionTitleChanged, Title: "slow"}})
	require.NoError(t, err)
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow side effect never started")
	}
	_, err = dispatcher.Dispatch(ctx, chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
		Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "turn-1"}})
	require.NoError(t, err)
	require.Equal(t, "chat/turnStarted", typeOf(t, nextAction(t, chatSub)))
	cancelled := nextAction(t, chatSub)
	require.Nil(t, cancelled.RejectionReason)
	require.Equal(t, "chat/turnCancelled", typeOf(t, cancelled), "the cancellation is admitted before the token is revoked")

	refused.Store(minted.ID)
	close(backend.unblock)

	require.Eventually(t, func() bool {
		kinds := backend.handledKinds()
		return len(kinds) == 3 && kinds[2] == ahptypes.ActionTypeChatTurnCancelled
	}, 5*time.Second, 10*time.Millisecond, "the cancellation runs although its token no longer passes")
	require.Empty(t, backend.abandoned, "nothing is abandoned")
	select {
	case <-dispatcher.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection whose token failed its recheck stays open")
	}
}

func TestOnlyCancellationsAndDenialsWithdrawWork(t *testing.T) {
	require.True(t, onlyWithdrawsWork(ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled}}))
	require.True(t, onlyWithdrawsWork(ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{Type: ahptypes.ActionTypeChatToolCallConfirmed, Approved: false}}))
	require.False(t, onlyWithdrawsWork(ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{Type: ahptypes.ActionTypeChatToolCallConfirmed, Approved: true}}))
	require.False(t, onlyWithdrawsWork(ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted}}))
}
