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

func TestCreateRepositoryMonitorRunConflictsWithAQueuedRetryBehindADormantWakeup(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	for _, run := range []*store.MonitorRun{
		{ID: "settle-dormant", Trigger: "settle", StartedAt: time.Now().Add(30 * time.Minute)},
		{ID: "retry-later", Trigger: "manual", StartedAt: time.Now().Add(40 * time.Minute)},
	} {
		run.MonitorNamespace, run.MonitorName, run.TargetKind, run.TargetNumber, run.Phase = "demo", "repo-monitor", "pull_request", 42, "queued"
		require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), run))
	}

	runReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"pull_request","targetNumber":42}`))
	runReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(runReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestCreateRepositoryMonitorRunConflictsWithAQueuedRetryBehindManyDormantWakeups(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	base := time.Now().Add(30 * time.Minute)
	for i := range 205 {
		require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), &store.MonitorRun{
			ID: fmt.Sprintf("settle-%03d", i), MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "settle",
			TargetKind: "pull_request", TargetNumber: 42, Phase: "queued", StartedAt: base.Add(time.Duration(i) * time.Second),
		}))
	}
	require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), &store.MonitorRun{
		ID: "retry-last", MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "manual",
		TargetKind: "pull_request", TargetNumber: 42, Phase: "queued", StartedAt: base.Add(time.Hour),
	}))

	runReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"pull_request","targetNumber":42}`))
	runReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(runReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}
