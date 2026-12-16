package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func seedResetAttemptsMonitor(t *testing.T, handlers *Handlers, app *fiber.App, token string) {
	t.Helper()
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(TransactionTokenHeaderName, token)
	}
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue, ItemKey: "21", Number: 21, State: "open", SnapshotDigest: "sha256:issue21",
	}))
}

func TestCreateRepositoryMonitorCommandEventQueuesResetAttempts(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	seedResetAttemptsMonitor(t, handlers, app, "")
	var commands [2]store.CommandEvent
	for i := range commands {
		req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":21,"intent":"reset_attempts"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&commands[i]))
		require.Equal(t, commandIntentResetAttempts, commands[i].Intent)
		require.Equal(t, int64(21), commands[i].Number)
		require.Equal(t, githubCommandStatusAccepted, commands[i].Status)
	}
	actions, _, err := handlers.repositoryMonitorStore.ListWorkActions(t.Context(), store.WorkActionFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: "issue", TargetNumber: 21, DesiredAction: "reset_attempts", Limit: 10})
	require.NoError(t, err)
	require.Len(t, actions, 2)
	require.NotEqual(t, actions[0].DedupeKey, actions[1].DedupeKey)
	for _, action := range actions {
		require.Equal(t, store.RepositoryMonitorWorkActionStatusQueued, action.Status)
		require.Contains(t, []string{commands[0].ID, commands[1].ID}, action.CommandEventID)
	}
}

func TestCreateRepositoryMonitorCommandEventRejectsResetAttemptsForPullRequests(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	seedResetAttemptsMonitor(t, handlers, app, "")
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"pull_request","number":21,"intent":"reset_attempts"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "unsupported command intent")
}

func TestCreateRepositoryMonitorCommandEventResetAttemptsRequiresMaintainerScopes(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupRepositoryMonitorHandlers(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce)
	seedResetAttemptsMonitor(t, handlers, app, issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeMonitorsWrite}))

	for _, tc := range []struct {
		name  string
		scope string
		want  int
	}{
		{"read only", ContextTokenScopeMonitorsRead, http.StatusForbidden},
		{"operate without write", ContextTokenScopeMonitorsOperate, http.StatusForbidden},
		{"operate and write", ContextTokenScopeMonitorsOperate + " " + ContextTokenScopeMonitorsWrite, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":21,"intent":"reset_attempts"}`))
			req.Header.Set(TransactionTokenHeaderName, issueTestContextToken(t, provider, nil, map[string]any{"scope": tc.scope}))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, tc.want, resp.StatusCode)
		})
	}
	actions, _, err := handlers.repositoryMonitorStore.ListWorkActions(t.Context(), store.WorkActionFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: "issue", TargetNumber: 21, DesiredAction: "reset_attempts", Limit: 10})
	require.NoError(t, err)
	require.Len(t, actions, 1)
}
