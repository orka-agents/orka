package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type mcpTeammateFixture struct {
	*externalAuthorizationFixture
	inbox    *fakeTeammateInbox
	provider *testOIDCProvider
}

func newMCPTeammateFixture(t *testing.T) *mcpTeammateFixture {
	t.Helper()
	f := &mcpTeammateFixture{
		externalAuthorizationFixture: newExternalAuthorizationFixture(t),
		inbox:                        newTestTeammateInbox(),
		provider:                     newTestOIDCProvider(t),
	}
	teammate := newTestTeammate()
	teammate.Spec.Owner.Issuer = f.provider.server.URL
	require.NoError(t, f.kube.Create(t.Context(), teammate))
	f.config.OIDC = f.provider.config()
	f.config.ControllerEpochs = publisherEpochSourceForTest()
	f.config.Teammates = TeammateAPIConfig{
		Enabled: true, Store: f.inbox, OwnerEnrolled: func(string, string) bool { return true },
	}
	f.server = NewServer(f.kube, nil, f.config)
	f.server.teammates.verifyOwner = func(c fiber.Ctx) (string, string, bool) {
		ui := GetUserInfo(c)
		return ui.Issuer, ui.Subject, true
	}
	return f
}

func (f *mcpTeammateFixture) call(t *testing.T, subject, tool string, args map[string]any) mcpTestToolResult {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": args}
	headers := mcpMirroredHeaders("tools/call", params)
	headers["Authorization"] = "Bearer " + f.provider.issueToken(t, testOIDCTokenOptions{Subject: subject})
	response := f.mcpRaw(t, http.MethodPost, mcpBody(t, "tools/call", params), headers)
	require.Equal(t, http.StatusOK, response.status, response.body)
	require.Nil(t, response.Error, response.body)
	var result mcpTestToolResult
	require.NoError(t, json.Unmarshal(response.Result, &result))
	return result
}

func mcpTeammateArguments(extra map[string]any) map[string]any {
	args := map[string]any{"name": testTeammateName}
	maps.Copy(args, extra)
	return args
}

func listedMCPTools(t *testing.T, f *externalAuthorizationFixture) []string {
	t.Helper()
	response := f.mcpRPC(t, "tools/list", map[string]any{})
	var result struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &result), response.body)
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCPTeammateToolsFollowTheFlag(t *testing.T) {
	t.Parallel()
	disabled := newExternalAuthorizationFixture(t)
	enabled := newMCPTeammateFixture(t)
	for _, tool := range mcpTeammateToolDefinitions() {
		require.NotContains(t, listedMCPTools(t, disabled), tool.Name)
		require.Contains(t, listedMCPTools(t, enabled.externalAuthorizationFixture), tool.Name)
		require.Equal(t, false, tool.InputSchema["additionalProperties"])
		for _, route := range tool.REST {
			require.Contains(t, externalAPIPolicies, route)
		}
		response := disabled.mcpRPC(t, "tools/call", map[string]any{"name": tool.Name, "arguments": mcpTeammateArguments(nil)})
		require.NotNil(t, response.Error, response.body)
		require.Equal(t, mcpCodeInvalidParams, response.Error.Code)
	}
}

func TestMCPTeammateConversation(t *testing.T) {
	t.Parallel()
	f := newMCPTeammateFixture(t)
	status := f.call(t, testTeammateSubject, mcpToolGetTeammate, mcpTeammateArguments(nil))
	require.False(t, status.IsError, status.Content)
	require.Equal(t, testTeammateUID, status.StructuredContent["uid"])

	message := map[string]any{"uid": testTeammateUID, "text": testTeammateText, "idempotencyKey": "key-1"}
	receipt := f.call(t, testTeammateSubject, mcpToolSendTeammateMessage, mcpTeammateArguments(message))
	require.False(t, receipt.IsError, receipt.Content)
	require.Equal(t, map[string]any{"entryID": "entry-1", "state": "Queued"}, receipt.StructuredContent)
	require.Len(t, f.inbox.inputs, 1)
	require.Equal(t, testTeammateText, f.inbox.inputs[0].Text)
	require.Equal(t, "key-1", f.inbox.inputs[0].Key)
	require.Equal(t, f.provider.server.URL, f.inbox.inputs[0].Issuer)

	f.inbox.page = storagev1.TeammatePage{Next: "message-1", Messages: []storagev1.TeammateMessage{
		{ID: "message-1", EntryID: "entry-1", Text: "rotate password=hunter2hunter2 first"},
	}}
	page := f.call(t, testTeammateSubject, mcpToolListTeammateMessages,
		mcpTeammateArguments(map[string]any{"uid": testTeammateUID, "after": "message-0", "limit": 5}))
	require.False(t, page.IsError, page.Content)
	require.Equal(t, "message-1", page.StructuredContent["next"])
	require.NotContains(t, page.Content[0].Text, "hunter2hunter2")
	require.Len(t, f.inbox.pages, 1)
	require.Equal(t, "message-0", f.inbox.pages[0].After)
	require.Equal(t, 5, f.inbox.pages[0].Limit)

	f.inbox.listErr = storagev1.ErrTeammateCursorExpired
	expired := f.call(t, testTeammateSubject, mcpToolListTeammateMessages, mcpTeammateArguments(map[string]any{"uid": testTeammateUID}))
	require.Equal(t, float64(http.StatusGone), mcpErrorStatus(t, expired))
}

func TestMCPTeammateToolsApplyRESTDenials(t *testing.T) {
	t.Parallel()
	f := newMCPTeammateFixture(t)
	arguments := map[string]map[string]any{
		mcpToolGetTeammate:          mcpTeammateArguments(nil),
		mcpToolListTeammateMessages: mcpTeammateArguments(map[string]any{"uid": testTeammateUID}),
		mcpToolSendTeammateMessage: mcpTeammateArguments(map[string]any{
			"uid": testTeammateUID, "text": testTeammateText, "idempotencyKey": "key-1",
		}),
	}
	for tool, args := range arguments {
		denied := f.call(t, "another-person", tool, args)
		require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, denied), tool)
		require.NotContains(t, denied.Content[0].Text, testTeammateText)
	}

	f.allowAll()
	for _, tool := range []string{mcpToolListTeammateMessages, mcpToolSendTeammateMessage} {
		f.kubeCalls = 0
		denied := f.mcpTool(t, tool, arguments[tool])
		require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, denied), tool)
		require.Zero(t, f.kubeCalls)
		require.Empty(t, f.reviews, "Kubernetes permissions never grant the conversation")
	}
	allowed := f.mcpTool(t, mcpToolGetTeammate, arguments[mcpToolGetTeammate])
	require.False(t, allowed.IsError, allowed.Content)
	require.Len(t, f.reviews, 1)
	require.Equal(t, mcpRoutePermissions(t, "GET /api/v1/teammates/:name")[0].Verb, f.reviews[0].ResourceAttributes.Verb)
	require.Equal(t, testTeammateName, f.reviews[0].ResourceAttributes.Name)
	require.Empty(t, f.inbox.claims)
	require.Empty(t, f.inbox.inputs)
	require.Empty(t, f.inbox.pages)
}

func TestMCPTeammateArgumentsAreChecked(t *testing.T) {
	t.Parallel()
	f := newMCPTeammateFixture(t)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{mcpToolGetTeammate, map[string]any{"name": "../agents"}},
		{mcpToolListTeammateMessages, mcpTeammateArguments(nil)},
		{mcpToolListTeammateMessages, mcpTeammateArguments(map[string]any{"uid": testTeammateUID, "limit": mcpMaxListLimit + 1})},
		{mcpToolSendTeammateMessage, mcpTeammateArguments(map[string]any{"text": "hello", "idempotencyKey": "k"})},
		{mcpToolSendTeammateMessage, mcpTeammateArguments(map[string]any{
			"uid": testTeammateUID, "text": strings.Repeat("x", teammateMessageTextLimit+1), "idempotencyKey": "k",
		})},
	} {
		result := f.call(t, testTeammateSubject, tc.tool, tc.args)
		require.True(t, result.IsError, tc.tool)
	}
	require.Empty(t, f.inbox.claims)
	require.True(t, slices.Contains(listedMCPTools(t, f.externalAuthorizationFixture), mcpToolCreateTask))
}
