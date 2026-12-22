package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	cliclient "github.com/orka-agents/orka/internal/cli/client"
	"github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	ownerRoundTripQuestion = "Which of those failures started after the deployment?"
	ownerRoundTripReply    = "Both failures started after the deployment."
	ownerRoundTripFollowUp = "Did either of them recover?"
	otherPersonalSubject   = "9000"
)

type conversationInbox struct{ *fakeTeammateInbox }

func (s conversationInbox) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	receipt, err := s.fakeTeammateInbox.AdmitTeammateInput(ctx, input)
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	receipt.EntryID = fmt.Sprintf("entry-%d", len(s.inputs))
	s.appendMessage(receipt.EntryID, input.Kind, "user", input.Text)
	return receipt, nil
}

func (s conversationInbox) appendMessage(entryID, kind, role, text string) {
	order := int64(len(s.page.Messages) + 1)
	message := storagev1.TeammateMessage{
		ID: fmt.Sprintf("message-%d", order), EntryID: entryID, Order: order, Epoch: 1, Kind: kind, Role: role, Text: text,
		CreatedAt: time.Date(2026, 12, 13, 9, 12, 0, 0, time.UTC),
	}
	s.page.Messages = append(s.page.Messages, message)
	s.page.Next = message.ID
}

type ownerRoundTripCaller struct{ bearer, transaction string }

type ownerRoundTripFixture struct {
	*externalAuthorizationFixture
	provider *testOIDCProvider
	inbox    conversationInbox
	registry *teammate.Registry
	baseURL  string
	http     *http.Client
}

func newOwnerRoundTripFixture(t *testing.T) *ownerRoundTripFixture {
	t.Helper()
	f := &ownerRoundTripFixture{
		externalAuthorizationFixture: newExternalAuthorizationFixture(t),
		provider:                     newTestOIDCProvider(t),
		inbox:                        conversationInbox{newTestTeammateInbox()},
		http:                         &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}},
	}
	f.registry = enrolledOwners(t, f.provider.server.URL, testTeammateSubject, otherPersonalSubject)
	resource := newTestTeammate()
	resource.Spec.Owner.Issuer = f.provider.server.URL
	require.NoError(t, f.kube.Create(t.Context(), resource))

	f.config.OIDC = f.provider.personalConfig()
	f.config.ContextTokens = testContextTokenConfig(t, f.provider, "")
	f.config.ControllerEpochs = publisherEpochSourceForTest()
	f.config.Teammates = TeammateAPIConfig{
		Enabled: true, Store: f.inbox,
		OwnerEnrolled: func(issuer, subject string) bool { return f.registry.IsEnrolled(issuer, subject) },
	}
	f.server = NewServer(f.kube, nil, f.config)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	f.baseURL = "http://" + listener.Addr().String()
	served := make(chan error, 1)
	go func() { served <- f.server.app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		require.NoError(t, f.server.app.ShutdownWithTimeout(5*time.Second))
		require.NoError(t, <-served)
	})
	return f
}

func (f *ownerRoundTripFixture) owner(t *testing.T) ownerRoundTripCaller {
	t.Helper()
	return ownerRoundTripCaller{bearer: f.provider.personalToken(t, testTeammateSubject)}
}

func (f *ownerRoundTripFixture) cli(caller ownerRoundTripCaller) *cliclient.Client {
	cli := cliclient.NewWithNamespace(f.baseURL, caller.bearer, "default")
	cli.TxnToken = caller.transaction
	cli.HTTPClient = f.http
	return cli
}

func (f *ownerRoundTripFixture) mcp(t *testing.T, caller ownerRoundTripCaller, tool string, args map[string]any) mcpTestToolResult {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": mcpTeammateArguments(args)}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.baseURL+mcpEndpointPath,
		strings.NewReader(mcpBody(t, mcpMethodToolsCall, params)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	for name, value := range mcpMirroredHeaders(mcpMethodToolsCall, params) {
		request.Header.Set(name, value)
	}
	if caller.bearer != "" {
		request.Header.Set(AuthHeader, BearerPrefix+caller.bearer)
	}
	if caller.transaction != "" {
		request.Header.Set(TransactionTokenHeaderName, caller.transaction)
	}
	response, err := f.http.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(data))
	var message mcpTestResponse
	require.NoError(t, json.Unmarshal(data, &message))
	require.Nil(t, message.Error, string(data))
	var result mcpTestToolResult
	require.NoError(t, json.Unmarshal(message.Result, &result))
	require.Len(t, result.Content, 1)
	return result
}

func (f *ownerRoundTripFixture) mcpValue(t *testing.T, caller ownerRoundTripCaller, tool string, args map[string]any, target any) {
	t.Helper()
	result := f.mcp(t, caller, tool, args)
	require.False(t, result.IsError, result.Content)
	data, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, target))
}

func (f *ownerRoundTripFixture) requireCLIForbidden(t *testing.T, err error) {
	t.Helper()
	var response *cliclient.HTTPResponseError
	require.ErrorAs(t, err, &response)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.NotContains(t, err.Error(), ownerRoundTripQuestion)
	require.NotContains(t, err.Error(), ownerRoundTripReply)
}

func (f *ownerRoundTripFixture) requireMCPForbidden(t *testing.T, caller ownerRoundTripCaller, tool string, args map[string]any) {
	t.Helper()
	denied := f.mcp(t, caller, tool, args)
	require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, denied), tool)
	require.Contains(t, denied.Content[0].Text, errTeammateForbidden.Message, tool)
	require.NotContains(t, denied.Content[0].Text, ownerRoundTripQuestion, tool)
	require.NotContains(t, denied.Content[0].Text, ownerRoundTripReply, tool)
}

func (f *ownerRoundTripFixture) requireConversationDenied(t *testing.T, caller ownerRoundTripCaller) {
	t.Helper()
	claims, inputs, pages := len(f.inbox.claims), len(f.inbox.inputs), len(f.inbox.pages)
	cli := f.cli(caller)
	_, err := cli.ListTeammateMessages(t.Context(), testTeammateName, cliclient.ListTeammateMessagesOptions{UID: testTeammateUID})
	f.requireCLIForbidden(t, err)
	_, err = cli.SendTeammateMessage(t.Context(), testTeammateName, cliclient.SendTeammateMessageRequest{
		UID: testTeammateUID, Text: ownerRoundTripQuestion, IdempotencyKey: "denied-cli",
	})
	f.requireCLIForbidden(t, err)
	f.requireMCPForbidden(t, caller, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID})
	f.requireMCPForbidden(t, caller, mcpToolSendTeammateMessage, map[string]any{
		"uid": testTeammateUID, "text": ownerRoundTripQuestion, "idempotencyKey": "denied-mcp",
	})
	require.Len(t, f.inbox.claims, claims, "a denied caller must not reach the inbox")
	require.Len(t, f.inbox.inputs, inputs, "a denied caller must not store a message")
	require.Len(t, f.inbox.pages, pages, "a denied caller must not read messages")
}

func (f *ownerRoundTripFixture) requireStatusDenied(t *testing.T, caller ownerRoundTripCaller) {
	t.Helper()
	cli := f.cli(caller)
	_, err := cli.GetTeammate(t.Context(), testTeammateName)
	f.requireCLIForbidden(t, err)
	f.requireCLIForbidden(t, cli.SuspendTeammate(t.Context(), testTeammateName, testTeammateUID))
	f.requireMCPForbidden(t, caller, mcpToolGetTeammate, nil)
}

func (f *ownerRoundTripFixture) startConversation(t *testing.T, owner ownerRoundTripCaller) {
	t.Helper()
	receipt, err := f.cli(owner).SendTeammateMessage(t.Context(), testTeammateName, cliclient.SendTeammateMessageRequest{
		UID: testTeammateUID, Text: ownerRoundTripQuestion, IdempotencyKey: "question",
	})
	require.NoError(t, err)
	require.Equal(t, &cliclient.TeammateReceipt{EntryID: "entry-1", State: "Queued"}, receipt)
	f.inbox.appendMessage(receipt.EntryID, teammateInputMessage, "assistant", ownerRoundTripReply)
}

func TestTeammateOwnerRoundTripAcrossCLIAndMCP(t *testing.T) {
	t.Parallel()
	f := newOwnerRoundTripFixture(t)
	owner := f.owner(t)
	cli := f.cli(owner)

	detail, err := cli.GetTeammate(t.Context(), testTeammateName)
	require.NoError(t, err)
	require.Equal(t, testTeammateUID, detail.UID)
	var status cliclient.TeammateDetail
	f.mcpValue(t, owner, mcpToolGetTeammate, nil, &status)
	require.Equal(t, detail, &status)

	f.startConversation(t, owner)
	var read cliclient.TeammateMessagePage
	f.mcpValue(t, owner, mcpToolListTeammateMessages, map[string]any{"uid": detail.UID}, &read)
	require.Equal(t, cliclient.TeammateMessagePage{
		Messages: []cliclient.TeammateMessage{
			{
				ID: "message-1", EntryID: "entry-1", Order: 1, Epoch: 1, Kind: teammateInputMessage, Role: "user",
				Text: ownerRoundTripQuestion, CreatedAt: "2026-12-13T09:12:00Z",
			},
			{
				ID: "message-2", EntryID: "entry-1", Order: 2, Epoch: 1, Kind: teammateInputMessage, Role: "assistant",
				Text: ownerRoundTripReply, CreatedAt: "2026-12-13T09:12:00Z",
			},
		},
		Next: "message-2",
	}, read)

	var receipt cliclient.TeammateReceipt
	f.mcpValue(t, owner, mcpToolSendTeammateMessage, map[string]any{
		"uid": detail.UID, "text": ownerRoundTripFollowUp, "idempotencyKey": "follow-up",
	}, &receipt)
	require.Equal(t, cliclient.TeammateReceipt{EntryID: "entry-2", State: "Queued"}, receipt)
	page, err := cli.ListTeammateMessages(t.Context(), testTeammateName, cliclient.ListTeammateMessagesOptions{UID: detail.UID})
	require.NoError(t, err)
	require.Len(t, page.Messages, 3)
	require.Equal(t, read.Messages, page.Messages[:2])
	require.Equal(t, ownerRoundTripFollowUp, page.Messages[2].Text)

	scope := storagev1.TeammateScope{
		Namespace: "default", UID: testTeammateUID, Issuer: f.provider.server.URL, Subject: testTeammateSubject, Generation: 7,
	}
	require.Len(t, f.inbox.pages, 2)
	for _, request := range f.inbox.pages {
		require.Equal(t, scope, request.TeammateScope)
	}
	scope.Fence, err = publisherEpochSourceForTest().CurrentFence(t.Context())
	require.NoError(t, err)
	require.Equal(t, []storagev1.TeammateInput{
		{TeammateScope: scope, Kind: teammateInputMessage, Key: "question", Text: ownerRoundTripQuestion},
		{TeammateScope: scope, Kind: teammateInputMessage, Key: "follow-up", Text: ownerRoundTripFollowUp},
	}, f.inbox.inputs)
}

func TestTeammateOwnerRoundTripDeniesEveryoneElse(t *testing.T) {
	t.Parallel()
	f := newOwnerRoundTripFixture(t)
	f.startConversation(t, f.owner(t))

	for name, caller := range map[string]ownerRoundTripCaller{
		"matching subject without the personal claim": {
			bearer: f.provider.issueToken(t, testOIDCTokenOptions{Subject: testTeammateSubject}),
		},
		"client credentials with the matching subject": {
			bearer: f.provider.issueToken(t, testOIDCTokenOptions{
				Subject: testTeammateSubject, Claims: map[string]any{"gty": "client-credentials", testPersonalClaim: "workload"},
			}),
		},
		"workload accepted by the wildcard filter": {
			bearer: f.provider.issueToken(t, testOIDCTokenOptions{Subject: "repo:example/project:ref:refs/heads/main"}),
		},
		"another enrolled person": {bearer: f.provider.personalToken(t, otherPersonalSubject)},
		"transaction token with the matching identity": {
			transaction: issueTestContextToken(t, f.provider, nil, map[string]any{
				"sub": testTeammateSubject, testPersonalClaim: testPersonalValue,
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.requireConversationDenied(t, caller)
			f.requireStatusDenied(t, caller)
		})
	}

	t.Run("ServiceAccount with every Kubernetes permission", func(t *testing.T) {
		f.allowAll()
		caller := ownerRoundTripCaller{bearer: "fixture-" + t.Name()}
		f.requireConversationDenied(t, caller)
		status := f.mcp(t, caller, mcpToolGetTeammate, nil)
		require.False(t, status.IsError, status.Content)
		require.NotContains(t, status.Content[0].Text, ownerRoundTripQuestion)
		require.NotContains(t, status.Content[0].Text, ownerRoundTripReply)
	})
}

func TestTeammateOwnerRoundTripFollowsCurrentEnrollment(t *testing.T) {
	t.Parallel()
	f := newOwnerRoundTripFixture(t)
	owner := f.owner(t)
	f.startConversation(t, owner)
	enrolled := f.registry

	f.registry = enrolledOwners(t, f.provider.server.URL, otherPersonalSubject)
	f.requireConversationDenied(t, owner)
	f.requireStatusDenied(t, owner)

	f.registry = enrolled
	var read cliclient.TeammateMessagePage
	f.mcpValue(t, owner, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID}, &read)
	require.Len(t, read.Messages, 2)
	require.Equal(t, ownerRoundTripQuestion, read.Messages[0].Text)
}
