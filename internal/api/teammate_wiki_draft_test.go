package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cliclient "github.com/orka-agents/orka/internal/cli/client"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateWikiDraftKey     = "wiki-draft"
	teammateWikiDraftRequest = "Propose one edit to the retry page."
	teammateWikiDraftBase    = "fce756da1f7f8d5e4fb7e78b67bf724907abc4a6"
	teammateWikiDraftText    = "Wait 29 seconds."
	teammateWikiDraftBody    = `{"audience":"guild","page":"retry.md","base":"` + teammateWikiDraftBase + `","text":"` + teammateWikiDraftText + `"}`
)

func requireTeammateWikiDraft(t *testing.T, messages []cliclient.TeammateMessage, entryID string, epoch int64) {
	t.Helper()
	require.Regexp(t, `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`, entryID)
	require.Positive(t, epoch)
	require.Len(t, messages, 2)
	request, draft := messages[0], messages[1]
	require.NotEmpty(t, draft.ID)
	require.Equal(t, []string{entryID, entryID}, []string{request.EntryID, draft.EntryID})
	require.Equal(t, []int64{epoch, epoch}, []int64{request.Epoch, draft.Epoch})
	require.Equal(t, []string{"message", "reply"}, []string{request.Kind, draft.Kind})
	require.Equal(t, []string{"user", "assistant"}, []string{request.Role, draft.Role})
	require.Equal(t, []string{teammateWikiDraftRequest, teammateWikiDraftBody}, []string{request.Text, draft.Text})
	require.Less(t, request.Order, draft.Order)
}

func requireNoTeammateWikiDraft(t *testing.T, body string) {
	t.Helper()
	for _, private := range []string{teammateWikiDraftRequest, teammateWikiDraftBase, teammateWikiDraftText} {
		require.NotContains(t, body, private)
	}
}

func (f *ownerRoundTripFixture) rawMessages(t *testing.T, caller ownerRoundTripCaller, method, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, f.baseURL+testTeammateList+"&namespace=default", strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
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
	return response.StatusCode, string(data)
}

func TestTeammateWikiDraftOwnerRoundTrip(t *testing.T) {
	t.Parallel()
	f := newOwnerRoundTripFixture(t)
	owner := f.owner(t)
	receipt, err := f.cli(owner).SendTeammateMessage(t.Context(), testTeammateName, cliclient.SendTeammateMessageRequest{
		UID: testTeammateUID, Text: teammateWikiDraftRequest, IdempotencyKey: teammateWikiDraftKey,
	})
	require.NoError(t, err)
	f.inbox.appendMessage(receipt.EntryID, "reply", "assistant", teammateWikiDraftBody)

	page, err := f.cli(owner).ListTeammateMessages(t.Context(), testTeammateName, cliclient.ListTeammateMessagesOptions{UID: testTeammateUID})
	require.NoError(t, err)
	requireTeammateWikiDraft(t, page.Messages, receipt.EntryID, 1)
	var read cliclient.TeammateMessagePage
	f.mcpValue(t, owner, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID}, &read)
	require.Equal(t, page.Messages, read.Messages)
	status, body := f.rawMessages(t, owner, http.MethodGet, "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, teammateWikiDraftText)

	for name, caller := range map[string]ownerRoundTripCaller{
		"another enrolled person": {bearer: f.provider.personalToken(t, otherPersonalSubject)},
		"matching subject without the personal claim": {
			bearer: f.provider.issueToken(t, testOIDCTokenOptions{Subject: testTeammateSubject}),
		},
		"transaction token with the matching identity": {
			transaction: issueTestContextToken(t, f.provider, nil, map[string]any{
				"sub": testTeammateSubject, testPersonalClaim: testPersonalValue,
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.requireConversationDenied(t, caller)
			for method, payload := range map[string]string{
				http.MethodGet:  "",
				http.MethodPost: teammateMessageBody(t, testTeammateUID, "retry", teammateWikiDraftKey),
			} {
				status, body := f.rawMessages(t, caller, method, payload)
				require.Equal(t, http.StatusForbidden, status, body)
				requireNoTeammateWikiDraft(t, body)
			}
			denied, err := json.Marshal(f.mcp(t, caller, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID}))
			require.NoError(t, err)
			requireNoTeammateWikiDraft(t, string(denied))
		})
	}
}

func TestTeammateIntegrationWikiDraftSurvivesRestart(t *testing.T) {
	t.Parallel()
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{})
	owner := f.owner(t)
	receipt := f.send(t, owner, teammateWikiDraftKey, teammateWikiDraftRequest)
	running, _ := f.begin(t)
	require.Equal(t, receipt.EntryID, running.EntryID)
	f.finish(t, f.stage(t, running, teammateWikiDraftBody))
	f.restart(t)

	messages := f.list(t, owner)
	requireTeammateWikiDraft(t, messages, receipt.EntryID, running.Epoch)
	require.Equal(t, cliclient.TeammateReceipt{EntryID: receipt.EntryID, State: "Succeeded"},
		f.send(t, owner, teammateWikiDraftKey, teammateWikiDraftRequest))
	listed, body := f.mcp(t, owner, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID})
	require.False(t, listed.IsError, body)
	data, err := json.Marshal(listed.StructuredContent)
	require.NoError(t, err)
	var read cliclient.TeammateMessagePage
	require.NoError(t, json.Unmarshal(data, &read))
	require.Equal(t, messages, read.Messages)
	require.Equal(t, []string{teammateLiveMessagesTable}, f.tablesContaining(t, teammateWikiDraftText))

	requireDenied := func(t *testing.T, token string, teammateStatus int) {
		t.Helper()
		for _, request := range []struct {
			method, path, body string
			status             int
		}{
			{http.MethodGet, testTeammateList, "", http.StatusForbidden},
			{http.MethodPost, teammateLiveMessagesPath, teammateMessageBody(t, testTeammateUID, "retry", teammateWikiDraftKey), http.StatusForbidden},
			{http.MethodGet, testTeammatePath, "", teammateStatus},
		} {
			status, body := f.request(t, request.method, request.path, token, request.body, nil)
			require.Equal(t, request.status, status, body)
			requireNoTeammateWikiDraft(t, body)
		}
		result, body := f.mcp(t, token, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID})
		require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, result))
		requireNoTeammateWikiDraft(t, body)
	}
	t.Run("another person", func(t *testing.T) {
		requireDenied(t, f.token(t, teammateLiveOtherSubject, teammateLiveSignInValue), http.StatusForbidden)
	})
	t.Run("owner without the personal claim", func(t *testing.T) {
		requireDenied(t, f.token(t, testTeammateSubject, ""), http.StatusForbidden)
	})
	t.Run("Kubernetes identity", func(t *testing.T) {
		requireDenied(t, "kubernetes-fixture-wiki-draft", http.StatusOK)
	})
	t.Run("revoked enrollment", func(t *testing.T) {
		f.revoked.Store(true)
		defer f.revoked.Store(false)
		requireDenied(t, owner, http.StatusForbidden)
	})
	require.Equal(t, messages, f.list(t, owner))
}
