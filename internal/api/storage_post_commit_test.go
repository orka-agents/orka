package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type unavailableFindingUpdates struct {
	store.SecurityStore
}

func (unavailableFindingUpdates) UpsertFinding(context.Context, *store.Finding) error {
	return fmt.Errorf("upsert finding: %w", store.ErrUnavailable)
}

type unavailableWorkActionCreates struct {
	store.RepositoryMonitorStore
}

func (unavailableWorkActionCreates) CreateWorkAction(context.Context, *store.WorkAction) error {
	return fmt.Errorf("create work action: %w", store.ErrUnavailable)
}

func TestGenerateSecurityPatchDoesNotAskForARetryOnceTheProposalExists(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	patchAgent := corev1alpha1.AgentReference{Name: "patch"}
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-1", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:                      securityTestRepoURL,
			Branch:                       "main",
			ReadCredentialRef:            &corev1.LocalObjectReference{Name: "source-read"},
			PublicationReadCredentialRef: &corev1.LocalObjectReference{Name: "target-read"},
			PublicationCredentialRef:     &corev1.LocalObjectReference{Name: "target-write"},
			ForgeCredentialRef:           &corev1.LocalObjectReference{Name: "forge"},
			AnalysisAgentRef:             corev1alpha1.AgentReference{Name: "analysis"},
			PatchAgentRef:                &patchAgent,
		},
	}
	patchAgentObject, patchRuntime := securityExternalRuntimeTestFixtures(
		patchAgent.Name, corev1alpha1.WorkspaceIntentWrite, []string{"read_evidence"},
	)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, patchAgentObject, patchRuntime)
	durable := handlers.securityStore
	require.NoError(t, durable.UpsertFinding(t.Context(), &store.Finding{
		ID: "finding-1", Namespace: "demo", RepositoryScan: "scan-1", ScanRunID: "scan-run-1", Fingerprint: "fp-1",
		Title: "Command injection", Summary: "Unsanitized user input reaches shell execution.",
		Severity: "critical", Confidence: "high", State: "validated",
		RootCause: "Shell command arguments are concatenated directly.", Remediation: "Use argument arrays and validate inputs.",
	}))
	handlers.securityStore = unavailableFindingUpdates{SecurityStore: durable}

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeSecretsCredentialsRead,
		"tctx": map[string]any{
			"namespace": "demo", "repo": securityTestRepoURL, "branch": "main",
			"agent": "demo/patch", "allowedAgents": []any{"demo/patch"},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/patch?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	body := readRespBody(t, resp)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, body)
	require.NotContains(t, body, "retry the request")
	require.Empty(t, resp.Header.Get(fiber.HeaderRetryAfter))
	proposals, err := durable.ListPatchProposals(t.Context(), "demo", "finding-1")
	require.NoError(t, err)
	require.Len(t, proposals, 1, "the proposal the failed request created stays")
}

func TestRepositoryMonitorCommandDoesNotAskForARetryOnceTheCommandExists(t *testing.T) {
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"policy":{"protectedLabels":["security-sensitive"]},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	durable := handlers.repositoryMonitorStore
	require.NoError(t, durable.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue,
		ItemKey: "9", Number: 9, State: "open", LabelsJSON: `["security-sensitive"]`, SnapshotDigest: "sha256:guarded",
	}))
	handlers.repositoryMonitorStore = unavailableWorkActionCreates{RepositoryMonitorStore: durable}

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":9,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	responseBody := readRespBody(t, resp)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, responseBody)
	require.NotContains(t, responseBody, "retry the request")
	require.Empty(t, resp.Header.Get(fiber.HeaderRetryAfter))
	commands, _, err := durable.ListCommandEvents(t.Context(), store.CommandEventFilter{
		Namespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue, Number: 9, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, commands, 1, "the command the failed request recorded stays")
}

type unavailableMonitorEventCreates struct {
	store.RepositoryMonitorStore
}

func (unavailableMonitorEventCreates) CreateMonitorEvent(context.Context, *store.MonitorEvent) error {
	return fmt.Errorf("create monitor event: %w", store.ErrUnavailable)
}

func TestRepositoryMonitorCommandSignalsTheMonitorWhenItsReceiptWriteFails(t *testing.T) {
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	durable := handlers.repositoryMonitorStore
	require.NoError(t, durable.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue,
		ItemKey: "9", Number: 9, State: "open", LabelsJSON: `[]`, SnapshotDigest: "sha256:open",
	}))
	handlers.repositoryMonitorStore = unavailableMonitorEventCreates{RepositoryMonitorStore: durable}

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":9,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	responseBody := readRespBody(t, resp)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, responseBody)
	commands, _, err := durable.ListCommandEvents(t.Context(), store.CommandEventFilter{
		Namespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue, Number: 9, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, commands, 1)
	monitor := &corev1alpha1.RepositoryMonitor{}
	require.NoError(t, handlers.client.Get(t.Context(), types.NamespacedName{Namespace: "demo", Name: "repo-monitor"}, monitor))
	require.Equal(t, repositoryMonitorCommandRunID(&commands[0]), monitor.Annotations[repositoryMonitorRunRequestAnnotation])
}
