package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const monitorTestRepoURL = "https://github.com/orka-agents/orka"

const monitorTestValidationImage = "ghcr.io/example/validation@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func setupRepositoryMonitorHandlers(t *testing.T, ctxTokenConfig ContextTokenConfig, mode string, objects ...crclient.Object) (*fiber.App, *Handlers) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	objects = append([]crclient.Object{
		repositoryMonitorHandlerTestAgent("reviewer", corev1alpha1.AgentRuntimeClaude),
	}, objects...)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
		WithObjects(objects...).
		Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	monitorStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: mode})
	require.NoError(t, err)

	handlers := NewHandlers(HandlersConfig{
		Client:                    fakeClient,
		RepositoryMonitorStore:    monitorStore,
		ArtifactStore:             monitorStore,
		ContextTokenAuthorization: authz,
	})
	app := fiber.New()
	if ctxTokenConfig.Enabled() {
		app.Use(NewAuthMiddleware(handlers.client, AuthConfig{ContextTokens: ctxTokenConfig}))
	}
	app.Post("/monitors/repositories", handlers.CreateRepositoryMonitor)
	app.Get("/monitors/repositories", handlers.ListRepositoryMonitors)
	app.Get("/monitors/repositories/:name", handlers.GetRepositoryMonitor)
	app.Put("/monitors/repositories/:name", handlers.UpdateRepositoryMonitor)
	app.Delete("/monitors/repositories/:name", handlers.DeleteRepositoryMonitor)
	app.Post("/monitors/repositories/:name/runs", handlers.CreateRepositoryMonitorRun)
	app.Get("/monitors/repositories/:name/runs", handlers.ListRepositoryMonitorRuns)
	app.Get("/monitors/repositories/:name/items", handlers.ListRepositoryMonitorItems)
	app.Post("/monitors/repositories/:name/commands", handlers.CreateRepositoryMonitorCommandEvent)
	app.Get("/monitors/work-actions", handlers.ListRepositoryMonitorWorkActions)
	app.Get("/monitors/work-actions/:id", handlers.GetRepositoryMonitorWorkAction)
	app.Get("/monitors/implementation-jobs", handlers.ListRepositoryMonitorImplementationJobs)
	app.Get("/monitors/implementation-jobs/:id", handlers.GetRepositoryMonitorImplementationJob)
	app.Get("/monitors/implementation-jobs/:id/patch-preview", handlers.GetRepositoryMonitorImplementationPatchPreview)
	app.Get("/monitors/mutations", handlers.ListRepositoryMonitorGitHubMutations)
	app.Get("/monitors/mutations/:id", handlers.GetRepositoryMonitorGitHubMutation)
	app.Get("/monitors/events", handlers.ListRepositoryMonitorEvents)
	return app, handlers
}

func repositoryMonitorHandlerTestAgent(name string, runtimeType corev1alpha1.AgentRuntimeType) *corev1alpha1.Agent {
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: runtimeType},
		},
	}
}

func repositoryMonitorHandlerTestOpenCodeAgent(name string) *corev1alpha1.Agent {
	contextWindow := int32(32768)
	maxTokens := int32(4096)
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{
				Name:          "openai/gpt-test",
				ContextWindow: &contextWindow,
				MaxTokens:     &maxTokens,
			},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type:            corev1alpha1.AgentRuntimeOpencode,
				ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
}

func TestRepositoryMonitorHandlers_CRUDAndManualRun(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var created corev1alpha1.RepositoryMonitor
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	require.Equal(t, "github", created.Spec.Provider)
	require.Equal(t, "main", created.Spec.Branch)
	require.NotNil(t, created.Spec.Targets.PullRequests.Enabled)
	require.True(t, *created.Spec.Targets.PullRequests.Enabled)
	require.Equal(t, "orka-agents", created.Spec.Owner)
	require.Equal(t, "orka", created.Spec.Repository)

	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/monitors/repositories?namespace=demo", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	unsupportedRunReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"commit","targetNumber":42}`))
	unsupportedRunReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(unsupportedRunReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	runReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"trigger":"schedule","targetKind":"pull_request","targetNumber":42}`))
	runReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(runReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var run store.MonitorRun
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&run))
	require.Equal(t, "manual", run.Trigger)
	require.Equal(t, int64(42), run.TargetNumber)
	require.Equal(t, "queued", run.Phase)

	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{
		Namespace:   "demo",
		MonitorName: "repo-monitor",
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, run.ID, runs[0].ID)

	duplicateRunReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", strings.NewReader(`{"targetKind":"pull_request","targetNumber":42}`))
	duplicateRunReq.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(duplicateRunReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestCreateRepositoryMonitorRun_RejectsMonitorInConfigurationError(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name               string
		phase              string
		reason             string
		observedGeneration int64
		want               string
	}{
		{name: "reviewer agent not found", phase: "Error", reason: "ReviewerAgentNotFound", observedGeneration: 2, want: `repository monitor is not ready (ReviewerAgentNotFound): spec.agents.reviewer "gone" not found`},
		{name: "store unavailable", phase: "Error", reason: "StoreUnavailable", observedGeneration: 2, want: "repository monitor is not ready (StoreUnavailable)"},
		{name: "failed run can be retried", phase: "Error", reason: "RunFailed", observedGeneration: 2},
		{name: "invalid schedule still runs manually", phase: "Error", reason: "InvalidSchedule", observedGeneration: 2},
		{name: "error from an older generation", phase: "Error", reason: "ReviewerAgentNotFound", observedGeneration: 1},
		{name: "ready monitor", phase: "Ready", reason: "RunSucceeded", observedGeneration: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := metav1.ConditionFalse
			if tt.phase == "Ready" {
				status = metav1.ConditionTrue
			}
			monitor := &corev1alpha1.RepositoryMonitor{
				ObjectMeta: metav1.ObjectMeta{Name: "repo-monitor", Namespace: "demo", Generation: 2},
				Spec:       corev1alpha1.RepositoryMonitorSpec{RepoURL: monitorTestRepoURL, Agents: corev1alpha1.RepositoryMonitorAgents{Reviewer: &corev1alpha1.AgentReference{Name: "gone"}}},
				Status: corev1alpha1.RepositoryMonitorStatus{
					Phase: tt.phase,
					Conditions: []metav1.Condition{{
						Type: "Ready", Status: status, Reason: tt.reason, ObservedGeneration: tt.observedGeneration,
						Message: `spec.agents.reviewer "gone" not found in namespace "demo"`, LastTransitionTime: metav1.Now(),
					}},
				},
			}
			app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, monitor)
			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/runs?namespace=demo", nil)
			resp, err := app.Test(req)
			require.NoError(t, err)
			body := readRespBody(t, resp)
			runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", Limit: 10})
			require.NoError(t, err)
			if tt.want == "" {
				require.Equal(t, http.StatusCreated, resp.StatusCode, body)
				require.Len(t, runs, 1)
				return
			}
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
			require.Contains(t, body, tt.want)
			require.Empty(t, runs, "a run the controller will not process must not be queued")
		})
	}
}

func TestRepositoryMonitorHandlers_ListSubresourcesAcceptContinueToken(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	createRepositoryMonitorForHandlerTest(t, app)

	now := time.Now().UTC().Truncate(time.Second)
	for _, run := range []store.MonitorRun{
		{ID: "run-old", MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "manual", Phase: "succeeded", StartedAt: now.Add(-time.Minute)},
		{ID: "run-new", MonitorNamespace: "demo", MonitorName: "repo-monitor", Trigger: "manual", Phase: "failed", StartedAt: now},
	} {
		require.NoError(t, handlers.repositoryMonitorStore.CreateMonitorRun(t.Context(), &run))
	}

	firstReq := httptest.NewRequest(http.MethodGet, "/monitors/repositories/repo-monitor/runs?namespace=demo&limit=1", nil)
	firstResp, err := app.Test(firstReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, firstResp.StatusCode)
	var firstPage struct {
		Items    []store.MonitorRun `json:"items"`
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
	}
	require.NoError(t, json.NewDecoder(firstResp.Body).Decode(&firstPage))
	require.Len(t, firstPage.Items, 1)
	require.Equal(t, "run-new", firstPage.Items[0].ID)
	require.NotEmpty(t, firstPage.Metadata.Continue)

	secondReq := httptest.NewRequest(http.MethodGet, "/monitors/repositories/repo-monitor/runs?namespace=demo&limit=1&continue="+firstPage.Metadata.Continue, nil)
	secondResp, err := app.Test(secondReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, secondResp.StatusCode)
	var secondPage struct {
		Items []store.MonitorRun `json:"items"`
	}
	require.NoError(t, json.NewDecoder(secondResp.Body).Decode(&secondPage))
	require.Len(t, secondPage.Items, 1)
	require.Equal(t, "run-old", secondPage.Items[0].ID)
}

func TestCreateRepositoryMonitor_DerivesRepositoryIdentityFromURL(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"owner":"other",
			"repository":"different",
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var created corev1alpha1.RepositoryMonitor
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	require.Equal(t, "orka-agents", created.Spec.Owner)
	require.Equal(t, "orka", created.Spec.Repository)
}

func TestRepositoryMonitorHandlersRejectMutableValidationImage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		method string
		path   string
		body   string
		setup  bool
	}{
		{
			name: "create", method: http.MethodPost, path: "/monitors/repositories",
			body: fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":{"image":"golang:1.25"},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
		{
			name: "update", method: http.MethodPut, path: "/monitors/repositories/repo-monitor?namespace=demo", setup: true,
			body: fmt.Sprintf(`{"spec":{"repoURL":%q,"validation":{"image":"golang:1.25"},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			if tt.setup {
				createRepositoryMonitorForHandlerTest(t, app)
			}
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, readRespBody(t, resp), "spec.validation.image must be digest-pinned")
		})
	}

	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":{"image":%q},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL, monitorTestValidationImage)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, readRespBody(t, resp))
}

func TestCreateMonitorRejectsInvalidValidationSettings(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		validation string
		want       string
	}{
		{
			name:       "memory request above its limit",
			validation: `{"image":"` + monitorTestValidationImage + `","resources":{"requests":{"memory":"4Gi"},"limits":{"memory":"2Gi"}}}`,
			want:       "spec.validation.resources.requests.memory",
		},
		{
			name:       "timeout above the maximum",
			validation: `{"image":"` + monitorTestValidationImage + `","timeout":"2h"}`,
			want:       "spec.validation.timeout",
		},
		{
			name:       "cpu limit above the maximum",
			validation: `{"image":"` + monitorTestValidationImage + `","resources":{"limits":{"cpu":"33"}}}`,
			want:       "spec.validation.resources.limits.cpu",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":%s,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL, tt.validation)
			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, readRespBody(t, resp), tt.want)
		})
	}

	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	valid := `{"image":"` + monitorTestValidationImage + `","resources":{"limits":{"cpu":"4","memory":"8Gi"}},"timeout":"60m"}`
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":%s,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL, valid)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, readRespBody(t, resp))
}

func TestRepositoryMonitorHandlersRejectLegacyValidationCommands(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		method string
		path   string
		body   string
		setup  bool
	}{
		{
			name: "create", method: http.MethodPost, path: "/monitors/repositories",
			body: fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":{"mode":"full","commands":["go test ./..."]},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
		{
			name: "create with mode only", method: http.MethodPost, path: "/monitors/repositories",
			body: fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"validation":{"mode":"full"},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
		{
			name: "update", method: http.MethodPut, path: "/monitors/repositories/repo-monitor?namespace=demo", setup: true,
			body: fmt.Sprintf(`{"spec":{"repoURL":%q,"validation":{"mode":"full","commands":["go test ./..."]},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
		{
			name: "update with mode only", method: http.MethodPut, path: "/monitors/repositories/repo-monitor?namespace=demo", setup: true,
			body: fmt.Sprintf(`{"spec":{"repoURL":%q,"validation":{"mode":"full"},"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			if tt.setup {
				createRepositoryMonitorForHandlerTest(t, app)
			}
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, readRespBody(t, resp), "spec.validation.mode and spec.validation.commands are no longer supported")
		})
	}
}

func TestCreateRepositoryMonitor_RejectsUnsupportedTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		targets string
	}{
		{name: "commit target", targets: `"targets":{"pullRequests":{"enabled":false},"commits":{"enabled":true}}`},
		{name: "pull requests disabled", targets: `"targets":{"pullRequests":{"enabled":false}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					%s,
					"agents":{"reviewer":{"name":"reviewer"}}
				}
			}`, monitorTestRepoURL, tt.targets)

			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

func TestCreateRepositoryMonitor_AllowsRequireGreenCI(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"review":{"requireGreenCI":true},
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestCreateRepositoryMonitor_RejectsUnsupportedPublishConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		publish string
		want    string
	}{
		{name: "unsupported event", publish: `{"event":"APPROVE"}`, want: "only supports COMMENT"},
		{name: "unsupported same head policy", publish: `{"sameHeadPolicy":"replace"}`, want: "sameHeadPolicy must be skip or update"},
		{name: "invalid min priority", publish: `{"inline":{"minPriority":"P4"}}`, want: "minPriority must be one of"},
		{name: "negative max comments", publish: `{"inline":{"maxComments":-1}}`, want: "maxComments must be between 0 and 50"},
		{name: "too many max comments", publish: `{"inline":{"maxComments":51}}`, want: "maxComments must be between 0 and 50"},
		{name: "unsupported mode", publish: `{"mode":"inline_findings"}`, want: "mode must be summary_only"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					"review":{"publish":%s},
					"agents":{"reviewer":{"name":"reviewer"}}
				}
			}`, monitorTestRepoURL, tt.publish)

			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, readRespBody(t, resp), tt.want)
		})
	}
}

func TestRepositoryMonitorMutationsRejectInvalidValues(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		field string
		want  string
	}{
		{name: "negative stale review TTL", field: `"review":{"staleReviewTTL":"-1h"}`, want: "spec.review.staleReviewTTL must not be negative"},
		{name: "zero max failed attempts", field: `"review":{"maxFailedAttempts":0}`, want: "spec.review.maxFailedAttempts must be between 1 and 20"},
		{name: "too many max failed attempts", field: `"review":{"maxFailedAttempts":21}`, want: "spec.review.maxFailedAttempts must be between 1 and 20"},
		{name: "zero failed attempt backoff", field: `"review":{"failedAttemptBackoff":"0s"}`, want: "spec.review.failedAttemptBackoff must be positive and at most 168h"},
		{name: "failed attempt backoff above limit", field: `"review":{"failedAttemptBackoff":"169h","maxFailedAttemptBackoff":"168h"}`, want: "spec.review.failedAttemptBackoff must be positive and at most 168h"},
		{name: "negative max failed attempt backoff", field: `"review":{"maxFailedAttemptBackoff":"-1m"}`, want: "spec.review.maxFailedAttemptBackoff must be positive and at most 168h"},
		{name: "failed attempt backoff cap below base", field: `"review":{"failedAttemptBackoff":"10m","maxFailedAttemptBackoff":"1m"}`, want: "spec.review.maxFailedAttemptBackoff (default 1h) must not be less than spec.review.failedAttemptBackoff (default 1m)"},
		{name: "failed attempt backoff cap below default base", field: `"review":{"maxFailedAttemptBackoff":"30s"}`, want: "spec.review.maxFailedAttemptBackoff (default 1h) must not be less than spec.review.failedAttemptBackoff (default 1m)"},
		{name: "failed attempt backoff base above default cap", field: `"review":{"failedAttemptBackoff":"2h"}`, want: "spec.review.maxFailedAttemptBackoff (default 1h) must not be less than spec.review.failedAttemptBackoff (default 1m)"},
		{name: "not a cron expression", field: `"schedule":"every day"`, want: "spec.schedule is invalid"},
		{name: "minute out of range", field: `"schedule":"61 * * * *"`, want: "spec.schedule is invalid"},
		{name: "unknown time zone", field: `"schedule":"0 * * * *","timeZone":"Mars/Olympus"`, want: "spec.schedule is invalid"},
		{name: "zero every interval", field: `"schedule":"@every 0s"`, want: "@every interval must be at least 1 minute"},
		{name: "negative every interval", field: `"schedule":"@every -5m"`, want: "@every interval must be at least 1 minute"},
		{name: "sub-minute every interval", field: `"schedule":"@every 30s"`, want: "@every interval must be at least 1 minute"},
		{name: "sub-minute every interval in a time zone", field: `"schedule":"@every 1s","timeZone":"America/Los_Angeles"`, want: "@every interval must be at least 1 minute"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			existing := &corev1alpha1.RepositoryMonitor{
				ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "demo"},
				Spec:       corev1alpha1.RepositoryMonitorSpec{RepoURL: monitorTestRepoURL},
			}
			app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, existing)
			spec := fmt.Sprintf(`{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}},%s}`, monitorTestRepoURL, tt.field)
			for _, req := range []struct{ method, path, body string }{
				{http.MethodPost, "/monitors/repositories", `{"name":"repo-monitor","namespace":"demo","spec":` + spec + `}`},
				{http.MethodPut, "/monitors/repositories/existing?namespace=demo", `{"spec":` + spec + `}`},
			} {
				httpReq := httptest.NewRequest(req.method, req.path, strings.NewReader(req.body))
				httpReq.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(httpReq)
				require.NoError(t, err)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode, req.method)
				require.Contains(t, readRespBody(t, resp), tt.want)
			}
			err := handlers.client.Get(context.Background(), crclient.ObjectKey{Namespace: "demo", Name: "repo-monitor"}, &corev1alpha1.RepositoryMonitor{})
			require.True(t, apierrors.IsNotFound(err), "an invalid spec must not create a RepositoryMonitor")
		})
	}
}

func TestCreateRepositoryMonitor_AcceptsStandardSchedules(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	for i, schedule := range []string{"*/15 * * * *", "@hourly", "@every 5m"} {
		body := fmt.Sprintf(`{"name":"monitor-%d","namespace":"demo","spec":{"repoURL":%q,"schedule":%q,"timeZone":"America/Los_Angeles","agents":{"reviewer":{"name":"reviewer"}}}}`, i, monitorTestRepoURL, schedule)
		req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode, readRespBody(t, resp))
	}
}

func TestCreateRepositoryMonitor_AcceptsSafePublishConfig(t *testing.T) {
	t.Parallel()
	forgeSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "forge", Namespace: "demo"},
		Data:       map[string][]byte{"token": []byte("test-token")},
	}
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, forgeSecret)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"forgeCredentialRef":{"name":"forge"},
			"review":{"publish":{
				"enabled":true,
				"mode":"summary_with_inline_findings",
				"event":"COMMENT",
				"postPassed":true,
				"sameHeadPolicy":"skip",
				"inline":{"enabled":true,"minPriority":"P2","maxComments":10}
			}},
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created corev1alpha1.RepositoryMonitor
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	require.True(t, created.Spec.Review.Publish.Enabled)
	require.Equal(t, "COMMENT", created.Spec.Review.Publish.Event)
	require.NotNil(t, created.Spec.Review.Publish.PostPassed)
	require.True(t, *created.Spec.Review.Publish.PostPassed)
}

func TestRepositoryMonitorHandlers_ControllerMutationsRequireForgeCredential(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		enabled bool
		repair  bool
		forge   *corev1.LocalObjectReference
		want    int
	}{
		{name: "missing reference", enabled: true, want: http.StatusBadRequest},
		{name: "blank reference", enabled: true, forge: &corev1.LocalObjectReference{Name: " "}, want: http.StatusBadRequest},
		{name: "valid reference", enabled: true, forge: &corev1.LocalObjectReference{Name: "forge"}, want: http.StatusOK},
		{name: "agentless repair missing reference", repair: true, want: http.StatusBadRequest},
		{name: "agentless repair blank reference", repair: true, forge: &corev1.LocalObjectReference{Name: " "}, want: http.StatusBadRequest},
		{name: "agentless repair valid reference", repair: true, forge: &corev1.LocalObjectReference{Name: "forge"}, want: http.StatusOK},
		{name: "read-only publication disabled", want: http.StatusOK},
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, tt := range tests {
			t.Run(method+"/"+tt.name, func(t *testing.T) {
				forgeSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "forge", Namespace: "demo"},
					Data:       map[string][]byte{"token": []byte("test-token")},
				}
				app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, forgeSecret)
				path := "/monitors/repositories"
				want := tt.want
				if method == http.MethodPut {
					createRepositoryMonitorForHandlerTest(t, app)
					path += "/repo-monitor?namespace=demo"
				} else if want == http.StatusOK {
					want = http.StatusCreated
				}
				spec := corev1alpha1.RepositoryMonitorSpec{
					RepoURL:            monitorTestRepoURL,
					ForgeCredentialRef: tt.forge,
					Agents: corev1alpha1.RepositoryMonitorAgents{
						Reviewer: &corev1alpha1.AgentReference{Name: "reviewer"},
					},
					Review: corev1alpha1.RepositoryMonitorReviewSpec{
						Publish: corev1alpha1.RepositoryMonitorReviewPublishSpec{Enabled: tt.enabled},
					},
				}
				spec.Repair.Enabled = tt.repair
				body, err := json.Marshal(CreateRepositoryMonitorRequest{Name: "repo-monitor", Namespace: "demo", Spec: spec})
				require.NoError(t, err)
				req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(req)
				require.NoError(t, err)
				require.Equal(t, want, resp.StatusCode)
				if want == http.StatusBadRequest {
					require.Contains(t, readRespBody(t, resp), "spec.forgeCredentialRef is required")
				} else {
					var monitor corev1alpha1.RepositoryMonitor
					require.NoError(t, json.NewDecoder(resp.Body).Decode(&monitor))
					require.Equal(t, tt.enabled, monitor.Spec.Review.Publish.Enabled)
					require.Equal(t, tt.repair, monitor.Spec.Repair.Enabled)
					require.Equal(t, tt.forge, monitor.Spec.ForgeCredentialRef)
				}
			})
		}
	}
}

func TestCreateRepositoryMonitor_RejectsUnsupportedReviewerAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		agent    *corev1alpha1.Agent
		reviewer string
		want     string
	}{
		{name: "missing agent", reviewer: "missing-reviewer", want: "not found"},
		{
			name:     "missing runtime",
			agent:    &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "no-runtime", Namespace: "demo"}},
			reviewer: "no-runtime",
			want:     "must use a built-in claude, codex, or opencode runtime",
		},
		{
			name:     "copilot runtime",
			agent:    repositoryMonitorHandlerTestAgent("copilot-reviewer", corev1alpha1.AgentRuntimeCopilot),
			reviewer: "copilot-reviewer",
			want:     "is not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []crclient.Object
			if tt.agent != nil {
				objects = append(objects, tt.agent)
			}
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, objects...)
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					"agents":{"reviewer":{"name":%q}}
				}
			}`, monitorTestRepoURL, tt.reviewer)

			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, readRespBody(t, resp), tt.want)
		})
	}
}

func TestCreateRepositoryMonitor_AllowsCodexReviewer(t *testing.T) {
	t.Parallel()
	reviewer := repositoryMonitorHandlerTestAgent("codex-reviewer", corev1alpha1.AgentRuntimeCodex)
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, reviewer)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"codex-reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestCreateRepositoryMonitor_AllowsOpenCodeReadOnlyAgents(t *testing.T) {
	t.Parallel()
	tests := []struct {
		role                string
		pullRequestsEnabled bool
		issuesEnabled       bool
	}{
		{role: "reviewer", pullRequestsEnabled: true},
		{role: "triager", issuesEnabled: true},
		{role: "researcher", issuesEnabled: true},
		{role: "planner", issuesEnabled: true},
	}

	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			agentName := "opencode-" + tt.role
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, repositoryMonitorHandlerTestOpenCodeAgent(agentName))
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					"targets":{"pullRequests":{"enabled":%t},"issues":{"enabled":%t}},
					"agents":{%q:{"name":%q}}
				}
			}`, monitorTestRepoURL, tt.pullRequestsEnabled, tt.issuesEnabled, tt.role, agentName)

			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusCreated, resp.StatusCode, readRespBody(t, resp))
		})
	}
}

func TestCreateRepositoryMonitor_RejectsInvalidOpenCodeReadOnlyAgent(t *testing.T) {
	t.Parallel()
	reviewer := repositoryMonitorHandlerTestOpenCodeAgent("invalid-opencode-reviewer")
	reviewer.Spec.Model.Name = "openai/"
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, reviewer)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"invalid-opencode-reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "invalid OpenCode configuration")
}

func TestRepositoryMonitorAcceptsCodexIssueReadOnlyAgents(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"triager", "researcher", "planner"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			agent := repositoryMonitorHandlerTestAgent("codex-agent", corev1alpha1.AgentRuntimeCodex)
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, agent)
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
					"agents":{%q:{"name":"codex-agent"}}
				}
			}`, monitorTestRepoURL, role)
			for _, request := range []struct {
				method string
				path   string
				status int
			}{
				{method: http.MethodPost, path: "/monitors/repositories", status: http.StatusCreated},
				{method: http.MethodPut, path: "/monitors/repositories/repo-monitor?namespace=demo", status: http.StatusOK},
			} {
				req := httptest.NewRequest(request.method, request.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(req)
				require.NoError(t, err)
				require.Equal(t, request.status, resp.StatusCode, readRespBody(t, resp))
			}
		})
	}
}

func TestCreateRepositoryMonitor_RejectsBuiltInReviewerSecretRef(t *testing.T) {
	t.Parallel()
	reviewer := repositoryMonitorHandlerTestAgent("secret-reviewer", corev1alpha1.AgentRuntimeClaude)
	reviewer.Spec.SecretRef = &corev1.LocalObjectReference{Name: "provider-credential"}
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, reviewer)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"secret-reviewer"}}
		}
	}`, monitorTestRepoURL)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "must omit spec.secretRef")
}

func createRepositoryMonitorForHandlerTest(t *testing.T, app *fiber.App) {
	t.Helper()
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestCreateRepositoryMonitor_RejectsNonGitHubAndCredentialURLs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		repoURL string
	}{
		{name: "non GitHub HTTPS host", repoURL: "https://evil.example/orka-agents/orka"},
		{name: "HTTPS credentials", repoURL: "https://token@github.com/orka-agents/orka"},
		{name: "non GitHub SSH host", repoURL: "git@evil.example:orka-agents/orka.git"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			body := fmt.Sprintf(`{
				"name":"repo-monitor",
				"namespace":"demo",
				"spec":{
					"repoURL":%q,
					"agents":{"reviewer":{"name":"reviewer"}}
				}
			}`, tt.repoURL)

			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

func TestRepositoryMonitorActions_ContextTokenAuthorization(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	createBody := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"reviewer"}}
		}
	}`, monitorTestRepoURL)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		scope  string
		want   int
	}{
		{
			name:   "list allowed with monitor read scope",
			method: http.MethodGet,
			path:   "/monitors/repositories?namespace=demo",
			scope:  ContextTokenScopeMonitorsRead,
			want:   http.StatusOK,
		},
		{
			name:   "list denied without monitor read scope",
			method: http.MethodGet,
			path:   "/monitors/repositories?namespace=demo",
			scope:  ContextTokenScopeSecurityRead,
			want:   http.StatusForbidden,
		},
		{
			name:   "create allowed with monitor write scope",
			method: http.MethodPost,
			path:   "/monitors/repositories",
			body:   createBody,
			scope:  ContextTokenScopeMonitorsWrite,
			want:   http.StatusCreated,
		},
		{
			name:   "create denied without monitor write scope",
			method: http.MethodPost,
			path:   "/monitors/repositories",
			body:   createBody,
			scope:  ContextTokenScopeMonitorsRead,
			want:   http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce)
			token := issueTestContextToken(t, provider, nil, map[string]any{"scope": tt.scope})
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, tt.want, resp.StatusCode)
		})
	}
}

func TestCreateRepositoryMonitor_ContextTokenAgentScopeRejectsExtraAgents(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	createBody := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{
				"reviewer":{"name":"reviewer"},
				"repairer":{"name":"repairer"},
				"planner":{"name":"planner"}
			}
		}
	}`, monitorTestRepoURL)

	tests := []struct {
		name               string
		transactionContext map[string]any
		want               int
	}{
		{
			name: "denies extra agent outside single agent context",
			transactionContext: map[string]any{
				"agent": "demo/reviewer",
			},
			want: http.StatusForbidden,
		},
		{
			name: "allows extra agent when allowed agents covers it",
			transactionContext: map[string]any{
				"agent":         "demo/reviewer",
				"allowedAgents": []any{"demo/reviewer", "demo/repairer", "demo/planner"},
			},
			want: http.StatusCreated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, _ := setupRepositoryMonitorHandlers(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, repositoryMonitorHandlerTestAgent("planner", corev1alpha1.AgentRuntimeClaude))
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeMonitorsWrite,
				"tctx":  tt.transactionContext,
			})
			req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(createBody))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, tt.want, resp.StatusCode)
		})
	}
}

func TestCreateRepositoryMonitor_ContextTokenAgentScopeAuthorizesBeforeReviewerLookup(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, _ := setupRepositoryMonitorHandlers(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"agents":{"reviewer":{"name":"missing-reviewer"}}
		}
	}`, monitorTestRepoURL)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeMonitorsWrite,
		"tctx": map[string]any{
			"agent": "demo/reviewer",
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.NotContains(t, readRespBody(t, resp), "missing-reviewer")
}

func TestCreateRepositoryMonitor_RejectsUnsupportedIssueReadOnlyAgent(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff,
		repositoryMonitorHandlerTestAgent("copilot-planner", corev1alpha1.AgentRuntimeCopilot),
	)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"planner":{"name":"copilot-planner"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	responseBody := readRespBody(t, resp)
	require.Contains(t, responseBody, "spec.agents.planner")
	require.Contains(t, responseBody, "not supported")
	require.Contains(t, responseBody, "use claude, codex, or opencode")
}

func TestRepositoryMonitorPullRequestCommandTargetSHARequirement(t *testing.T) {
	t.Parallel()
	for _, intent := range []string{finishReasonStop, commandIntentResume} {
		if repositoryMonitorPullRequestCommandRequiresTargetSHA(CreateRepositoryMonitorCommandRequest{Kind: repositoryMonitorTargetKindPullRequest, Intent: intent}) {
			t.Fatalf("%s unexpectedly requires targetSHA", intent)
		}
	}
	if !repositoryMonitorPullRequestCommandRequiresTargetSHA(CreateRepositoryMonitorCommandRequest{Kind: repositoryMonitorTargetKindPullRequest, Intent: "review"}) {
		t.Fatal("review should require targetSHA")
	}
}

func TestGetRepositoryMonitorImplementationPatchPreview(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.CreateImplementationJob(t.Context(), &store.ImplementationJob{
		ID:               "impl-preview",
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		IssueNumber:      42,
		Phase:            "patch_ready",
		TaskName:         "impl-task",
		PatchArtifactID:  "orka-issue-42-summary.json",
	}))
	artifact := []byte(`{"schemaVersion":"orka.patch.v1","patchArtifactID":"orka-issue-42.diff","changedFiles":["internal/x.go"]}`)
	require.NoError(t, handlers.artifactStore.SaveArtifact(t.Context(), store.SaveArtifactRequest{Owner: store.ArtifactOwner{Namespace: "demo", TaskName: "impl-task"}, Filename: "orka-issue-42-summary.json", ContentType: "application/json", Data: artifact}))

	req := httptest.NewRequest(http.MethodGet, "/monitors/implementation-jobs/impl-preview/patch-preview?namespace=demo", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var result map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Equal(t, "application/json", result["contentType"])
	patch, ok := result["patch"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "orka.patch.v1", patch["schemaVersion"])
}

func TestCreateRepositoryMonitorCommandEventRejectsIssueTargetSHA(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{MonitorNamespace: "demo", MonitorName: "repo-monitor", Kind: repositoryMonitorTargetKindIssue, ItemKey: "13", Number: 13, State: "open", SnapshotDigest: "sha256:issue13"}))
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":13,"intent":"plan","targetSHA":"not-for-issues"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "targetSHA is only supported")
}

func TestCreateRepositoryMonitorCommandEventQueuesRun(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindIssue,
		ItemKey:          "7",
		Number:           7,
		State:            "open",
		SnapshotDigest:   "sha256:issue7",
	}))
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":7,"intent":"plan"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var command store.CommandEvent
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&command))
	require.Equal(t, "api", command.Source)
	require.Equal(t, "orka-agents/orka", command.Repo)
	require.Equal(t, "plan", command.Intent)
	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: "issue", TargetNumber: 7, Limit: 10})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, command.ID, runs[0].CommandEventID)

	actions, _, err := handlers.repositoryMonitorStore.ListWorkActions(t.Context(), store.WorkActionFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: "issue", TargetNumber: 7, DesiredAction: "plan", Limit: 10})
	require.NoError(t, err)
	require.Len(t, actions, 1)
	require.Equal(t, command.ID, actions[0].CommandEventID)
	require.Equal(t, runs[0].ID, actions[0].RunID)
	require.Equal(t, "queued", actions[0].Status)

	listReq := httptest.NewRequest(http.MethodGet, "/monitors/work-actions?namespace=demo&name=repo-monitor&kind=issue&number=7", nil)
	listResp, err := app.Test(listReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	var listed struct {
		Items []store.WorkAction `json:"items"`
	}
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&listed))
	require.Len(t, listed.Items, 1)
}

func TestCreateRepositoryMonitorCommandEventAcceptsSameHeadFixCIRequests(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name              string
		nextNumber        int64
		priorRunPhase     string
		priorActionStatus string
	}{
		{name: "retry after failed run", nextNumber: 12, priorRunPhase: "failed", priorActionStatus: "failed"},
		{name: "retry after succeeded run", nextNumber: 12, priorRunPhase: "succeeded", priorActionStatus: "completed"},
		{name: "different target while first is active", nextNumber: 13},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			createRepositoryMonitorForHandlerTest(t, app)
			for _, number := range []int64{12, 13} {
				require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
					MonitorNamespace: "demo",
					MonitorName:      "repo-monitor",
					Kind:             "pull_request",
					ItemKey:          fmt.Sprint(number),
					Number:           number,
					State:            "open",
					HeadSHA:          "same-head",
				}))
			}
			createCommand := func(number int64) store.CommandEvent {
				t.Helper()
				body := fmt.Sprintf(`{"kind":"pull_request","number":%d,"intent":"fix_ci","targetSHA":"same-head"}`, number)
				req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(req)
				require.NoError(t, err)
				responseBody := readRespBody(t, resp)
				require.Equal(t, http.StatusCreated, resp.StatusCode, responseBody)
				var command store.CommandEvent
				require.NoError(t, json.Unmarshal([]byte(responseBody), &command))
				require.Equal(t, "accepted", command.Status)
				require.Equal(t, "api", command.Source)
				require.Equal(t, "orka-api", command.Author)
				require.Equal(t, "fix_ci", command.Intent)
				require.Equal(t, number, command.Number)
				require.Equal(t, "same-head", command.HeadSHA)
				return command
			}

			first := createCommand(12)
			runFilter := store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", Limit: 10}
			runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), runFilter)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, first.ID, runs[0].CommandEventID)
			require.Equal(t, "queued", runs[0].Phase)
			actionFilter := store.WorkActionFilter{Namespace: "demo", MonitorName: "repo-monitor", DesiredAction: "fix_ci", Limit: 10}
			actions, _, err := handlers.repositoryMonitorStore.ListWorkActions(t.Context(), actionFilter)
			require.NoError(t, err)
			require.Len(t, actions, 1)
			require.Equal(t, first.ID, actions[0].CommandEventID)
			require.Equal(t, "queued", actions[0].Status)
			if tt.priorRunPhase != "" {
				completedAt := time.Now()
				first.Status = "processed"
				require.NoError(t, handlers.repositoryMonitorStore.UpdateCommandEvent(t.Context(), &first))
				runs[0].Phase = tt.priorRunPhase
				runs[0].CompletedAt = &completedAt
				require.NoError(t, handlers.repositoryMonitorStore.UpdateMonitorRun(t.Context(), &runs[0]))
				actions[0].Status = tt.priorActionStatus
				actions[0].Phase = tt.priorActionStatus
				actions[0].CompletedAt = &completedAt
				require.NoError(t, handlers.repositoryMonitorStore.UpdateWorkAction(t.Context(), &actions[0]))
			}

			second := createCommand(tt.nextNumber)
			require.NotEqual(t, first.ID, second.ID)
			require.NotEqual(t, first.DedupeKey, second.DedupeKey)
			require.NotEqual(t, first.IdempotencyKey, second.IdempotencyKey)
			commands, _, err := handlers.repositoryMonitorStore.ListCommandEvents(t.Context(), store.CommandEventFilter{Namespace: "demo", MonitorName: "repo-monitor", Intent: "fix_ci", Limit: 10})
			require.NoError(t, err)
			require.Len(t, commands, 2)
			runs, _, err = handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), runFilter)
			require.NoError(t, err)
			require.Len(t, runs, 2)
			actionFilter.CommandEventID = second.ID
			actions, _, err = handlers.repositoryMonitorStore.ListWorkActions(t.Context(), actionFilter)
			require.NoError(t, err)
			require.Len(t, actions, 1)
			require.Equal(t, "queued", actions[0].Status)
			require.NotEmpty(t, actions[0].RunID)
			require.Empty(t, actions[0].DependsOnActionID)
			queuedRun, err := handlers.repositoryMonitorStore.GetMonitorRun(t.Context(), "demo", actions[0].RunID)
			require.NoError(t, err)
			require.Equal(t, second.ID, queuedRun.CommandEventID)
			require.Equal(t, "queued", queuedRun.Phase)
			require.Equal(t, tt.nextNumber, queuedRun.TargetNumber)
			require.Equal(t, "same-head", queuedRun.TargetSHA)
		})
	}
}

func TestCreateRepositoryMonitorCommandEventRequiresInventoryForIssuePlan(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":8,"intent":"plan"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "must be present in monitor inventory")
}

func TestCreateRepositoryMonitorCommandEventBlocksGuardedTarget(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"policy":{"protectedLabels":["security-sensitive"]},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindIssue,
		ItemKey:          "9",
		Number:           9,
		State:            "open",
		LabelsJSON:       `["security-sensitive"]`,
		SnapshotDigest:   "sha256:guarded",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":9,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var command store.CommandEvent
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&command))
	require.Equal(t, githubCommandStatusBlocked, command.Status)
	require.Contains(t, command.Error, "security-sensitive")
	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: repositoryMonitorTargetKindIssue, TargetNumber: 9, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, runs)
	actions, _, err := handlers.repositoryMonitorStore.ListWorkActions(t.Context(), store.WorkActionFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: repositoryMonitorTargetKindIssue, TargetNumber: 9, Limit: 10})
	require.NoError(t, err)
	require.Len(t, actions, 1)
	require.Empty(t, actions[0].RunID)
}

func TestCreateRepositoryMonitorCommandEventRejectsIssueOutsideLabelScope(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true,"excludeLabels":["blocked"]}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindIssue,
		ItemKey:          "11",
		Number:           11,
		State:            "open",
		LabelsJSON:       `["blocked"]`,
		SnapshotDigest:   "sha256:blocked",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":11,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "outside issue label scope")
}

func TestCreateRepositoryMonitorCommandEventResumesAnUninventoriedStoppedIssue(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true,"includeLabels":["orka"]}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindIssue,
		ItemKey:          "12",
		Number:           12,
		WorkflowPhase:    "blocked",
		SkipReason:       "stopped_by_command",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":12,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "command target must be open")

	req = httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":12,"intent":"resume"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Less(t, resp.StatusCode, http.StatusBadRequest, readRespBody(t, resp))
}

func TestCreateRepositoryMonitorCommandEventRejectsClosedTarget(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},"agents":{}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindIssue,
		ItemKey:          "10",
		Number:           10,
		State:            "closed",
		SnapshotDigest:   "sha256:closed",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"issue","number":10,"intent":"implement"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "must be open")
	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: repositoryMonitorTargetKindIssue, TargetNumber: 10, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, runs)
}

func TestCreateRepositoryMonitorCommandEventRequiresPRTargetSHA(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindPullRequest,
		ItemKey:          "12",
		Number:           12,
		State:            "open",
		HeadSHA:          "current-head",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"pull_request","number":12,"intent":"review"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "targetSHA is required")
	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: repositoryMonitorTargetKindPullRequest, TargetNumber: 12, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, runs)
}

func TestCreateRepositoryMonitorCommandEventRequiresForgeCredentialForUpdateBranch(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindPullRequest,
		ItemKey:          "12",
		Number:           12,
		State:            "open",
		HeadSHA:          "current-head",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"pull_request","number":12,"intent":"update_branch","targetSHA":"current-head"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "spec.forgeCredentialRef is required")
	runs, _, err := handlers.repositoryMonitorStore.ListMonitorRuns(t.Context(), store.MonitorRunFilter{Namespace: "demo", MonitorName: "repo-monitor", TargetKind: repositoryMonitorTargetKindPullRequest, TargetNumber: 12, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, runs)
}

func TestCreateRepositoryMonitorCommandEventRejectsStalePRTargetSHA(t *testing.T) {
	t.Parallel()
	app, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	require.NoError(t, handlers.repositoryMonitorStore.UpsertMonitorItem(t.Context(), &store.MonitorItem{
		MonitorNamespace: "demo",
		MonitorName:      "repo-monitor",
		Kind:             repositoryMonitorTargetKindPullRequest,
		ItemKey:          "12",
		Number:           12,
		State:            "open",
		HeadSHA:          "current-head",
	}))

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"pull_request","number":12,"intent":"review","targetSHA":"stale-head"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "targetSHA must match")
}

func TestCreateRepositoryMonitorCommandEventRequiresInventoryForPR(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{"name":"repo-monitor","namespace":"demo","spec":{"repoURL":%q,"agents":{"reviewer":{"name":"reviewer"}}}}`, monitorTestRepoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createResp.StatusCode)

	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories/repo-monitor/commands?namespace=demo", strings.NewReader(`{"kind":"pull_request","number":7,"intent":"review"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "must be present in monitor inventory")
}

func TestCreateRepositoryMonitor_IgnoresReviewerWhenPullRequestsDisabled(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
	body := fmt.Sprintf(`{
		"name":"issue-only",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"reviewer":{"name":"unused-missing-reviewer"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestCreateRepositoryMonitor_RejectsCopilotImplementer(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff,
		repositoryMonitorHandlerTestAgent("copilot-implementer", corev1alpha1.AgentRuntimeCopilot),
	)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"implementer":{"name":"copilot-implementer"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "cannot use copilot")
}

func TestCreateRepositoryMonitor_IgnoresPlannerWhenPlanningDisabled(t *testing.T) {
	t.Parallel()
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff,
		repositoryMonitorHandlerTestAgent("disabled-codex-planner", corev1alpha1.AgentRuntimeCodex),
	)
	body := fmt.Sprintf(`{
		"name":"issue-only",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"planner":{"name":"disabled-codex-planner"}},
			"issueWorkflow":{"planning":{"enabled":false}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestCreateRepositoryMonitor_RejectsRuntimeRefImplementer(t *testing.T) {
	t.Parallel()
	custom := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-implementer", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{
			RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "external-runtime"},
		}},
	}
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, custom)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"implementer":{"name":"custom-implementer"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "cannot use runtimeRef")
}

func TestCreateRepositoryMonitor_RejectsRuntimeRefReadOnlyAgent(t *testing.T) {
	t.Parallel()
	custom := repositoryMonitorHandlerTestAgent("custom-planner", corev1alpha1.AgentRuntimeClaude)
	custom.Spec.Runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "external-runtime"}
	app, _ := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff, custom)
	body := fmt.Sprintf(`{
		"name":"repo-monitor",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"targets":{"pullRequests":{"enabled":false},"issues":{"enabled":true}},
			"agents":{"planner":{"name":"custom-planner"}}
		}
	}`, monitorTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/monitors/repositories", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, readRespBody(t, resp), "cannot use runtimeRef")
}
