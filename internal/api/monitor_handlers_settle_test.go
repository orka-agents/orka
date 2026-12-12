package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
)

func TestCreateRepositoryMonitorRunIgnoresDormantSettleWakeups(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), &store.MonitorRun{
		ID: "settle-dormant", MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "settle",
		TargetKind: "pull_request", TargetNumber: 42, TargetSHA: "head42", Phase: "queued", StartedAt: time.Now().Add(30 * time.Minute),
	}))

	runReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"pull_request","targetNumber":42}`))
	runReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(runReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, "a dormant settle wake-up must not make a manual run conflict")
}

func TestCreateRepositoryMonitorRunIgnoresDormantClaimHandoff(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	run := &store.MonitorRun{
		ID: "handoff-dormant", MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "github_label_command",
		TargetKind: "pull_request", TargetNumber: 42, CommandEventID: "fix-42", Phase: "queued", StartedAt: time.Now().Add(time.Minute),
	}
	require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), run))
	require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorEvent(t.Context(), &store.MonitorEvent{
		ID: "handoff-wait", MonitorNamespace: run.MonitorNamespace, MonitorName: run.MonitorName, RunID: run.ID,
		EventType:    store.MonitorRepairClaimHandoffEvent,
		MetadataJSON: fmt.Sprintf(`{%q:%q}`, store.MonitorRepairClaimHandoffWakeupField, run.StartedAt.Format(time.RFC3339Nano)),
	}))

	runReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"pull_request","targetNumber":42}`))
	runReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(runReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}
