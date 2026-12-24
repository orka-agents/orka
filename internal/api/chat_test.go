/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	chattools "github.com/orka-agents/orka/internal/tools"
)

type chatMockProvider struct {
	name         string
	responses    []*llm.CompletionResponse
	callCount    int
	err          error
	beforeReturn func()
	streamCh     chan llm.StreamChunk
	streamErr    error
	sent         [][]llm.Message
}

type cancellableChatProvider struct {
	name     string
	started  chan struct{}
	stopped  chan error
	response *llm.CompletionResponse
}

func (p *cancellableChatProvider) Complete(ctx context.Context, _ *llm.CompletionRequest) (*llm.CompletionResponse, error) {
	err := p.waitForCancellation(ctx)
	return p.response, err
}

func (p *cancellableChatProvider) waitForCancellation(ctx context.Context) error {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case p.stopped <- ctx.Err():
	default:
	}
	return ctx.Err()
}

func (p *cancellableChatProvider) Stream(ctx context.Context, _ *llm.CompletionRequest) (<-chan llm.StreamChunk, error) {
	chunks := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(chunks)
		chunks <- llm.StreamChunk{Error: p.waitForCancellation(ctx)}
	}()
	return chunks, nil
}

func (p *cancellableChatProvider) Name() string { return p.name }

type blockingDeleteSessionStore struct {
	store.SessionStore
	store.SessionTurnCommitter
	deleteStarted chan struct{}
	allowDelete   chan struct{}
}

func (s *blockingDeleteSessionStore) DeleteSession(ctx context.Context, namespace, name string, now time.Time) error {
	close(s.deleteStarted)
	select {
	case <-s.allowDelete:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.SessionStore.DeleteSession(ctx, namespace, name, now)
}

func (m *chatMockProvider) Complete(_ context.Context, req *llm.CompletionRequest) (*llm.CompletionResponse, error) {
	m.sent = append(m.sent, slices.Clone(req.Messages))
	if m.err != nil {
		return nil, m.err
	}
	idx := m.callCount
	m.callCount++
	resp := &llm.CompletionResponse{Content: "default response"}
	if idx < len(m.responses) {
		resp = m.responses[idx]
	}
	if m.beforeReturn != nil {
		m.beforeReturn()
	}
	return resp, nil
}

func (m *chatMockProvider) Stream(_ context.Context, _ *llm.CompletionRequest) (<-chan llm.StreamChunk, error) {
	if m.streamErr != nil {
		return nil, m.streamErr
	}
	return m.streamCh, nil
}

func (m *chatMockProvider) Name() string {
	if m.name != "" {
		return m.name
	}
	return "mock-provider"
}

type observingChatTurnCommitter struct {
	commit func(
		context.Context,
		*store.SessionRecord,
		string,
		int,
		[]store.SessionMessage,
		int,
		int,
	) error
}

func (*observingChatTurnCommitter) AcquireChatTurn(context.Context, store.AcquireChatTurnRequest) (bool, error) {
	return false, nil
}

func (*observingChatTurnCommitter) ReleaseChatTurn(context.Context, string, string, string, bool) error {
	return nil
}

func (c *observingChatTurnCommitter) CommitSessionTurn(ctx context.Context, request store.CommitSessionTurnRequest) error {
	return c.commit(ctx, request.Session, request.TurnID, request.ExpectedMessageCount, request.Messages,
		request.InputTokens, request.OutputTokens)
}

func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return scheme
}

func TestChatHandlerHasRunningTasksExcludesTerminalAndScheduledPhases(t *testing.T) {
	tests := []struct {
		name   string
		phase  corev1alpha1.TaskPhase
		active bool
	}{
		{name: "uninitialized", phase: "", active: true},
		{name: "pending", phase: corev1alpha1.TaskPhasePending, active: true},
		{name: "running", phase: corev1alpha1.TaskPhaseRunning, active: true},
		{name: "finalizing", phase: corev1alpha1.TaskPhaseFinalizing, active: true},
		{name: "scheduled", phase: corev1alpha1.TaskPhaseScheduled, active: false},
		{name: "succeeded", phase: corev1alpha1.TaskPhaseSucceeded, active: false},
		{name: "failed", phase: corev1alpha1.TaskPhaseFailed, active: false},
		{name: "cancelled", phase: corev1alpha1.TaskPhaseCancelled, active: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const sessionID = "chat-session"
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "child-task",
					Namespace: "default",
					Labels:    map[string]string{labels.LabelChatSession: sessionID},
				},
				Status: corev1alpha1.TaskStatus{Phase: tt.phase},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(task).Build()

			require.Equal(t, tt.active, hasRunningTasks(context.Background(), fakeClient, "default", sessionID))
		})
	}
}

func newTestSessionStore(t *testing.T) store.SessionStore {
	t.Helper()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	return testStorageClient(sqlite.NewStore(db, ":memory:"))
}

func newTestResultStore(t *testing.T) store.ResultStore {
	t.Helper()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	return testStorageClient(sqlite.NewStore(db, ":memory:"))
}

func newTestChatHandler(t *testing.T, c client.Client, ss store.SessionStore, rs store.ResultStore, cfg ChatConfig) *ChatHandler {
	t.Helper()
	if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultNamespace, UID: "namespace-uid"}}); !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	resolver := NewProviderResolver(c, cfg)
	return NewChatHandler(c, nil, nil, cfg, "", false, ss, rs, resolver)
}

func reserveTestChatTurn(t *testing.T, ch *ChatHandler, sessionID string) string {
	t.Helper()
	turnID, _, created, err := ch.reserveChatTurn(context.Background(), defaultNamespace, sessionID)
	require.NoError(t, err)
	t.Cleanup(func() { ch.releaseChatTurn(defaultNamespace, sessionID, turnID, created) })
	return turnID
}

func providerCRD(name, namespace, providerType, model string) []runtime.Object { //nolint:unparam
	return []runtime.Object{
		&corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: corev1alpha1.ProviderSpec{
				Type:         corev1alpha1.ProviderType(providerType),
				DefaultModel: model,
				SecretRef:    &corev1alpha1.ProviderSecretRef{Name: name + "-secret", Key: "api-key"},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-secret", Namespace: namespace},
			Data:       map[string][]byte{"api-key": []byte("test-key")},
		},
	}
}

func TestWriteSSE(t *testing.T) {
	tests := []struct {
		name  string
		event string
		data  string
		want  string
	}{
		{
			name:  "simple event",
			event: "message",
			data:  `{"content":"hello"}`,
			want:  "event: message\ndata: {\"content\":\"hello\"}\n\n",
		},
		{
			name:  "empty data",
			event: "done",
			data:  "",
			want:  "event: done\ndata: \n\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := bufio.NewWriter(&buf)
			err := writeSSE(w, tt.event, tt.data)
			require.NoError(t, err)
			assert.Equal(t, tt.want, buf.String())
		})
	}
}

func TestHashArgs(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		args     json.RawMessage
	}{
		{
			name:     "deterministic",
			toolName: "list_tasks",
			args:     json.RawMessage(`{"namespace":"default"}`),
		},
		{
			name:     "empty args",
			toolName: "list_tasks",
			args:     json.RawMessage(`{}`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h1 := hashArgs(tt.toolName, tt.args)
			h2 := hashArgs(tt.toolName, tt.args)
			assert.Equal(t, h1, h2, "same inputs should produce same hash")
			assert.Len(t, h1, 16, "hash should be 16 hex chars")
		})
	}

	t.Run("different inputs produce different hashes", func(t *testing.T) {
		h1 := hashArgs("tool_a", json.RawMessage(`{}`))
		h2 := hashArgs("tool_b", json.RawMessage(`{}`))
		assert.NotEqual(t, h1, h2)
	})
}

func TestHandleChatConfig(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.Provider = "test-provider"
	cfg.Model = "test-model"

	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

	app := fiber.New()
	app.Get("/api/v1/chat/config", ch.HandleChatConfig)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Equal(t, true, body["enabled"])
	assert.Equal(t, "test-provider", body["provider"])
	assert.Equal(t, "test-model", body["model"])
	assert.Equal(t, float64(20), body["maxIterations"])

	tools, ok := body["availableTools"].([]any)
	require.True(t, ok)
	assert.Greater(t, len(tools), 0)
	assert.NotContains(t, tools, chattools.ListConnectionsToolName)
	assert.Equal(t, false, body["connectorsEnabled"])

	ch.config.ConnectorsEnabled = true
	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil))
	require.NoError(t, err)
	body = map[string]any{}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Contains(t, body["availableTools"].([]any), chattools.ListConnectionsToolName)
	assert.Equal(t, true, body["connectorsEnabled"])
}

func TestHandleChatConfigRequiresExplicitProviderForContextTokens(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.Provider = "test-provider"
	cfg.Model = "test-model"
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	ch.contextTokenAuthorization = authz

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, &UserInfo{AuthType: AuthTypeContextToken, ContextToken: &ContextToken{Scopes: []string{}}})
		return c.Next()
	})
	app.Get("/api/v1/chat/config", ch.HandleChatConfig)

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Equal(t, true, body["requireExplicitProvider"])
	assert.Equal(t, "", body["provider"])
	assert.Equal(t, "", body["model"])
}

func TestHandleCancelChat(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

	app := fiber.New()
	app.Delete("/api/v1/chat/:sessionId", ch.HandleCancelChat)

	t.Run("missing sessionId returns 400", func(t *testing.T) {
		app2 := fiber.New()
		app2.Delete("/api/v1/chat/", ch.HandleCancelChat)
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/chat/", nil)
		resp, err := app2.Test(req)
		require.NoError(t, err)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, resp.StatusCode)
	})

	t.Run("session not found returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/chat/nonexistent-session", nil)
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("context token without session write scope is forbidden", func(t *testing.T) {
		ctx := context.Background()
		ssAuthz := newTestSessionStore(t)
		rsAuthz := newTestResultStore(t)
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
		chAuthz := newTestChatHandler(t, fakeClient, ssAuthz, rsAuthz, cfg)
		authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{
			Mode: ContextTokenAuthorizationModeEnforce,
		})
		require.NoError(t, err)
		chAuthz.contextTokenAuthorization = authz

		now := time.Now()
		err = ssAuthz.CreateSession(ctx, &store.SessionRecord{
			Namespace:   "default",
			Name:        "protected-session",
			SessionType: "chat",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		appAuthz := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
		appAuthz.Use(func(c fiber.Ctx) error {
			c.Locals(UserInfoContextKey, &UserInfo{
				AuthType: AuthTypeContextToken,
				ContextToken: &ContextToken{
					Scopes: []string{ContextTokenScopeSessionsRead},
				},
			})
			return c.Next()
		})
		appAuthz.Delete("/api/v1/chat/:sessionId", chAuthz.HandleCancelChat)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/chat/protected-session", nil)
		resp, err := appAuthz.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)

		_, err = ssAuthz.GetSession(ctx, "default", "protected-session")
		require.NoError(t, err)
	})

	t.Run("existing session is deleted", func(t *testing.T) {
		ctx := context.Background()
		now := time.Now()
		err := ss.CreateSession(ctx, &store.SessionRecord{
			Namespace:   "default",
			Name:        "test-session",
			SessionType: "chat",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/chat/test-session", nil)
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)

		_, err = ss.GetSession(ctx, "default", "test-session")
		assert.True(t, errors.Is(err, store.ErrNotFound))
	})

	t.Run("active session is cancelled before deletion", func(t *testing.T) {
		active, err := beginTestActiveChat(ch, context.Background(), "active-session")
		require.NoError(t, err)
		go func() {
			<-active.cancelContext.Done()
			active.finish()
		}()

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/chat/active-session", nil)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)
		_, err = ss.GetSession(context.Background(), "default", "active-session")
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

func TestHandleCancelChatStopsActiveSSETurnBeforeSuccess(t *testing.T) {
	const (
		providerType = "cancel-active-sse-provider"
		sessionID    = "cancel-active-sse"
	)
	provider := &cancellableChatProvider{
		name:    providerType,
		started: make(chan struct{}, 1),
		stopped: make(chan error, 1),
	}
	llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) {
		return provider, nil
	})
	objects := providerCRD(defaultNamespace, defaultNamespace, providerType, "test-model")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(objects...).Build()
	baseSessionStore := newTestSessionStore(t)
	now := time.Now().UTC()
	require.NoError(t, baseSessionStore.CreateSession(context.Background(), &store.SessionRecord{
		Namespace: defaultNamespace, Name: sessionID, SessionType: store.SessionTypeChat,
		CreatedAt: now, UpdatedAt: now,
	}))
	committer, ok := baseSessionStore.(store.SessionTurnCommitter)
	require.True(t, ok)
	ss := &blockingDeleteSessionStore{
		SessionStore:         baseSessionStore,
		SessionTurnCommitter: committer,
		deleteStarted:        make(chan struct{}),
		allowDelete:          make(chan struct{}),
	}
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.Provider = defaultNamespace
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Post("/api/v1/chat", ch.HandleChat)
	app.Delete("/api/v1/chat/:sessionId", ch.HandleCancelChat)

	type postResult struct {
		resp *http.Response
		err  error
	}
	postDone := make(chan postResult, 1)
	deleteDone := make(chan postResult, 1)
	body, err := json.Marshal(ChatRequest{
		Message: "wait until cancelled", SessionID: sessionID, Namespace: defaultNamespace,
	})
	require.NoError(t, err)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		resp, testErr := app.Test(req)
		postDone <- postResult{resp: resp, err: testErr}
	}()
	t.Cleanup(func() {
		select {
		case <-ss.allowDelete:
		default:
			close(ss.allowDelete)
		}
		done, active := ch.startSessionCancellation(defaultNamespace, sessionID)
		defer ch.finishSessionCancellation(defaultNamespace, sessionID)
		if active {
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	})

	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start the SSE turn")
	}

	go func() {
		resp, testErr := app.Test(httptest.NewRequest(http.MethodDelete, "/api/v1/chat/"+sessionID, nil))
		deleteDone <- postResult{resp: resp, err: testErr}
	}()

	select {
	case stoppedErr := <-provider.stopped:
		require.ErrorIs(t, stoppedErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("DELETE did not cancel the provider context")
	}
	select {
	case <-ss.deleteStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("DELETE did not reach durable session deletion")
	}

	replacementReq := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	replacementReq.Header.Set("Content-Type", "application/json")
	replacementReq.Header.Set("Accept", "application/json")
	replacementResp, err := app.Test(replacementReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, replacementResp.StatusCode)
	select {
	case <-provider.started:
		t.Fatal("replacement provider work started while session deletion was in progress")
	default:
	}
	close(ss.allowDelete)

	select {
	case result := <-deleteDone:
		require.NoError(t, result.err)
		require.Equal(t, http.StatusNoContent, result.resp.StatusCode)
	case <-time.After(5 * time.Second):
		t.Fatal("DELETE did not finish after session deletion was released")
	}

	select {
	case result := <-postDone:
		require.NoError(t, result.err)
		require.Equal(t, http.StatusOK, result.resp.StatusCode)
	case <-time.After(5 * time.Second):
		t.Fatal("SSE request did not stop after session cancellation")
	}
	_, err = baseSessionStore.GetSession(context.Background(), defaultNamespace, sessionID)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestHandleChatRemovesNewEmptySessionAfterProviderFailure(t *testing.T) {
	const (
		providerType = "failed-new-session-provider"
		sessionID    = "failed-new-session"
	)
	provider := &chatMockProvider{name: providerType, err: &llm.ProviderError{
		Provider: providerType, Message: "invalid provider request", StatusCode: http.StatusBadRequest,
	}}
	llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) {
		return provider, nil
	})
	objects := providerCRD(defaultNamespace, defaultNamespace, providerType, "test-model")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(objects...).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.Provider = defaultNamespace
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Post("/api/v1/chat", ch.HandleChat)

	body, err := json.Marshal(ChatRequest{
		Message: "this provider will fail", SessionID: sessionID, Namespace: defaultNamespace,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	_, err = ss.GetSession(context.Background(), defaultNamespace, sessionID)
	require.ErrorIs(t, err, store.ErrNotFound)
	sessions, err := ss.ListSessions(context.Background(), defaultNamespace)
	require.NoError(t, err)
	for _, session := range sessions {
		assert.NotEqual(t, sessionID, session.Name, "failed new turn remained visible in session inventory")
	}
}

func TestLoadChatSession(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	ctx := context.Background()

	t.Run("no session returns nil", func(t *testing.T) {
		msgs, err := ch.loadChatSession(ctx, "default", "nonexistent")
		if err != nil {
			assert.Nil(t, msgs)
		} else {
			assert.Nil(t, msgs)
		}
	})

	t.Run("empty session returns nil", func(t *testing.T) {
		now := time.Now()
		err := ss.CreateSession(ctx, &store.SessionRecord{
			Namespace:   "default",
			Name:        "empty-session",
			SessionType: "chat",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		msgs, err := ch.loadChatSession(ctx, "default", "empty-session")
		assert.NoError(t, err)
		assert.Nil(t, msgs)
	})

	t.Run("session with messages returns llm.Messages", func(t *testing.T) {
		now := time.Now()
		err := ss.CreateSession(ctx, &store.SessionRecord{
			Namespace:   "default",
			Name:        "has-messages",
			SessionType: "chat",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		err = ss.AppendMessages(ctx, "default", "has-messages", []store.SessionMessage{
			{Role: "user", Content: "hello", Timestamp: now},
			{Role: "assistant", Content: "hi there", Timestamp: now},
		})
		require.NoError(t, err)

		msgs, err := ch.loadChatSession(ctx, "default", "has-messages")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "user", msgs[0].Role)
		assert.Equal(t, "hello", msgs[0].Content)
		assert.Equal(t, "assistant", msgs[1].Role)
		assert.Equal(t, "hi there", msgs[1].Content)
	})
}

func TestSaveChatSession(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	ctx := context.Background()

	t.Run("reserves a new session and atomically appends messages and usage", func(t *testing.T) {
		turnID := reserveTestChatTurn(t, ch, "new-session")
		messages := []llm.Message{
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: "hi"},
		}
		err := ch.saveChatSession(ctx, "default", "new-session", messages, 0, ChatUsage{
			InputTokens: 10, OutputTokens: 20,
		}, turnID)
		require.NoError(t, err)

		sess, err := ss.GetSession(ctx, "default", "new-session")
		require.NoError(t, err)
		assert.Equal(t, "chat", sess.SessionType)
		assert.Equal(t, 10, sess.InputTokens)
		assert.Equal(t, 20, sess.OutputTokens)

		stored, err := ss.LoadTranscript(ctx, "default", "new-session", 0)
		require.NoError(t, err)
		assert.Len(t, stored, 2)
		assert.NotEmpty(t, stored[0].ID)
		assert.NotEmpty(t, stored[1].ID)
		assert.Equal(t, int64(2), stored[0].Order)
		assert.Equal(t, int64(4), stored[1].Order)
	})

	t.Run("rejects a missing locked session instead of recreating it", func(t *testing.T) {
		messages := []llm.Message{
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: "hi"},
		}
		err := ch.saveChatSession(ctx, "default", "missing-session", messages, 0, ChatUsage{}, "missing-turn")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, getErr := ss.GetSession(ctx, "default", "missing-session")
		assert.ErrorIs(t, getErr, store.ErrNotFound)
	})

	t.Run("appends only turn messages using the persisted count as a revision fence", func(t *testing.T) {
		now := time.Now()
		err := ss.CreateSession(ctx, &store.SessionRecord{
			Namespace:   "default",
			Name:        "partial-session",
			SessionType: "chat",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		err = ss.AppendMessages(ctx, "default", "partial-session", []store.SessionMessage{
			{Role: "user", Content: "old message", Timestamp: now},
			{Role: "assistant", Content: "old response", Timestamp: now},
		})
		require.NoError(t, err)
		turnID := reserveTestChatTurn(t, ch, "partial-session")

		messages := []llm.Message{
			{Role: "assistant", Content: "new response"},
		}
		err = ch.saveChatSession(ctx, "default", "partial-session", messages, 2, ChatUsage{}, turnID)
		require.NoError(t, err)

		stored, err := ss.LoadTranscript(ctx, "default", "partial-session", 0)
		require.NoError(t, err)
		require.Len(t, stored, 3)
		assert.Equal(t, "new response", stored[2].Content)
	})

	t.Run("no new messages is a no-op", func(t *testing.T) {
		turnID := reserveTestChatTurn(t, ch, "noop-session")
		err := ch.saveChatSession(ctx, "default", "noop-session", nil, 0, ChatUsage{}, turnID)
		require.NoError(t, err)
	})

	t.Run("uses a detached bounded context for the atomic commit", func(t *testing.T) {
		type durabilityContextKey struct{}
		const contextValue = "chat-trace-value"

		for _, tt := range []struct {
			name       string
			newContext func(context.Context) (context.Context, context.CancelFunc)
			wantErr    error
		}{
			{
				name: "parent canceled",
				newContext: func(parent context.Context) (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(parent)
					cancel()
					return ctx, cancel
				},
				wantErr: context.Canceled,
			},
			{
				name: "parent deadline expired",
				newContext: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(parent, time.Now().Add(-time.Second))
				},
				wantErr: context.DeadlineExceeded,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				parent, parentCancel := tt.newContext(context.WithValue(
					context.Background(), durabilityContextKey{}, contextValue,
				))
				defer parentCancel()
				require.ErrorIs(t, parent.Err(), tt.wantErr)

				started := time.Now()
				committer := &observingChatTurnCommitter{
					commit: func(commitCtx context.Context, _ *store.SessionRecord, _ string, _ int, _ []store.SessionMessage, _, _ int) error {
						require.NoError(t, commitCtx.Err())
						require.Equal(t, contextValue, commitCtx.Value(durabilityContextKey{}))
						deadline, ok := commitCtx.Deadline()
						require.True(t, ok)
						assert.WithinDuration(t, started.Add(chatDurabilityTimeout), deadline, time.Second)
						return nil
					},
				}
				testHandler := &ChatHandler{sessionTurnCommitter: committer}
				err := testHandler.saveChatSession(
					parent, "default", "durable-session",
					[]llm.Message{{Role: "assistant", Content: "completed"}},
					0, ChatUsage{InputTokens: 3, OutputTokens: 5}, "durable-turn",
				)
				require.NoError(t, err)
			})
		}
	})
}

func TestAcquireChatSessionFencesDeletionUntilRelease(t *testing.T) {
	ss := newTestSessionStore(t)
	ch := &ChatHandler{sessionStore: ss, config: DefaultChatConfig()}
	ctx := context.Background()
	active, err := beginTestActiveChat(ch, ctx, "locked-chat")
	require.NoError(t, err)
	require.NotEmpty(t, active.turnID)
	_, err = ss.GetSession(ctx, "default", "locked-chat")
	require.NoError(t, err)
	if err := ss.DeleteSession(ctx, "default", "locked-chat", time.Now().UTC()); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("DeleteSession(locked chat) error = %v, want ErrConflict", err)
	}
	active.finish()
	active.finish()
	require.NoError(t, ss.DeleteSession(ctx, "default", "locked-chat", time.Now().UTC()))
	if _, err := ss.GetSession(ctx, "default", "locked-chat"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetSession() error = %v, want ErrNotFound", err)
	}
}

func TestBeginActiveChatRejectsConcurrentRequestAndRemovesNewEmptySession(t *testing.T) {
	ss := newTestSessionStore(t)
	ch := &ChatHandler{sessionStore: ss, config: DefaultChatConfig(), activeChats: make(map[string]*activeChatRequest)}
	ctx := context.Background()
	active, err := beginTestActiveChat(ch, ctx, "concurrent-chat")
	require.NoError(t, err)
	if _, err := beginTestActiveChat(ch, ctx, "concurrent-chat"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("beginActiveChat(concurrent) error = %v, want ErrConflict", err)
	}
	active.finish()
	if _, err := ss.GetSession(ctx, "default", "concurrent-chat"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetSession(empty failed chat) error = %v, want ErrNotFound", err)
	}
	require.NoError(t, ss.DeleteSession(ctx, "default", "concurrent-chat", time.Now().UTC()))
}

func TestChatCancellationGateBlocksReplacementUntilDeletionCompletes(t *testing.T) {
	ss := newTestSessionStore(t)
	ch := &ChatHandler{sessionStore: ss, config: DefaultChatConfig(), activeChats: make(map[string]*activeChatRequest)}
	ctx := context.Background()
	active, err := beginTestActiveChat(ch, ctx, "cancel-gated-chat")
	require.NoError(t, err)
	request, found := ch.cancelActiveChat("default", "cancel-gated-chat")
	if !found {
		t.Fatal("cancelActiveChat() did not find active request")
	}
	active.finish()
	<-request.done
	if _, err := beginTestActiveChat(ch, ctx, "cancel-gated-chat"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("beginActiveChat(during deletion handoff) error = %v, want ErrConflict", err)
	}
	ch.clearChatDeletionGate("default", "cancel-gated-chat")
	replacement, err := beginTestActiveChat(ch, ctx, "cancel-gated-chat")
	require.NoError(t, err)
	replacement.finish()
}

func TestLookupProvider(t *testing.T) {
	scheme := newTestScheme()

	t.Run("found", func(t *testing.T) {
		objs := providerCRD("test-provider", "default", "openai", "gpt-4")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		p, err := ch.resolver.LookupProvider(context.Background(), "test-provider", "default")
		require.NoError(t, err)
		assert.Equal(t, "test-provider", p.Name)
		assert.Equal(t, corev1alpha1.ProviderType("openai"), p.Spec.Type)
	})

	t.Run("not found", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		_, err := ch.resolver.LookupProvider(context.Background(), "missing", "default")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

func TestResolveAPIKey(t *testing.T) {
	scheme := newTestScheme()

	t.Run("resolves key from secret", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "my-secret", Namespace: "default"},
			Data:       map[string][]byte{"api-key": []byte("sk-test-123")},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(secret).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		providerObj := &corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"},
			Spec: corev1alpha1.ProviderSpec{
				SecretRef: &corev1alpha1.ProviderSecretRef{Name: "my-secret", Key: "api-key"},
			},
		}

		key, err := ch.resolver.ResolveAPIKey(context.Background(), providerObj)
		require.NoError(t, err)
		assert.Equal(t, "sk-test-123", key)
	})

	t.Run("default key name is api-key", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "default-key-secret", Namespace: "default"},
			Data:       map[string][]byte{"api-key": []byte("default-key-val")},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(secret).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		providerObj := &corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: "default"},
			Spec: corev1alpha1.ProviderSpec{
				SecretRef: &corev1alpha1.ProviderSecretRef{Name: "default-key-secret"},
			},
		}

		key, err := ch.resolver.ResolveAPIKey(context.Background(), providerObj)
		require.NoError(t, err)
		assert.Equal(t, "default-key-val", key)
	})

	t.Run("missing secret returns error", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		providerObj := &corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Name: "p3", Namespace: "default"},
			Spec: corev1alpha1.ProviderSpec{
				SecretRef: &corev1alpha1.ProviderSecretRef{Name: "nonexistent"},
			},
		}

		_, err := ch.resolver.ResolveAPIKey(context.Background(), providerObj)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get provider secret")
	})

	t.Run("missing key in secret returns error", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-key-secret", Namespace: "default"},
			Data:       map[string][]byte{"wrong-key": []byte("value")},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(secret).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		providerObj := &corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Name: "p4", Namespace: "default"},
			Spec: corev1alpha1.ProviderSpec{
				SecretRef: &corev1alpha1.ProviderSecretRef{Name: "bad-key-secret", Key: "api-key"},
			},
		}

		_, err := ch.resolver.ResolveAPIKey(context.Background(), providerObj)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "has no key")
	})
}

func TestResolveProvider(t *testing.T) {
	scheme := newTestScheme()

	llm.RegisterProvider("test-type", func(cfg llm.ProviderConfig) (llm.Provider, error) {
		return &chatMockProvider{name: "test-type"}, nil
	})

	t.Run("resolves from request provider", func(t *testing.T) {
		objs := providerCRD("my-provider", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider, model, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			ProviderName: "my-provider",
			Namespace:    "default",
		})
		require.NoError(t, err)
		assert.NotNil(t, provider)
		assert.Equal(t, "test-model", model)
	})

	t.Run("resolves from config provider", func(t *testing.T) {
		objs := providerCRD("config-provider", "default", "test-type", "config-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		cfg := DefaultChatConfig()
		cfg.Provider = "config-provider"
		ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

		provider, model, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			Namespace: "default",
		})
		require.NoError(t, err)
		assert.NotNil(t, provider)
		assert.Equal(t, "config-model", model)
	})

	t.Run("request model overrides provider default", func(t *testing.T) {
		objs := providerCRD("override-provider", "default", "test-type", "default-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		_, model, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			ProviderName: "override-provider",
			Model:        "custom-model",
			Namespace:    "default",
		})
		require.NoError(t, err)
		assert.Equal(t, "custom-model", model)
	})

	t.Run("falls back to default provider", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "default-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider, model, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			Namespace: "default",
		})
		require.NoError(t, err)
		assert.NotNil(t, provider)
		assert.Equal(t, "default-model", model)
	})

	t.Run("no provider found returns error", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		_, _, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			Namespace: "default",
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no provider")
	})

	t.Run("resolves from agent ref", func(t *testing.T) {
		provObjs := providerCRD("agent-provider", "default", "test-type", "agent-model")
		agent := &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "my-agent", Namespace: "default"},
			Spec: corev1alpha1.AgentSpec{
				ProviderRef: &corev1alpha1.ProviderReference{Name: "agent-provider"},
				Model:       &corev1alpha1.ModelConfig{Name: "agent-specific-model"},
			},
		}
		allObjs := append(provObjs, agent)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(allObjs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider, model, err := ch.resolver.Resolve(context.Background(), ResolveOpts{
			AgentRef:  "my-agent",
			Namespace: "default",
		})
		require.NoError(t, err)
		assert.NotNil(t, provider)
		assert.Equal(t, "agent-specific-model", model)
	})
}

func TestWrapWithRetryAndFallback(t *testing.T) {
	scheme := newTestScheme()

	llm.RegisterProvider("test-type", func(cfg llm.ProviderConfig) (llm.Provider, error) {
		return &chatMockProvider{name: "test-type"}, nil
	})

	t.Run("no agent ref returns retry provider", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		primary := &chatMockProvider{name: "primary"}
		result, err := ch.wrapWithRetryAndFallback(context.Background(), nil, primary, ProviderResolutionInfo{Name: "primary", Namespace: "default"}, ChatRequest{}, "default")
		require.NoError(t, err)
		assert.NotNil(t, result)
	})

	t.Run("agent with no fallbacks returns retry provider", func(t *testing.T) {
		agent := &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "no-fallback-agent", Namespace: "default"},
			Spec:       corev1alpha1.AgentSpec{},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(agent).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		primary := &chatMockProvider{name: "primary"}
		result, err := ch.wrapWithRetryAndFallback(context.Background(), nil, primary, ProviderResolutionInfo{Name: "primary", Namespace: "default"}, ChatRequest{AgentRef: "no-fallback-agent"}, "default")
		require.NoError(t, err)
		assert.NotNil(t, result)
	})

	t.Run("agent with fallbacks wraps with fallback provider", func(t *testing.T) {
		provObjs := providerCRD("fallback-provider", "default", "test-type", "fb-model")
		agent := &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "fb-agent", Namespace: "default"},
			Spec: corev1alpha1.AgentSpec{
				Model: &corev1alpha1.ModelConfig{
					Fallbacks: []corev1alpha1.ModelFallback{
						{ProviderRef: "fallback-provider", Model: "fb-model"},
					},
				},
			},
		}
		allObjs := append(provObjs, agent)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(allObjs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		primary := &chatMockProvider{name: "primary"}
		result, err := ch.wrapWithRetryAndFallback(context.Background(), nil, primary, ProviderResolutionInfo{Name: "primary", Namespace: "default"}, ChatRequest{AgentRef: "fb-agent"}, "default")
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.NotEqual(t, "primary", result.Name())
	})

	t.Run("context token denies unauthorized fallback provider", func(t *testing.T) {
		provObjs := providerCRD("fallback-provider", "default", "test-type", "fb-model")
		agent := &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "fb-agent-denied", Namespace: "default"},
			Spec: corev1alpha1.AgentSpec{
				Model: &corev1alpha1.ModelConfig{
					Fallbacks: []corev1alpha1.ModelFallback{
						{ProviderRef: "fallback-provider", Model: "fb-model"},
					},
				},
			},
		}
		allObjs := append(provObjs, agent)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(allObjs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
		require.NoError(t, err)
		ch.contextTokenAuthorization = authz

		app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
		app.Get("/test", func(c fiber.Ctx) error {
			c.Locals(UserInfoContextKey, &UserInfo{
				AuthType: AuthTypeContextToken,
				ContextToken: &ContextToken{
					Scopes: []string{ContextTokenScopeProvidersUse},
					TransactionContext: map[string]any{
						"allowedProviders": []string{"primary-provider"},
					},
				},
			})

			primary := &chatMockProvider{name: "primary"}
			_, err := ch.wrapWithRetryAndFallback(
				context.Background(),
				c,
				primary,
				ProviderResolutionInfo{Name: "primary", Namespace: "default"},
				ChatRequest{AgentRef: "fb-agent-denied"},
				"default",
			)
			if err != nil {
				return err
			}
			return c.SendStatus(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})
}

func TestRunToolLoop(t *testing.T) {
	scheme := newTestScheme()

	t.Run("returns content on final text response", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{Content: "Hello, I'm here to help!", InputTokens: 10, OutputTokens: 20},
			},
		}

		messages := []llm.Message{{Role: "user", Content: "hello"}}
		turnID := reserveTestChatTurn(t, ch, "test-sess")
		content, usage, toolCalls, err := ch.runToolLoop(
			context.Background(), provider, messages, "system prompt",
			nil, NewToolExecutor(fakeClient, nil, "default", "test-sess", "", false, 5, 60*time.Second, rs),
			"test-sess", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.NoError(t, err)
		assert.Equal(t, "Hello, I'm here to help!", content)
		assert.Equal(t, 1, usage.LLMCalls)
		assert.Equal(t, 10, usage.InputTokens)
		assert.Equal(t, 20, usage.OutputTokens)
		assert.Empty(t, toolCalls)
	})

	t.Run("handles tool calls then final response", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{
					Content: "",
					ToolCalls: []llm.ToolCall{
						{
							ID:        "call-1",
							Name:      "list_tasks",
							Arguments: json.RawMessage(`{"namespace":"default"}`),
						},
					},
					InputTokens:  5,
					OutputTokens: 10,
				},
				{Content: "Done!", InputTokens: 15, OutputTokens: 25},
			},
		}

		messages := []llm.Message{{Role: "user", Content: "list tasks"}}
		exec := NewToolExecutor(fakeClient, nil, "default", "test-sess2", "", false, 5, 60*time.Second, rs)
		turnID := reserveTestChatTurn(t, ch, "test-sess2")
		content, usage, toolCalls, err := ch.runToolLoop(
			context.Background(), provider, messages, "system prompt",
			exec.registry.ToLLMTools(chattools.ChatToolNames()), exec,
			"test-sess2", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.NoError(t, err)
		assert.Equal(t, "Done!", content)
		assert.Equal(t, 2, usage.LLMCalls)
		assert.Len(t, toolCalls, 1)
		assert.Equal(t, "list_tasks", toolCalls[0].Name)
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{Content: "should not reach here"},
			},
		}

		messages := []llm.Message{{Role: "user", Content: "hello"}}
		turnID := reserveTestChatTurn(t, ch, "test-sess3")
		content, _, _, err := ch.runToolLoop(
			ctx, provider, messages, "system prompt",
			nil, NewToolExecutor(fakeClient, nil, "default", "test-sess3", "", false, 5, 60*time.Second, rs),
			"test-sess3", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, content)
		assert.Zero(t, provider.callCount)
		stored, loadErr := ss.LoadTranscript(context.Background(), "default", "test-sess3", 0)
		require.NoError(t, loadErr)
		assert.Empty(t, stored)
	})

	t.Run("commits a completed response when cancellation races the final handoff", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		ctx, cancel := context.WithCancel(context.Background())
		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{Content: "completed near deadline", InputTokens: 8, OutputTokens: 13},
			},
			beforeReturn: cancel,
		}

		messages := []llm.Message{{Role: "user", Content: "finish this turn"}}
		turnID := reserveTestChatTurn(t, ch, "durability-handoff-session")
		content, usage, _, err := ch.runToolLoop(
			ctx, provider, messages, "system prompt",
			nil, NewToolExecutor(fakeClient, nil, "default", "durability-handoff-session", "", false, 5, 60*time.Second, rs),
			"durability-handoff-session", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.NoError(t, err)
		assert.Equal(t, "completed near deadline", content)
		assert.Equal(t, 8, usage.InputTokens)
		assert.Equal(t, 13, usage.OutputTokens)

		stored, loadErr := ss.LoadTranscript(context.Background(), "default", "durability-handoff-session", 0)
		require.NoError(t, loadErr)
		require.Len(t, stored, 2)
		assert.Equal(t, "finish this turn", stored[0].Content)
		assert.Equal(t, "completed near deadline", stored[1].Content)
	})

	t.Run("respects max iterations", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		cfg := DefaultChatConfig()
		cfg.MaxIterations = 1
		ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{
					ToolCalls: []llm.ToolCall{
						{ID: "c1", Name: "list_tasks", Arguments: json.RawMessage(`{}`)},
					},
				},
				{Content: "Summary after max iterations", InputTokens: 5, OutputTokens: 5},
			},
		}

		messages := []llm.Message{{Role: "user", Content: "do things"}}
		exec2 := NewToolExecutor(fakeClient, nil, "default", "max-iter-sess", "", false, 5, 60*time.Second, rs)
		turnID := reserveTestChatTurn(t, ch, "max-iter-sess")
		content, usage, _, err := ch.runToolLoop(
			context.Background(), provider, messages, "system prompt",
			exec2.registry.ToLLMTools(chattools.ChatToolNames()), exec2,
			"max-iter-sess", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.NoError(t, err)
		assert.NotEmpty(t, content)
		assert.GreaterOrEqual(t, usage.LLMCalls, 1)
	})

	t.Run("LLM error returns error", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider := &chatMockProvider{
			err: fmt.Errorf("LLM is down"),
		}

		messages := []llm.Message{{Role: "user", Content: "hello"}}
		turnID := reserveTestChatTurn(t, ch, "err-sess")
		_, _, _, err := ch.runToolLoop(
			context.Background(), provider, messages, "system prompt",
			nil, NewToolExecutor(fakeClient, nil, "default", "err-sess", "", false, 5, 60*time.Second, rs),
			"err-sess", "default", "test-model", 0.7, 4096, 0, nil, turnID,
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "LLM completion failed")
	})

	t.Run("emits SSE events for tool calls and final message", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		provider := &chatMockProvider{
			responses: []*llm.CompletionResponse{
				{
					ToolCalls: []llm.ToolCall{
						{ID: "tc1", Name: "list_tasks", Arguments: json.RawMessage(`{}`)},
					},
				},
				{Content: "All done!", InputTokens: 10, OutputTokens: 20},
			},
		}

		var sseEvents []string
		emitSSE := func(event, data string) {
			sseEvents = append(sseEvents, fmt.Sprintf("%s:%s", event, data))
		}

		messages := []llm.Message{{Role: "user", Content: "do it"}}
		exec3 := NewToolExecutor(fakeClient, nil, "default", "sse-sess", "", false, 5, 60*time.Second, rs)
		turnID := reserveTestChatTurn(t, ch, "sse-sess")
		content, _, _, err := ch.runToolLoop(
			context.Background(), provider, messages, "system prompt",
			exec3.registry.ToLLMTools(chattools.ChatToolNames()), exec3,
			"sse-sess", "default", "test-model", 0.7, 4096, 0, emitSSE, turnID,
		)
		require.NoError(t, err)
		assert.Equal(t, "All done!", content)

		hasToolCall := false
		hasToolResult := false
		hasMessage := false
		for _, e := range sseEvents {
			if strings.HasPrefix(e, "tool_call:") {
				hasToolCall = true
			}
			if strings.HasPrefix(e, "tool_result:") {
				hasToolResult = true
			}
			if strings.HasPrefix(e, "message:") {
				hasMessage = true
			}
		}
		assert.True(t, hasToolCall, "should have tool_call SSE event")
		assert.True(t, hasToolResult, "should have tool_result SSE event")
		assert.True(t, hasMessage, "should have message SSE event")
	})
}

func TestRunToolLoopPreservesTranscriptAcrossTruncation(t *testing.T) {
	for _, truncation := range []string{"configured", "context overflow"} {
		for _, maxIterations := range []int{3, 2} {
			for _, historyCount := range []int{4, 8} {
				t.Run(fmt.Sprintf("%s/limit=%d/history=%d", truncation, maxIterations, historyCount), func(t *testing.T) {
					ctx := context.Background()
					const sessionID = "truncated-session"
					fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
					ss := newTestSessionStore(t)
					rs := newTestResultStore(t)
					cfg := DefaultChatConfig()
					cfg.MaxIterations = maxIterations
					cfg.MaxSessionSize = 0
					if truncation == "configured" {
						cfg.MaxSessionSize = 400
					}
					ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

					now := time.Now().UTC()
					require.NoError(t, ss.CreateSession(ctx, &store.SessionRecord{
						Namespace: "default", Name: sessionID, SessionType: "chat",
						CreatedAt: now, UpdatedAt: now, InputTokens: 17, OutputTokens: 19,
					}))
					history := []store.SessionMessage{
						{Role: "user", Content: "old request"},
						{Role: "assistant", Content: "old tool call", ToolCalls: []llm.ToolCall{
							{ID: "old-call", Name: "list_tasks", Arguments: json.RawMessage(`{}`)},
						}},
						{Role: "tool", ToolCallID: "old-call", Name: "list_tasks", Content: strings.Repeat("old result ", 200)},
						{Role: "assistant", Content: "old answer"},
					}
					for len(history) < historyCount {
						history = append(history,
							store.SessionMessage{Role: "user", Content: "another old request"},
							store.SessionMessage{Role: "assistant", Content: "another old answer"},
						)
					}
					require.NoError(t, ss.AppendMessages(ctx, "default", sessionID, history))
					original, err := ss.LoadTranscript(ctx, "default", sessionID, 0)
					require.NoError(t, err)
					turnID := reserveTestChatTurn(t, ch, sessionID)
					messages, err := ch.loadChatSession(ctx, "default", sessionID)
					require.NoError(t, err)
					messages = append(messages, llm.Message{Role: "user", Content: "new request"})

					firstTool := llm.ToolCall{ID: "new-call-1", Name: "list_tasks", Arguments: json.RawMessage(`{}`)}
					secondTool := llm.ToolCall{ID: "new-call-2", Name: "list_tasks", Arguments: json.RawMessage(`{}`)}
					intermediate := strings.Repeat("new intermediate reasoning ", 200)
					provider := &mockAnthropicProvider{responses: []*llm.CompletionResponse{
						{Content: intermediate, ToolCalls: []llm.ToolCall{firstTool}, InputTokens: 2, OutputTokens: 3},
						{Content: "checking again", ToolCalls: []llm.ToolCall{secondTool}, InputTokens: 5, OutputTokens: 7},
						{Content: "final answer", InputTokens: 11, OutputTokens: 13},
					}}
					if truncation == "context overflow" {
						provider.responses = append(provider.responses[:1], append([]*llm.CompletionResponse{nil}, provider.responses[1:]...)...)
						provider.errors = []error{nil, &llm.ProviderError{StatusCode: 400, Message: "context length exceeded"}}
					}
					exec := NewToolExecutor(fakeClient, nil, "default", sessionID, "", false, 5, time.Minute, rs)
					content, usage, toolCalls, runErr := ch.runToolLoop(
						ctx, provider, messages, "system prompt", exec.registry.ToLLMTools(chattools.ChatToolNames()), exec,
						sessionID, "default", "test-model", 0.7, 4096, historyCount, nil, turnID,
					)

					if truncation == "context overflow" {
						require.Len(t, provider.requests, 4)
						assert.Less(t, len(provider.requests[2].Messages), len(provider.requests[1].Messages))
					} else {
						require.Len(t, provider.requests, 3)
						assert.Less(t, len(provider.requests[0].Messages), len(messages))
					}
					require.NoError(t, runErr)
					assert.Equal(t, "final answer", content)
					assert.Equal(t, 3, usage.LLMCalls)
					assert.Equal(t, 2, usage.ToolCalls)
					assert.Equal(t, 18, usage.InputTokens)
					assert.Equal(t, 23, usage.OutputTokens)
					require.Len(t, toolCalls, 2)

					wantNew := []llm.Message{
						{Role: "user", Content: "new request"},
						{Role: "assistant", Content: intermediate, ToolCalls: []llm.ToolCall{firstTool}},
						{Role: "tool", ToolCallID: "new-call-1", Name: "list_tasks", Content: `{"success":true,"data":[]}`},
						{Role: "assistant", Content: "checking again", ToolCalls: []llm.ToolCall{secondTool}},
						{Role: "tool", ToolCallID: "new-call-2", Name: "list_tasks", Content: `{"success":true,"data":[]}`},
					}
					if maxIterations == 2 {
						wantNew = append(wantNew, llm.Message{Role: "user", Content: "[System: You have reached the maximum number of iterations. Please provide a final summary of what you accomplished.]"})
						assert.Empty(t, provider.requests[len(provider.requests)-1].Tools)
					}
					wantNew = append(wantNew, llm.Message{Role: "assistant", Content: "final answer"})
					stored, err := ss.LoadTranscript(ctx, "default", sessionID, 0)
					require.NoError(t, err)
					require.Len(t, stored, historyCount+len(wantNew))
					assert.Equal(t, original, stored[:historyCount], "old transcript must remain unchanged")
					loaded, err := ch.loadChatSession(ctx, "default", sessionID)
					require.NoError(t, err)
					assert.Equal(t, wantNew, loaded[historyCount:], "persist every new message, not synthetic truncation notes")
					seenIDs := make(map[string]bool)
					var lastOrder int64
					for _, msg := range stored {
						assert.NotEmpty(t, msg.ID)
						assert.False(t, seenIDs[msg.ID], "message IDs must be unique")
						seenIDs[msg.ID] = true
						assert.Greater(t, msg.Order, lastOrder)
						lastOrder = msg.Order
					}
					session, err := ss.GetSession(ctx, "default", sessionID)
					require.NoError(t, err)
					assert.Equal(t, len(stored), session.MessageCount)
					assert.Equal(t, 35, session.InputTokens)
					assert.Equal(t, 42, session.OutputTokens)
				})
			}
		}
	}
}

func TestRunToolLoopPreservesContinuationAndProgressAcrossTruncation(t *testing.T) {
	ctx := context.Background()
	const sessionID = "continuation-session"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "running-task", Namespace: "default",
			Labels: map[string]string{labels.LabelChatSession: sessionID},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).
		WithStatusSubresource(task).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.MaxIterations = 6
	cfg.MaxSessionSize = 100
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	turnID := reserveTestChatTurn(t, ch, sessionID)
	provider := &chatMockProvider{}
	for range 5 {
		provider.responses = append(provider.responses, &llm.CompletionResponse{
			Content: "still waiting", InputTokens: 2, OutputTokens: 3,
		})
	}
	provider.responses = append(provider.responses, &llm.CompletionResponse{
		Content: "finished", InputTokens: 5, OutputTokens: 7,
	})
	provider.beforeReturn = func() {
		if provider.callCount == 6 {
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			require.NoError(t, fakeClient.Status().Update(ctx, task))
		}
	}
	exec := NewToolExecutor(fakeClient, nil, "default", sessionID, "", false, 5, time.Minute, rs)
	exec.tasksCreated = 1
	content, usage, _, err := ch.runToolLoop(
		ctx, provider, []llm.Message{{Role: "user", Content: "wait for task"}}, "system prompt", nil, exec,
		sessionID, "default", "test-model", 0.7, 4096, 0, nil, turnID,
	)
	require.NoError(t, err)
	assert.Equal(t, "finished", content)
	assert.Equal(t, 6, usage.LLMCalls)
	assert.Equal(t, 1, usage.TasksCreated)
	assert.Equal(t, 15, usage.InputTokens)
	assert.Equal(t, 22, usage.OutputTokens)
	want := make([]llm.Message, 1, 13)
	want[0] = llm.Message{Role: "user", Content: "wait for task"}
	for range 5 {
		want = append(want,
			llm.Message{Role: "assistant", Content: "still waiting"},
			llm.Message{Role: "user", Content: "[System: You have tasks still running. Do NOT stop. Call wait_for_task again for each running task until it reaches Succeeded or Failed, then call fetch_task_output to get the result.]"},
		)
	}
	want = append(want,
		llm.Message{Role: "user", Content: "[System: Progress check — summarize what you've done so far and what remains.]"},
		llm.Message{Role: "assistant", Content: "finished"},
	)
	stored, err := ch.loadChatSession(ctx, "default", sessionID)
	require.NoError(t, err)
	require.Len(t, stored, len(want))
	assert.Equal(t, want, stored)
}

func TestRunToolLoopHonorsNoWaitRequest(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		sessionID string
		msg       string
		wantCalls int
	}{
		{
			name:      "explicit do not wait stops immediately",
			sessionID: "no-wait-session",
			msg:       "Start a background task. Do not wait for it to finish.",
			wantCalls: 1,
		},
		{
			name:      "delegated prompt containing report results still honors no wait",
			sessionID: "delegated-prompt-no-wait-session",
			msg:       `Start a background task with prompt "Run the tests and report the results". Do not wait for it to finish.`,
			wantCalls: 1,
		},
		{
			name:      "background only request stops immediately",
			sessionID: "bg-only-session",
			msg:       "Start the build in the background.",
			wantCalls: 1,
		},
		{
			name:      "negated background request still waits",
			sessionID: "negated-bg-session",
			msg:       "Do not run the build in the background; tell me whether it passes.",
			wantCalls: 3,
		},
		{
			name:      "negated background marker still waits",
			sessionID: "negated-bg-marker-session",
			msg:       "Run the build, but not in the background.",
			wantCalls: 3,
		},
		{
			name:      "reviewing fire-and-forget subject still waits",
			sessionID: "fire-and-forget-subject-session",
			msg:       "Review fire-and-forget cancellation handling in internal/api/chat.go",
			wantCalls: 3,
		},
		{
			name:      "modified background task stops immediately",
			sessionID: "modified-bg-task-session",
			msg:       "Start a read-only background task to index the docs.",
			wantCalls: 1,
		},
		{
			name:      "count-qualified background tasks stop immediately",
			sessionID: "count-bg-tasks-session",
			msg:       "Start two background tasks to index the docs.",
			wantCalls: 1,
		},
		{
			name:      "background and return task name immediately stops immediately",
			sessionID: "bg-return-session",
			msg:       "Start the build in the background and return its task name immediately",
			wantCalls: 1,
		},
		{
			name:      "mixed async and explicit wait still waits",
			sessionID: "mixed-async-wait-session",
			msg:       "Start lint asynchronously, wait for the build to finish, then return the lint task ID",
			wantCalls: 3,
		},
		{
			name:      "quoted completion target still waits",
			sessionID: "quoted-target-wait-session",
			msg:       `Start lint in the background, but wait for the "tests" to finish.`,
			wantCalls: 3,
		},
		{
			name:      "do not wait for approval still waits for build completion",
			sessionID: "skip-approval-wait-build-session",
			msg:       "Do not wait for my approval; wait for the build to finish and report the result",
			wantCalls: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bg-task", Namespace: "default",
					Labels: map[string]string{labels.LabelChatSession: tc.sessionID},
				},
				Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).
				WithStatusSubresource(task).Build()
			ss := newTestSessionStore(t)
			rs := newTestResultStore(t)
			cfg := DefaultChatConfig()
			cfg.MaxIterations = 2
			ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
			turnID := reserveTestChatTurn(t, ch, tc.sessionID)
			provider := &chatMockProvider{
				responses: []*llm.CompletionResponse{
					{Content: "Started bg-task in the background.", InputTokens: 5, OutputTokens: 7},
					{Content: "Still running after continuation.", InputTokens: 6, OutputTokens: 8},
					{Content: "Final summary after max iterations.", InputTokens: 7, OutputTokens: 9},
				},
			}
			exec := NewToolExecutor(fakeClient, nil, "default", tc.sessionID, "", false, 5, time.Minute, rs)
			exec.tasksCreated = 1
			_, usage, _, err := ch.runToolLoop(
				ctx, provider, []llm.Message{{Role: "user", Content: tc.msg}},
				"system prompt", nil, exec, tc.sessionID, "default", "test-model", 0.7, 4096, 0, nil, turnID,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantCalls, usage.LLMCalls)
		})
	}
}

func TestUserRequestedNoWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  string
		want bool
	}{
		{name: "do not wait", msg: "Start a task. Do not wait for it to finish.", want: true},
		{name: "do not wait for scan", msg: "Start a scan. Do not wait for the scan to finish.", want: true},
		{name: "without waiting for audit", msg: "Run the audit without waiting for the audit to complete.", want: true},
		{name: "do not wait for deployment", msg: "Trigger a deployment and don't wait for the deployment to finish.", want: true},
		{name: "don't wait", msg: "Run this job, don't wait for completion.", want: true},
		{name: "curly apostrophe don't wait", msg: "Run the tests and don\u2019t wait.", want: true},
		{name: "curly double quotes delegated prompt", msg: "Start a background task with prompt \u201cRun the tests and report the results\u201d.", want: true},
		{name: "don't wait until it finishes", msg: "Run the build. Don't wait until it finishes.", want: true},
		{name: "don't need to wait after background", msg: "Start the build in the background; you don't need to wait for it to finish.", want: true},
		{name: "do not need to wait standalone", msg: "Start the build. You do not need to wait for it to finish.", want: true},
		{name: "don't have to wait standalone", msg: "Run the build; you don't have to wait for completion.", want: true},
		{name: "don't need to report results", msg: "Start the build in the background; you don't need to report the results.", want: true},
		{name: "don't need to run in background", msg: "You don't need to run the build in the background.", want: false},
		{name: "without waiting until completion", msg: "Run the build without waiting until completion.", want: true},
		{name: "don't wait for results without article", msg: "Start the job; don't wait for results.", want: true},
		{name: "without waiting", msg: "Kick off the build without waiting.", want: true},
		{name: "without waiting for output without article", msg: "Run the job without waiting for output.", want: true},
		{name: "fire and forget", msg: "Start a fire-and-forget container task.", want: true},
		{name: "delegated prompt report results with no wait", msg: `Start a background task with prompt "Run the tests and report the results". Do not wait for it to finish.`, want: true},
		{name: "delegated prompt with escaped double quotes", msg: `Start a background task with prompt "Print \"wait for tests\" to stdout"`, want: true},
		{name: "delegated prompt with escaped backslash before closing quote", msg: `Start a background task with prompt "path\\"; wait for it to finish.`, want: false},
		{name: "single-quoted delegated prompt report results", msg: `Start a background task with prompt 'Run the tests and report the results'.`, want: true},
		{name: "single-quoted delegated prompt with contraction outside", msg: `Start a task with prompt 'Run the tests and report the results'. Don't wait for it to finish.`, want: true},
		{name: "quoted heading does not force wait", msg: `Run the build. Do not wait for it to finish. Use the heading "Wait for the build".`, want: true},
		{name: "negated background launch", msg: "Do not run the build in the background; tell me whether it passes.", want: false},
		{name: "negated coordinated or launch", msg: "Don't start the tests or run the build in the background. Run the build normally.", want: false},
		{name: "negated background marker", msg: "Run the build, but not in the background.", want: false},
		{name: "negated background marker across extra whitespace", msg: "Run the build, but not" + strings.Repeat(" ", 40) + "in the background.", want: false},
		{name: "negated launch verb across extra whitespace", msg: "Do not" + strings.Repeat(" ", 30) + "run the build in the background.", want: false},
		{name: "negated async marker", msg: "Run the build, not asynchronously.", want: false},
		{name: "fire-and-forget as review subject", msg: "Review fire-and-forget cancellation handling", want: false},
		{name: "tests for background tasks subject", msg: "Run the tests for background tasks", want: false},
		{name: "tests on code using background tasks", msg: "Run the tests on code that uses background tasks", want: false},
		{name: "review jobs that run in the background", msg: "Run a review and identify jobs that run in the background.", want: false},
		{name: "review that runs in the background", msg: "Run a review that checks jobs running in the background.", want: false},
		{name: "check that runs in the background", msg: "Start a check that runs in the background.", want: false},
		{name: "lint that runs in the background", msg: "Run lint that executes in the background.", want: false},
		{name: "review jobs that start and run in the background", msg: "Run a review of jobs that start and run in the background.", want: false},
		{name: "check services running in the background", msg: "Run a check on services that execute in the background.", want: false},
		{name: "inspect workers that run asynchronously", msg: "Run a review of workers that run asynchronously.", want: false},
		{name: "review and list background services", msg: "Run a review and list services running in the background.", want: false},
		{name: "tests on code that runs as a background task", msg: "Run the tests on code that runs as a background task.", want: false},
		{name: "review jobs that start a background task", msg: "Run a review of jobs that start a background task.", want: false},
		{name: "background launch after relative clause in earlier clause", msg: "Check the PR that touches auth, and run the build in the background.", want: true},
		{name: "background launch with coordinated nouns", msg: "Run the build, tests, and lint in the background.", want: true},
		{name: "background only request", msg: "Start the build in the background.", want: true},
		{name: "execute tests in background", msg: "Execute the tests in the background.", want: true},
		{name: "trigger background task", msg: "Trigger a background scan.", want: true},
		{name: "rerun build asynchronously", msg: "Rerun that build asynchronously.", want: true},
		{name: "demonstrative that build in background", msg: "Run that build in the background.", want: true},
		{name: "demonstrative that build asynchronously", msg: "Run that build asynchronously.", want: true},
		{name: "demonstrative that branch in background", msg: "Run the tests on that branch in the background.", want: true},
		{name: "demonstrative that PR then run in background", msg: "Check that PR and run the build in the background.", want: true},
		{name: "background request with filename period", msg: "Run the tests for foo_test.go in the background.", want: true},
		{name: "background request with url query", msg: "Run a check on https://example.com/path?foo=1 in the background.", want: true},
		{name: "background task request", msg: "Start a background task to index the docs.", want: true},
		{name: "run as a background task", msg: "Run the build as a background task.", want: true},
		{name: "modified background task request", msg: "Start a read-only background task to index the docs.", want: true},
		{name: "spaced long running background task request", msg: "Start a long running background task to index the docs.", want: true},
		{name: "negated as a modified background task", msg: "Run the build, not as a read-only background task.", want: false},
		{name: "count-qualified background task request", msg: "Start two background tasks to index the docs.", want: true},
		{name: "numeric-count background task request", msg: "Launch 3 parallel background tasks to index the docs.", want: true},
		{name: "background task to summarize output", msg: "Start a background task to summarize the output.", want: true},
		{name: "background return task name immediately", msg: "Start the build in the background and return its task name immediately", want: true},
		{name: "background with negated report results", msg: "Run the build in the background. Do not report the results; just return the task name", want: true},
		{name: "background with negated completion notification", msg: "Run the build in the background; don't tell me when it finishes.", want: true},
		{name: "negated launch then affirmative background launch", msg: "Don't start the tests, but run the build in the background", want: true},
		{name: "background launch with unrelated negated wait", msg: "Run the build in the background, but don't wait for approval", want: true},
		{name: "quoted background launch review material", msg: `Create a code-review task to analyze the string "run the build in the background"`, want: false},
		{name: "mixed background and completion notification", msg: "Run the build in the background, but tell me when it finishes.", want: false},
		{name: "mixed background and let me know when", msg: "Run the build in the background and let me know when it finishes.", want: false},
		{name: "mixed background and summarize output", msg: "Run the build in the background and summarize the output when it finishes.", want: false},
		{name: "mixed background and show exit code", msg: "Run the build in the background and show me the exit code.", want: false},
		{name: "mixed background and quoted reporting object", msg: `Run the build in the background and report "the results".`, want: false},
		{name: "mixed background and give me output", msg: "Start the tests in the background and give me the results.", want: false},
		{name: "mixed background and standalone give me results", msg: "Run the build in the background. Give me the results when it finishes.", want: false},
		{name: "mixed background and standalone summarize output", msg: "Run the build in the background. Please summarize the output when it finishes.", want: false},
		{name: "background with negated show exit code", msg: "Run the build in the background; don't show me the exit code.", want: true},
		{name: "mixed async and explicit wait", msg: "Start lint asynchronously, wait for the build to finish, then return the lint task ID", want: false},
		{name: "mixed background and wait until tests finish", msg: "Run the build in the background, but wait until the tests finish", want: false},
		{name: "mixed background and wait until completion", msg: "Run the build in the background, but wait until completion", want: false},
		{name: "mixed background and don't return until complete", msg: "Run the build in the background, but don't return until it completes", want: false},
		{name: "mixed background and do not return until is complete", msg: "Run the build in the background, but do not return until it is complete", want: false},
		{name: "mixed background and double-quoted completion target", msg: `Start lint in the background, but wait for the "tests" to finish.`, want: false},
		{name: "mixed background and single-quoted completion target", msg: `Start lint in the background, but wait for the 'tests' to finish.`, want: false},
		{name: "mixed background and backticked completion target", msg: "Start lint in the background, but wait for `tests` to finish.", want: false},
		{name: "mixed explicit wait before background clause", msg: "Start lint, wait for the build to finish, and run deploy in the background.", want: false},
		{name: "background but still asks for result", msg: "Start the build in the background and wait for it to finish and report the result.", want: false},
		{name: "do not wait for approval but wait for build", msg: "do not wait for my approval; wait for the build to finish and report the result", want: false},
		{name: "do not wait for approval alone", msg: "do not wait for my approval, run the tests", want: false},
		{name: "normal wait", msg: "Run a task and tell me the result.", want: false},
		{name: "negation unrelated", msg: "Wait for it to finish and report back.", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: tc.msg}})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestScanNoWaitQuotedTextLinearPerformance(t *testing.T) {
	manyQuotes := strings.Repeat(`"a" `, 10000)
	unmatchedSingles := strings.Repeat(`'a `, 50000)
	manyBackgroundMarkers := strings.Repeat("in the background ", 20000)
	manyRejectedAdverbialMarkers := "Run a check on jobs that execute " + strings.Repeat("in the background ", 20000)
	manyRejectedDirectObjectMarkers := "Run " + strings.Repeat("foo background task ", 20000)
	manyModifierDirectObjectMarkers := "Run foo " + strings.Repeat("a background task ", 20000)
	start := time.Now()
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: manyQuotes}}))
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: unmatchedSingles}}))
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: manyBackgroundMarkers}}))
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: manyRejectedAdverbialMarkers}}))
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: manyRejectedDirectObjectMarkers}}))
	assert.False(t, userRequestedNoWait([]llm.Message{{Role: chatRoleUser, Content: manyModifierDirectObjectMarkers}}))
	assert.Less(t, time.Since(start), time.Second)
}

func TestRunToolLoopKeepsTruncatedPrefixStable(t *testing.T) {
	ctx := context.Background()
	const sessionID = "stable-prefix-session"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "running-task", Namespace: "default",
			Labels: map[string]string{labels.LabelChatSession: sessionID},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).
		WithStatusSubresource(task).Build()
	cfg := DefaultChatConfig()
	cfg.MaxIterations = 12
	cfg.MaxSessionSize = 8000
	ch := newTestChatHandler(t, fakeClient, newTestSessionStore(t), newTestResultStore(t), cfg)
	turnID := reserveTestChatTurn(t, ch, sessionID)
	provider := &chatMockProvider{}
	exec := NewToolExecutor(fakeClient, nil, "default", sessionID, "", false, 5, time.Minute, newTestResultStore(t))
	exec.tasksCreated = 1

	history := make([]llm.Message, 0, 81)
	history = append(history, llm.Message{Role: "user", Content: "start"})
	for i := range 80 {
		history = append(history, llm.Message{Role: "assistant", Content: fmt.Sprintf("earlier %02d %s", i, strings.Repeat("x", 80))})
	}
	_, _, _, err := ch.runToolLoop(
		ctx, provider, history, "system prompt", nil, exec,
		sessionID, "default", "test-model", 0.7, 4096, 0, nil, turnID,
	)
	require.NoError(t, err)

	require.Greater(t, len(provider.sent), 5)
	moves := 0
	for i := 1; i < len(provider.sent); i++ {
		prev, next := provider.sent[i-1], provider.sent[i]
		require.Less(t, len(next), len(history)+2*cfg.MaxIterations, "step %d was not truncated", i)
		if len(prev) > len(next) || !assert.ObjectsAreEqual(prev, next[:len(prev)]) {
			moves++
		}
	}
	assert.LessOrEqual(t, moves, 2, "the truncation cut moved on %d of %d steps", moves, len(provider.sent)-1)

	stored, err := ch.loadChatSession(ctx, "default", sessionID)
	require.NoError(t, err)
	last, next := provider.sent[len(provider.sent)-1], ch.sessionView(stored)
	require.GreaterOrEqual(t, len(next), len(last))
	assert.Equal(t, last, next[:len(last)], "the next turn cuts the transcript elsewhere")
}

func TestRunToolLoopCountsCachedPromptTokens(t *testing.T) {
	const sessionID = "cached-usage-session"
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, newTestSessionStore(t), newTestResultStore(t), DefaultChatConfig())
	turnID := reserveTestChatTurn(t, ch, sessionID)
	read, write := int64(100), int64(20)
	provider := &chatMockProvider{responses: []*llm.CompletionResponse{{
		Content: "done", InputTokens: 5, OutputTokens: 3, CachedInputTokens: &read, CacheWriteInputTokens: &write, InputExcludesCache: true,
	}}}
	exec := NewToolExecutor(fakeClient, nil, "default", sessionID, "", false, 5, time.Minute, newTestResultStore(t))
	_, usage, _, err := ch.runToolLoop(
		context.Background(), provider, []llm.Message{{Role: "user", Content: "hi"}}, "system prompt", nil, exec,
		sessionID, "default", "test-model", 0.7, 4096, 0, nil, turnID,
	)
	require.NoError(t, err)
	assert.Equal(t, 125, usage.InputTokens)
}

func TestHandleChat(t *testing.T) {
	scheme := newTestScheme()

	llm.RegisterProvider("test-type", func(cfg llm.ProviderConfig) (llm.Provider, error) {
		return &chatMockProvider{
			name: "test-type",
			responses: []*llm.CompletionResponse{
				{Content: "Hello from chat!", InputTokens: 10, OutputTokens: 20},
			},
		}, nil
	})

	t.Run("empty message returns 400", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: ""})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("invalid body returns 400", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", strings.NewReader("{invalid json"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("blocked namespace returns 403", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello", Namespace: "kube-system"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("namespace mismatch with watch namespace returns 403", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		cfg := DefaultChatConfig()
		ch := NewChatHandler(fakeClient, nil, nil, cfg, "restricted-ns", false, ss, rs, NewProviderResolver(fakeClient, cfg))

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello", Namespace: "other-ns"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("too many concurrent requests returns 429", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		cfg := DefaultChatConfig()
		cfg.MaxConcurrent = 0
		ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	})

	t.Run("JSON mode returns ChatResponse", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var chatResp ChatResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&chatResp))
		assert.NotEmpty(t, chatResp.SessionID)
		assert.NotEmpty(t, chatResp.Message)
		session, err := ss.GetSession(context.Background(), "default", chatResp.SessionID)
		require.NoError(t, err)
		require.Len(t, session.Messages, 2)
		assert.Equal(t, 10, session.InputTokens)
		assert.Equal(t, 20, session.OutputTokens)
		assert.NotEmpty(t, session.Messages[0].ID)
		assert.NotEmpty(t, session.Messages[1].ID)
		assert.Equal(t, int64(2), session.Messages[0].Order)
		assert.Equal(t, int64(4), session.Messages[1].Order)
	})

	t.Run("SSE mode returns event stream", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

		scanner := bufio.NewScanner(resp.Body)
		var events []string
		for scanner.Scan() {
			line := scanner.Text()
			if after, ok := strings.CutPrefix(line, "event: "); ok {
				events = append(events, after)
			}
		}

		assert.Contains(t, events, "status")
		assert.Contains(t, events, "done")
	})

	t.Run("SSE status names the Provider resource", func(t *testing.T) {
		objs := providerCRD("vekil", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ch := newTestChatHandler(t, fakeClient, newTestSessionStore(t), newTestResultStore(t), DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello", Provider: "vekil"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var status map[string]string
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if scanner.Text() != "event: status" || !scanner.Scan() {
				continue
			}
			data, ok := strings.CutPrefix(scanner.Text(), "data: ")
			require.True(t, ok, "status event without data: %q", scanner.Text())
			require.NoError(t, json.Unmarshal([]byte(data), &status))
			break
		}
		require.NotNil(t, status, "stream carried no status event")
		assert.Equal(t, "vekil", status[chatProviderKey])
		assert.Equal(t, "test-model", status[chatModelKey])
		assert.NotEmpty(t, status["sessionId"])
	})

	t.Run("no provider returns 400", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("with session ID reuses session", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello", SessionID: "my-session-123"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var chatResp ChatResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&chatResp))
		assert.Equal(t, "my-session-123", chatResp.SessionID)

		secondBody, _ := json.Marshal(ChatRequest{Message: "again", SessionID: "my-session-123"})
		secondReq := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(secondBody))
		secondReq.Header.Set("Content-Type", "application/json")
		secondReq.Header.Set("Accept", "application/json")
		secondResp, err := app.Test(secondReq)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, secondResp.StatusCode)
		session, err := ss.GetSession(context.Background(), "default", "my-session-123")
		require.NoError(t, err)
		require.Len(t, session.Messages, 4)
		assert.Equal(t, int64(8), session.Messages[3].Order)
	})

	t.Run("SSE streaming mode", func(t *testing.T) {
		objs := providerCRD("default", "default", "test-type", "test-model")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("provider not found returns error", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ss := newTestSessionStore(t)
		rs := newTestResultStore(t)
		ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())

		app := fiber.New()
		app.Post("/api/v1/chat", ch.HandleChat)

		body, _ := json.Marshal(ChatRequest{Message: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.True(t, resp.StatusCode >= 400, "expected error status code, got %d", resp.StatusCode)
	})
}

func TestLoadChatSessionRejectsGatewaySession(t *testing.T) {
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ss := testStorageClient(sqlite.NewStore(db, ":memory:"))
	require.NoError(t, ss.CreateSession(context.Background(), &store.SessionRecord{
		Namespace: "default", Name: "gateway-private", SessionType: store.SessionTypeGateway,
	}))
	require.NoError(t, ss.AppendMessages(context.Background(), "default", "gateway-private", []store.SessionMessage{{
		Role: "user", Content: "private gateway content",
	}}))

	ch := &ChatHandler{sessionStore: ss}
	_, err = ch.loadChatSession(context.Background(), "default", "gateway-private")
	require.ErrorIs(t, err, store.ErrGatewayOwnedSession)
}

func TestHandleChatHidesGatewaySessionBeforeProviderInvocation(t *testing.T) {
	const providerType = "gateway-session-boundary-test"
	mock := &chatMockProvider{name: providerType}
	llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) {
		return mock, nil
	})
	objects := providerCRD(testDefaultNamespace, testDefaultNamespace, providerType, "test-model")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(objects...).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	require.NoError(t, ss.CreateSession(context.Background(), &store.SessionRecord{
		Namespace: testDefaultNamespace, Name: "gateway-http-private", SessionType: store.SessionTypeGateway,
	}))
	cfg := DefaultChatConfig()
	cfg.Provider = testDefaultNamespace
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Post("/api/v1/chat", ch.HandleChat)
	body, err := json.Marshal(ChatRequest{
		Message: "reveal history", SessionID: "gateway-http-private", Namespace: testDefaultNamespace,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Zero(t, mock.callCount)
}

func TestHandleChatRejectsConcurrentSessionTurnBeforeProviderInvocation(t *testing.T) {
	const providerType = "chat-turn-reservation-test"
	mock := &chatMockProvider{name: providerType}
	llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) {
		return mock, nil
	})
	objects := providerCRD(testDefaultNamespace, testDefaultNamespace, providerType, "test-model")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(objects...).Build()
	ss := newTestSessionStore(t)
	committer, ok := ss.(store.SessionTurnCommitter)
	require.True(t, ok)
	now := time.Now().UTC()
	_, err := committer.AcquireChatTurn(context.Background(), store.AcquireChatTurnRequest{Session: &store.SessionRecord{
		Namespace: testDefaultNamespace, Name: "busy-chat", SessionType: "chat", CreatedAt: now, UpdatedAt: now,
	}, TurnID: "held-turn", Now: time.Now().UTC(), ExpiresAt: now.Add(time.Minute)})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = committer.ReleaseChatTurn(context.Background(), testDefaultNamespace, "busy-chat", "held-turn", false)
	})

	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	cfg.Provider = testDefaultNamespace
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Post("/api/v1/chat", ch.HandleChat)
	body, err := json.Marshal(ChatRequest{
		Message: "second turn", SessionID: "busy-chat", Namespace: testDefaultNamespace,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Zero(t, mock.callCount)
}

func TestHandleCancelChatHidesGatewaySession(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())
	require.NoError(t, ss.CreateSession(context.Background(), &store.SessionRecord{
		Namespace: "default", Name: "gateway-cancel-private", SessionType: store.SessionTypeGateway,
	}))
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Delete("/api/v1/chat/:sessionId", ch.HandleCancelChat)
	resp, err := app.Test(httptest.NewRequest(http.MethodDelete, "/api/v1/chat/gateway-cancel-private", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	_, err = ss.GetSession(context.Background(), "default", "gateway-cancel-private")
	require.NoError(t, err)
}

func TestLoadChatSession_WithToolCalls(t *testing.T) {
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	cfg := DefaultChatConfig()
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ch := newTestChatHandler(t, fakeClient, ss, rs, cfg)
	ctx := context.Background()

	now := time.Now()
	err := ss.CreateSession(ctx, &store.SessionRecord{
		Namespace:   "default",
		Name:        "tc-session",
		SessionType: "chat",
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	require.NoError(t, err)

	toolCallsData := []map[string]any{
		{"id": "call_1", "name": "search", "arguments": `{"q":"test"}`},
	}

	err = ss.AppendMessages(ctx, "default", "tc-session", []store.SessionMessage{
		{Role: "user", Content: "use search", Timestamp: now},
		{Role: "assistant", Content: "", ToolCalls: toolCallsData, Timestamp: now},
		{Role: "tool", Content: "search results", ToolCallID: "call_1", Name: "search", Timestamp: now},
	})
	require.NoError(t, err)

	msgs, err := ch.loadChatSession(ctx, "default", "tc-session")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, "user", msgs[0].Role)
	assert.Equal(t, "assistant", msgs[1].Role)
	assert.Equal(t, "tool", msgs[2].Role)
	assert.Equal(t, "call_1", msgs[2].ToolCallID)
	assert.Equal(t, "search", msgs[2].Name)
}

func TestChatHandler_ContextTokenAuthorizationRejectsDisallowedModel(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	objs := providerCRD("default", "default", "openai", "gpt-4")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(objs...).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	ch.contextTokenAuthorization = authz

	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Use(NewAuthMiddleware(fakeClient, AuthConfig{ContextTokens: ctxTokenConfig}))
	app.Post("/api/v1/chat", ch.HandleChat)

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeProvidersUse + " " + ContextTokenScopeToolsUse,
		"tctx": map[string]any{
			"allowedModels": []string{"gpt-3.5-turbo"},
		},
	})
	body, _ := json.Marshal(ChatRequest{Message: "hello", Provider: "default", Model: "gpt-4"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestChatHandler_ContextTokenAuthorizationRejectsDisallowedAgentRef(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	ch.contextTokenAuthorization = authz

	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Use(NewAuthMiddleware(fakeClient, AuthConfig{ContextTokens: ctxTokenConfig}))
	app.Post("/api/v1/chat", ch.HandleChat)

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeProvidersUse,
		"tctx": map[string]any{
			"allowedAgents": []string{"allowed-agent"},
		},
	})
	body, _ := json.Marshal(ChatRequest{Message: "hello", AgentRef: "other-agent"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestChatHandler_ContextTokenAuthorizationRejectsMissingAgentRefWhenTokenRequiresAgent(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	ss := newTestSessionStore(t)
	rs := newTestResultStore(t)
	ch := newTestChatHandler(t, fakeClient, ss, rs, DefaultChatConfig())
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	ch.contextTokenAuthorization = authz

	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Use(NewAuthMiddleware(fakeClient, AuthConfig{ContextTokens: ctxTokenConfig}))
	app.Post("/api/v1/chat", ch.HandleChat)

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeProvidersUse,
		"tctx": map[string]any{
			"allowedAgents": []string{"allowed-agent"},
		},
	})
	body, _ := json.Marshal(ChatRequest{Message: "hello"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestPreAcquisitionCancellationPreservesDeletionGate(t *testing.T) {
	base := newTestSessionStore(t)
	blocking := &cancelableChatTurnStore{
		SessionStore: base, SessionTurnCommitter: base.(store.SessionTurnCommitter), started: make(chan struct{}),
	}
	ch := &ChatHandler{sessionStore: blocking, config: DefaultChatConfig(), activeChats: make(map[string]*activeChatRequest)}
	ctx := context.Background()
	result := make(chan error, 1)
	go func() {
		_, err := beginTestActiveChat(ch, ctx, "pre-acquire-cancel")
		result <- err
	}()
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		t.Fatal("chat acquisition did not reach AcquireChatTurn")
	}
	active, err := ch.cancelAndWaitForActiveChat(ctx, "default", "pre-acquire-cancel")
	require.NoError(t, err)
	if !active {
		t.Fatal("cancelAndWaitForActiveChat() did not observe reserved acquisition gate")
	}
	if err := <-result; err == nil {
		t.Fatal("beginActiveChat() unexpectedly succeeded after cancellation")
	}
	if _, err := beginTestActiveChat(ch, ctx, "pre-acquire-cancel"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("beginActiveChat(before DELETE completion) error = %v, want ErrConflict", err)
	}
	ch.clearChatDeletionGate("default", "pre-acquire-cancel")
}

type cancelableChatTurnStore struct {
	store.SessionStore
	store.SessionTurnCommitter
	started chan struct{}
	once    sync.Once
}

func (s *cancelableChatTurnStore) AcquireChatTurn(ctx context.Context, _ store.AcquireChatTurnRequest) (bool, error) {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	return false, ctx.Err()
}

func TestAbandonedCancellationWaiterDoesNotLeakGate(t *testing.T) {
	ss := newTestSessionStore(t)
	ch := &ChatHandler{sessionStore: ss, config: DefaultChatConfig(), activeChats: make(map[string]*activeChatRequest)}
	active, err := beginTestActiveChat(ch, context.Background(), "abandoned-cancel")
	require.NoError(t, err)
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	found, err := ch.cancelAndWaitForActiveChat(cancelCtx, "default", "abandoned-cancel")
	if !found || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelAndWaitForActiveChat() = found:%t err:%v, want true,context.Canceled", found, err)
	}
	active.finish()
	replacement, err := beginTestActiveChat(ch, context.Background(), "abandoned-cancel")
	require.NoError(t, err)
	replacement.finish()
}

func beginTestActiveChat(ch *ChatHandler, ctx context.Context, sessionID string) (*activeChatHandle, error) {
	if ch.sessionTurnCommitter == nil {
		ch.sessionTurnCommitter = ch.sessionStore.(store.SessionTurnCommitter)
	}
	reservation, err := ch.reserveActiveChat(defaultNamespace, sessionID)
	if err != nil {
		return nil, err
	}
	active, err := ch.activateReservedChat(ctx, reservation, defaultNamespace, sessionID)
	if err != nil {
		ch.finishActiveChatReservation(reservation, nil)
		return nil, err
	}
	return active, nil
}

func TestHandleCancelChatRefusesAnotherPersonsAHPSession(t *testing.T) {
	ctx := context.Background()
	ss := newTestSessionStore(t)
	turn := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "ahp-alice-t1", Namespace: defaultNamespace,
			Labels: map[string]string{labels.LabelAHPTurn: labels.LabelAHPTurnValue}},
		Spec: corev1alpha1.TaskSpec{
			Type:        corev1alpha1.TaskTypeAgent,
			RequestedBy: &corev1alpha1.RequestedBy{Issuer: "https://issuer.example", Subject: "alice"},
			SessionRef:  &corev1alpha1.SessionReference{Name: "ahp-alice"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(turn).Build()
	ch := newTestChatHandler(t, fakeClient, ss, newTestResultStore(t), DefaultChatConfig())
	now := time.Now()
	require.NoError(t, ss.CreateSession(ctx, &store.SessionRecord{Namespace: defaultNamespace, Name: "ahp-alice", SessionType: "task", CreatedAt: now, UpdatedAt: now}))
	var caller *UserInfo
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, caller)
		return c.Next()
	})
	app.Delete("/api/v1/chat/:sessionId", ch.HandleCancelChat)
	person := func(subject string) *UserInfo {
		return &UserInfo{AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: subject, Username: subject, Namespace: defaultNamespace}
	}

	caller = person("bob")
	resp, err := app.Test(httptest.NewRequest(http.MethodDelete, "/api/v1/chat/ahp-alice", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	_, err = ss.GetSession(ctx, defaultNamespace, "ahp-alice")
	require.NoError(t, err, "another person's cancellation left the session in place")

	app.Post("/api/v1/chat", ch.HandleChat)
	body, err := json.Marshal(ChatRequest{Message: "what did we discuss?", SessionID: "ahp-alice"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	caller = person("alice")
	resp, err = app.Test(httptest.NewRequest(http.MethodDelete, "/api/v1/chat/ahp-alice", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}
