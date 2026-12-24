/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const (
	securityTestRepoURL   = "https://github.com/sozercan/actions-test"
	securityTestRepoPRURL = securityTestRepoURL + "/pull/99"
)

func securityRuntimeTestAgent(name string) *corev1alpha1.Agent {
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{
			Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: &contract,
		}},
	}
}

func securityExternalRuntimeTestFixtures(
	agentName string,
	workspaceIntent corev1alpha1.WorkspaceIntent,
	allowedTools []string,
) (*corev1alpha1.Agent, *corev1alpha1.AgentRuntime) {
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	runtimeName := agentName + "-runtime"
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: agentName, Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{
			RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: runtimeName},
		}},
	}, &corev1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: runtimeName, Namespace: "demo"},
		Spec: corev1alpha1.AgentRuntimeRegistrySpec{
			ContractVersion: &contract,
			Capabilities: &corev1alpha1.AgentRuntimeCapabilitiesSpec{
				Profile: &corev1alpha1.AgentRuntimeProfileSpec{
					ProviderKind: "codex", Model: "gpt-5.6", WorkspaceIntent: workspaceIntent,
				},
				MCPPolicy: &corev1alpha1.AgentRuntimeMCPPolicySpec{
					AllowedTools:          append([]string{}, allowedTools...),
					DisallowedTools:       []string{},
					ApprovalRequiredTools: []string{},
				},
			},
		},
	}
}

func securityExternalRuntimePolicySkew(
	scheme *runtime.Scheme,
	agentName string,
	workspaceIntent corev1alpha1.WorkspaceIntent,
	currentAllowedTools []string,
	objects ...client.Object,
) (*corev1alpha1.Agent, *corev1alpha1.AgentRuntime, client.Reader) {
	agent, cachedRuntime := securityExternalRuntimeTestFixtures(agentName, workspaceIntent, []string{"revoked_tool"})
	_, currentRuntime := securityExternalRuntimeTestFixtures(agentName, workspaceIntent, currentAllowedTools)
	apiReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(agent.DeepCopy(), currentRuntime).
		WithObjects(objects...).
		Build()
	return agent, cachedRuntime, apiReader
}

type securityRuntimePolicySkewReader struct {
	client.Reader
	policyReader client.Reader
}

func (r securityRuntimePolicySkewReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*corev1alpha1.AgentRuntime); ok {
		return r.policyReader.Get(ctx, key, object, opts...)
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func TestSecurityRepositoryActions_ContextTokenAuthorization(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")

	createBody := fmt.Sprintf(`{
		"name":"scan-create",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		scope  string
		want   int
	}{
		{
			name:   "list allowed with security read scope",
			method: http.MethodGet,
			path:   "/security/repositories?namespace=demo",
			scope:  ContextTokenScopeSecurityRead,
			want:   http.StatusOK,
		},
		{
			name:   "list denied without security read scope",
			method: http.MethodGet,
			path:   "/security/repositories?namespace=demo",
			scope:  ContextTokenScopeSecurityWrite,
			want:   http.StatusForbidden,
		},
		{
			name:   "create allowed with security write scope",
			method: http.MethodPost,
			path:   "/security/repositories",
			body:   createBody,
			scope:  ContextTokenScopeSecurityWrite,
			want:   http.StatusCreated,
		},
		{
			name:   "create denied without security write scope",
			method: http.MethodPost,
			path:   "/security/repositories",
			body:   createBody,
			scope:  ContextTokenScopeSecurityRead,
			want:   http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := setupSecurityHandlersWithAuthz(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce)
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

func setupSecurityHandlersWithAuthz(t *testing.T, ctxTokenConfig ContextTokenConfig, mode string, objs ...runtime.Object) *fiber.App {
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, mode, objs...)
	return app
}

func setupSecurityHandlersWithAuthzFixture(t *testing.T, ctxTokenConfig ContextTokenConfig, mode string, objs ...runtime.Object) (*fiber.App, *Handlers) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryScan{}).
		WithRuntimeObjects(objs...).
		Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{
		Mode: mode,
	})
	require.NoError(t, err)

	handlers := NewHandlers(HandlersConfig{
		Client:                    fakeClient,
		SecurityStore:             securityStore,
		ContextTokenAuthorization: authz,
	})

	app := fiber.New()
	app.Use(NewAuthMiddleware(handlers.client, AuthConfig{ContextTokens: ctxTokenConfig}))
	app.Post("/security/repositories", handlers.CreateRepositoryScan)
	app.Get("/security/repositories", handlers.ListRepositoryScans)
	app.Get("/security/repositories/:name", handlers.GetRepositoryScan)
	app.Put("/security/repositories/:name", handlers.UpdateRepositoryScan)
	app.Delete("/security/repositories/:name", handlers.DeleteRepositoryScan)
	app.Get("/security/repositories/:name/threat-model", handlers.GetThreatModel)
	app.Put("/security/repositories/:name/threat-model", handlers.UpdateThreatModel)
	app.Get("/security/repositories/:name/scans", handlers.ListSecurityScanRuns)
	app.Post("/security/repositories/:name/scans", handlers.CreateManualSecurityScan)
	app.Get("/security/repositories/:name/findings", handlers.ListSecurityFindings)
	app.Get("/security/findings/:id", handlers.GetSecurityFinding)
	app.Get("/security/findings/:id/patches", handlers.ListSecurityPatchProposals)
	app.Post("/security/findings/:id/dismiss", handlers.DismissSecurityFinding)
	app.Post("/security/findings/:id/reopen", handlers.ReopenSecurityFinding)
	app.Post("/security/findings/:id/validate", handlers.ValidateSecurityFinding)
	app.Post("/security/findings/:id/patch", handlers.GenerateSecurityPatch)
	app.Post("/security/findings/:id/pull-request", handlers.CreateSecurityPullRequest)
	return app, handlers
}

func TestGenerateSecurityPatch_ContextTokenTransactionContextAuthorization(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL

	tests := []struct {
		name string
		tctx map[string]any
		want int
	}{
		{
			name: "matching repo branch and agent creates governed patch",
			tctx: map[string]any{
				"namespace":     "demo",
				"repo":          repoURL,
				"branch":        "main",
				"agent":         "demo/patch",
				"allowedAgents": []any{"demo/patch"},
			},
			want: http.StatusCreated,
		},
		{
			name: "mismatched repo denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      "https://github.com/sozercan/other",
				"branch":    "main",
				"agent":     "demo/patch",
			},
			want: http.StatusForbidden,
		},
		{
			name: "mismatched branch denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "release",
				"agent":     "demo/patch",
			},
			want: http.StatusForbidden,
		},
		{
			name: "mismatched agent denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "main",
				"agent":     "demo/analysis",
			},
			want: http.StatusForbidden,
		},
		{
			name: "disallowed allowed agents denied",
			tctx: map[string]any{
				"namespace":     "demo",
				"repo":          repoURL,
				"branch":        "main",
				"allowedAgents": []any{"demo/analysis"},
			},
			want: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patchAgent := corev1alpha1.AgentReference{Name: "patch"}
			scan := &corev1alpha1.RepositoryScan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "scan-1",
					Namespace: "demo",
				},
				Spec: corev1alpha1.RepositoryScanSpec{
					RepoURL:                      repoURL,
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

			ctx := context.Background()
			require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
				ID:             "finding-1",
				Namespace:      "demo",
				RepositoryScan: "scan-1",
				ScanRunID:      "scan-run-1",
				Fingerprint:    "fp-1",
				Title:          "Command injection",
				Summary:        "Unsanitized user input reaches shell execution.",
				Severity:       "critical",
				Confidence:     "high",
				State:          "validated",
				RootCause:      "Shell command arguments are concatenated directly.",
				Remediation:    "Use argument arrays and validate inputs.",
			}))

			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeSecretsCredentialsRead,
				"tctx":  tt.tctx,
			})
			req := httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/patch?namespace=demo", nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, tt.want, resp.StatusCode)

			if tt.want == http.StatusCreated {
				var tasks corev1alpha1.TaskList
				require.NoError(t, handlers.client.List(ctx, &tasks, client.InNamespace("demo")))
				require.Len(t, tasks.Items, 1)
				require.NotNil(t, tasks.Items[0].Spec.AgentRuntime)
				require.Equal(t, []string{"read_evidence"}, tasks.Items[0].Spec.AgentRuntime.AllowedTools)
				proposals, err := handlers.securityStore.ListPatchProposals(ctx, "demo", "finding-1")
				require.NoError(t, err)
				require.Len(t, proposals, 1)
			}
		})
	}
}

func TestCreateManualSecurityScan_ContextTokenTransactionContextAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL

	tests := []struct {
		name               string
		scanRef            string
		validationAgentRef *corev1alpha1.AgentReference
		tctx               map[string]any
	}{
		{
			name: "mismatched repo denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      "https://github.com/sozercan/other",
				"branch":    "main",
				"agent":     "demo/analysis",
			},
		},
		{
			name: "mismatched branch denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "release",
				"agent":     "demo/analysis",
			},
		},
		{
			name:    "mismatched ref denied",
			scanRef: "refs/tags/allowed",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "main",
				"ref":       "refs/tags/disallowed",
				"agent":     "demo/analysis",
			},
		},
		{
			name:    "branch-only token denies ref checkout",
			scanRef: "refs/tags/allowed",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "main",
				"agent":     "demo/analysis",
			},
		},
		{
			name: "mismatched agent denied",
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "main",
				"agent":     "demo/other",
			},
		},
		{
			name:               "analysis-only token denies distinct validation agent",
			validationAgentRef: &corev1alpha1.AgentReference{Name: "validator"},
			tctx: map[string]any{
				"namespace": "demo",
				"repo":      repoURL,
				"branch":    "main",
				"agent":     "demo/analysis",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scan := &corev1alpha1.RepositoryScan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "scan-1",
					Namespace: "demo",
				},
				Spec: corev1alpha1.RepositoryScanSpec{
					RepoURL:            repoURL,
					Branch:             "main",
					Ref:                tt.scanRef,
					AnalysisAgentRef:   corev1alpha1.AgentReference{Name: "analysis"},
					ValidationAgentRef: tt.validationAgentRef,
				},
			}
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite,
				"tctx":  tt.tctx,
			})
			req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-1/scans?namespace=demo", nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			var tasks corev1alpha1.TaskList
			require.NoError(t, handlers.client.List(context.Background(), &tasks, client.InNamespace("demo")))
			require.Empty(t, tasks.Items)
		})
	}
}

func TestCreateManualSecurityScan_ContextTokenDeniesValidatorModelMismatch(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:            repoURL,
			Branch:             "main",
			AnalysisAgentRef:   corev1alpha1.AgentReference{Name: "analysis"},
			ValidationAgentRef: &corev1alpha1.AgentReference{Name: "validator"},
		},
	}
	analysisAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "analysis", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: "gpt-4o-mini"},
		},
	}
	validatorAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "validator", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: "gpt-5-restricted"},
		},
	}
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, analysisAgent, validatorAgent)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx": map[string]any{
			"namespace": "demo",
			"repo":      repoURL,
			"branch":    "main",
			"model":     "gpt-4o-mini",
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-1/scans?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	var tasks corev1alpha1.TaskList
	require.NoError(t, handlers.client.List(context.Background(), &tasks, client.InNamespace("demo")))
	require.Empty(t, tasks.Items)
}

func TestCreateAndUpdateRepositoryScan_ContextTokenDeniesValidatorModelMismatch(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL

	existing := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-existing",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          repoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "analysis", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "gpt-4o-mini"},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
		},
	}
	validatorAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "validator", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "gpt-5-restricted"},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
		},
	}
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, existing, analysisAgent, validatorAgent)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx": map[string]any{
			"namespace": "demo",
			"repo":      repoURL,
			"branch":    "main",
			"model":     "gpt-4o-mini",
		},
	})

	createBody := fmt.Sprintf(`{"name":"scan-new","namespace":"demo","spec":{"repoURL":%q,"branch":"main","analysisAgentRef":{"name":"analysis"},"validationAgentRef":{"name":"validator"}}}`, repoURL)
	createReq := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set(TransactionTokenHeaderName, token)
	createResp, err := app.Test(createReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, createResp.StatusCode)

	updateBody := fmt.Sprintf(`{"spec":{"repoURL":%q,"branch":"main","analysisAgentRef":{"name":"analysis"},"validationAgentRef":{"name":"validator"}}}`, repoURL)
	updateReq := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-existing?namespace=demo", strings.NewReader(updateBody))
	updateReq.Header.Set("Content-Type", "application/json")
	updateReq.Header.Set(TransactionTokenHeaderName, token)
	updateResp, err := app.Test(updateReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, updateResp.StatusCode)
}

func TestRepositoryScanScoutAgentRefAuthorization(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL
	existing := securityAuthzTestRepositoryScan("scan-existing", repoURL)
	analysisAgent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "analysis", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "gpt-4o-mini"},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
		},
	}
	restrictedScout := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "scout-restricted", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "gpt-5-restricted"},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
		},
	}
	allowedScout := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "scout-allowed", Namespace: "demo"},
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "gpt-4o-mini"},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
		},
	}
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, existing, analysisAgent, restrictedScout, allowedScout)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx": map[string]any{
			"namespace": "demo",
			"repo":      repoURL,
			"branch":    "main",
			"model":     "gpt-4o-mini",
		},
	})

	createDeniedBody := fmt.Sprintf(`{"name":"scan-denied","namespace":"demo","spec":{"repoURL":%q,"branch":"main","validationMode":"off","analysisAgentRef":{"name":"analysis"},"scoutAgentRef":{"name":"scout-restricted"}}}`, repoURL)
	createDeniedReq := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(createDeniedBody))
	createDeniedReq.Header.Set("Content-Type", "application/json")
	createDeniedReq.Header.Set(TransactionTokenHeaderName, token)
	createDeniedResp, err := app.Test(createDeniedReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, createDeniedResp.StatusCode)
	err = handlers.client.Get(context.Background(), client.ObjectKey{Namespace: "demo", Name: "scan-denied"}, &corev1alpha1.RepositoryScan{})
	require.True(t, apierrors.IsNotFound(err), "denied scout create must not persist scan")

	updateDeniedBody := fmt.Sprintf(`{"spec":{"repoURL":%q,"branch":"main","validationMode":"off","analysisAgentRef":{"name":"analysis"},"scoutAgentRef":{"name":"scout-restricted"}}}`, repoURL)
	updateDeniedReq := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-existing?namespace=demo", strings.NewReader(updateDeniedBody))
	updateDeniedReq.Header.Set("Content-Type", "application/json")
	updateDeniedReq.Header.Set(TransactionTokenHeaderName, token)
	updateDeniedResp, err := app.Test(updateDeniedReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, updateDeniedResp.StatusCode)
	var afterDeniedUpdate corev1alpha1.RepositoryScan
	require.NoError(t, handlers.client.Get(context.Background(), client.ObjectKey{Namespace: "demo", Name: "scan-existing"}, &afterDeniedUpdate))
	require.Nil(t, afterDeniedUpdate.Spec.ScoutAgentRef, "denied scout update must leave scan unchanged")

	createAllowedBody := fmt.Sprintf(`{"name":"scan-allowed","namespace":"demo","spec":{"repoURL":%q,"branch":"main","validationMode":"off","analysisAgentRef":{"name":"analysis"},"scoutAgentRef":{"name":"scout-allowed"}}}`, repoURL)
	createAllowedReq := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(createAllowedBody))
	createAllowedReq.Header.Set("Content-Type", "application/json")
	createAllowedReq.Header.Set(TransactionTokenHeaderName, token)
	createAllowedResp, err := app.Test(createAllowedReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createAllowedResp.StatusCode)

	existing.Spec.ValidationMode = "off"
	existing.Spec.ScoutAgentRef = &corev1alpha1.AgentReference{Name: "scout-restricted"}
	require.NoError(t, handlers.client.Update(context.Background(), existing))
	manualReq := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-existing/scans?namespace=demo", strings.NewReader(`{}`))
	manualReq.Header.Set("Content-Type", "application/json")
	manualReq.Header.Set(TransactionTokenHeaderName, token)
	manualResp, err := app.Test(manualReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, manualResp.StatusCode)
	runs, _, err := handlers.securityStore.ListScanRuns(context.Background(), "demo", "scan-existing", 10, "")
	require.NoError(t, err)
	require.Empty(t, runs, "denied manual scan must not create a scan run")
}

func TestCreateManualSecurityScan_ContextTokenAllowsRefOnlyWorkspaceWithBranchAndRef(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	repoURL := securityTestRepoURL
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          repoURL,
			Ref:              "refs/tags/v1.0.0",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent, cachedRuntime, apiReader := securityExternalRuntimePolicySkew(
		scheme, scan.Spec.AnalysisAgentRef.Name, corev1alpha1.WorkspaceIntentRead,
		[]string{"read_evidence", "search_findings"}, scan,
	)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, analysisAgent, cachedRuntime)
	handlers.apiReader = securityRuntimePolicySkewReader{Reader: handlers.client, policyReader: apiReader}
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx": map[string]any{
			"namespace": "demo",
			"repo":      repoURL,
			"branch":    "release",
			"ref":       "refs/tags/v1.0.0",
			"agent":     "demo/analysis",
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-1/scans?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var run store.ScanRun
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&run))
	task := &corev1alpha1.Task{}
	require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey(run.TaskName), task))
	require.NotNil(t, task.Spec.Workspace)
	require.Empty(t, task.Spec.Workspace.Branch)
	require.Equal(t, "refs/tags/v1.0.0", task.Spec.Workspace.Ref)
	require.NotNil(t, task.Spec.AgentRuntime)
	require.Equal(t, []string{"read_evidence", "search_findings"}, task.Spec.AgentRuntime.AllowedTools)
}

func TestRepositoryScanMutations_ContextTokenTransactionContextAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL
	createBody := fmt.Sprintf(`{
		"name":"scan-create",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)
	updateBody := fmt.Sprintf(`{
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		objs   []runtime.Object
	}{
		{
			name:   "create repository scan mismatched repo denied",
			method: http.MethodPost,
			path:   "/security/repositories",
			body:   createBody,
		},
		{
			name:   "update repository scan mismatched repo denied",
			method: http.MethodPut,
			path:   "/security/repositories/scan-1?namespace=demo",
			body:   updateBody,
			objs: []runtime.Object{
				&corev1alpha1.RepositoryScan{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "scan-1",
						Namespace: "demo",
					},
					Spec: corev1alpha1.RepositoryScanSpec{
						RepoURL:          repoURL,
						Branch:           "main",
						AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, tt.objs...)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite,
				"tctx": map[string]any{
					"namespace": "demo",
					"repo":      "https://github.com/sozercan/other",
					"branch":    "main",
					"agent":     "demo/analysis",
				},
			})
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			var got corev1alpha1.RepositoryScan
			err = handlers.client.Get(context.Background(), clientObjectKey("scan-create"), &got)
			require.Error(t, err)
		})
	}
}

func TestCreateRepositoryScanPolicyRefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	policy := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-policy", Namespace: "demo", Labels: map[string]string{security.PolicyConfigMapAllowedLabel: "true"}},
		Data:       map[string]string{"scan": "Focus on operator repositories.", "fp": "Ignore public docs examples."},
	}
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, policy)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeConfigMapsRead})
	body := fmt.Sprintf(`{
		"name":"scan-policy-test",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"},
			"customScanInstructionsRef":{"name":"scan-policy","key":"scan"},
			"falsePositivePolicyRef":{"name":"scan-policy","key":"fp"}
		}
	}`, securityTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var got corev1alpha1.RepositoryScan
	require.NoError(t, handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "scan-policy-test"}, &got))
	require.Equal(t, "scan-policy", got.Spec.CustomScanInstructionsRef.Name)
	require.Equal(t, "fp", got.Spec.FalsePositivePolicyRef.Key)
}

func TestCreateRepositoryScanPolicyRefRequiresConfigMapReadScope(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	policy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scan-policy", Namespace: "demo", Labels: map[string]string{security.PolicyConfigMapAllowedLabel: "true"}}, Data: map[string]string{"policy": "policy"}}
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, policy)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	body := fmt.Sprintf(`{
		"name":"scan-policy-test",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"},
			"customScanInstructionsRef":{"name":"scan-policy"}
		}
	}`, securityTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestCreateRepositoryScanPolicyRefMissingKeyFails(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	policy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scan-policy", Namespace: "demo", Labels: map[string]string{security.PolicyConfigMapAllowedLabel: "true"}}, Data: map[string]string{"other": "policy"}}
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, policy)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeConfigMapsRead})
	body := fmt.Sprintf(`{
		"name":"scan-policy-test",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"},
			"customScanInstructionsRef":{"name":"scan-policy","key":"missing"}
		}
	}`, securityTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestCreateRepositoryScanPolicyRefOversizedFails(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	policy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scan-policy", Namespace: "demo", Labels: map[string]string{security.PolicyConfigMapAllowedLabel: "true"}}, Data: map[string]string{"policy": strings.Repeat("a", security.MaxCustomPolicyBytes+1)}}
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, policy)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeConfigMapsRead})
	body := fmt.Sprintf(`{
		"name":"scan-policy-test",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"},
			"customScanInstructionsRef":{"name":"scan-policy"}
		}
	}`, securityTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestCreateRepositoryScanPolicyRefOtherNamespaceFails(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	policy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scan-policy", Namespace: "other", Labels: map[string]string{security.PolicyConfigMapAllowedLabel: "true"}}, Data: map[string]string{"policy": "policy"}}
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, policy)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeConfigMapsRead})
	body := fmt.Sprintf(`{
		"name":"scan-policy-test",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"analysisAgentRef":{"name":"analysis"},
			"customScanInstructionsRef":{"name":"scan-policy"}
		}
	}`, securityTestRepoURL)
	req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestRepositoryScanMutations_ContextTokenRefAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL
	createBody := fmt.Sprintf(`{
		"name":"scan-create",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"ref":"refs/tags/disallowed",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)
	updateBody := fmt.Sprintf(`{
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"ref":"refs/tags/disallowed",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "create repository scan mismatched ref denied",
			method: http.MethodPost,
			path:   "/security/repositories",
			body:   createBody,
		},
		{
			name:   "update repository scan mismatched ref denied",
			method: http.MethodPut,
			path:   "/security/repositories/scan-1?namespace=demo",
			body:   updateBody,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := securityAuthzTestRepositoryScan("scan-1", repoURL)
			existing.Spec.Ref = "refs/tags/allowed"
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, existing)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite,
				"tctx": map[string]any{
					"namespace": "demo",
					"repo":      repoURL,
					"branch":    "main",
					"ref":       "refs/tags/allowed",
					"agent":     "demo/analysis",
				},
			})

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			var created corev1alpha1.RepositoryScan
			err = handlers.client.Get(context.Background(), clientObjectKey("scan-create"), &created)
			require.Error(t, err)

			var updated corev1alpha1.RepositoryScan
			require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey("scan-1"), &updated))
			require.Equal(t, "refs/tags/allowed", updated.Spec.Ref)
		})
	}
}

func TestRepositoryScanMutations_ContextTokenBranchOnlyDeniesRef(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	repoURL := securityTestRepoURL
	createBody := fmt.Sprintf(`{
		"name":"scan-create",
		"namespace":"demo",
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"ref":"refs/tags/disallowed",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)
	updateBody := fmt.Sprintf(`{
		"spec":{
			"repoURL":%q,
			"branch":"main",
			"ref":"refs/tags/disallowed",
			"analysisAgentRef":{"name":"analysis"}
		}
	}`, securityTestRepoURL)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "create repository scan ref denied by branch-only token",
			method: http.MethodPost,
			path:   "/security/repositories",
			body:   createBody,
		},
		{
			name:   "update repository scan ref denied by branch-only token",
			method: http.MethodPut,
			path:   "/security/repositories/scan-1?namespace=demo",
			body:   updateBody,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := securityAuthzTestRepositoryScan("scan-1", repoURL)
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, existing)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite,
				"tctx": map[string]any{
					"namespace": "demo",
					"repo":      repoURL,
					"branch":    "main",
					"agent":     "demo/analysis",
				},
			})

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			var created corev1alpha1.RepositoryScan
			err = handlers.client.Get(context.Background(), clientObjectKey("scan-create"), &created)
			require.Error(t, err)

			var updated corev1alpha1.RepositoryScan
			require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey("scan-1"), &updated))
			require.Empty(t, updated.Spec.Ref)
		})
	}
}

func securityAuthzTestRepositoryScan(name, repoURL string) *corev1alpha1.RepositoryScan {
	return &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          repoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
}

func securityAuthzTestTctx(repoURL string) map[string]any {
	return map[string]any{
		"namespace": "demo",
		"repo":      repoURL,
		"branch":    "main",
		"agent":     "demo/analysis",
	}
}

func TestUpdateRepositoryScan_ContextTokenAuthorizesExistingScanBeforeRequestBody(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	existing := securityAuthzTestRepositoryScan("scan-1", "https://github.com/sozercan/other")
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, existing)

	bodyBytes, err := json.Marshal(UpdateRepositoryScanRequest{
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	})
	require.NoError(t, err)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})

	req := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-1?namespace=demo", strings.NewReader(string(bodyBytes)))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	var got corev1alpha1.RepositoryScan
	require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey("scan-1"), &got))
	require.Equal(t, "https://github.com/sozercan/other", got.Spec.RepoURL)
}

func TestUpdateRepositoryScanRejectsRepositoryChange(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	existing := securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeOff, existing)

	bodyBytes, err := json.Marshal(UpdateRepositoryScanRequest{
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          "https://github.com/sozercan/other",
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	})
	require.NoError(t, err)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	req := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-1?namespace=demo", strings.NewReader(string(bodyBytes)))
	req.Header.Set(TransactionTokenHeaderName, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	var got corev1alpha1.RepositoryScan
	require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey("scan-1"), &got))
	require.Equal(t, securityTestRepoURL, got.Spec.RepoURL)
}

func TestRepositoryScanMutationsRejectUnclonableRepositoryURL(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	send := func(t *testing.T, app *fiber.App, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(TransactionTokenHeaderName, token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		defer resp.Body.Close() //nolint:errcheck
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(data)
	}

	for _, tt := range []struct {
		name    string
		repoURL string
		want    string
	}{
		{name: "not a url", repoURL: "not a url", want: "spec.repoURL must be a GitHub repository URL"},
		{name: "other forge", repoURL: "https://gitlab.com/a/b", want: "spec.repoURL must be a GitHub repository URL"},
		{name: "owner only", repoURL: "https://github.com/owner", want: "spec.repoURL must include GitHub owner and repository"},
		{name: "embedded credentials", repoURL: "https://token@github.com/owner/repo", want: "spec.repoURL must not include credentials"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			existing := securityAuthzTestRepositoryScan("legacy-scan", tt.repoURL)
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeOff, existing)

			body, err := json.Marshal(CreateRepositoryScanRequest{
				Name: "new-scan", Namespace: "demo",
				Spec: corev1alpha1.RepositoryScanSpec{RepoURL: tt.repoURL, AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"}},
			})
			require.NoError(t, err)
			status, message := send(t, app, http.MethodPost, "/security/repositories", string(body))
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, message, tt.want)
			err = handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "new-scan"}, &corev1alpha1.RepositoryScan{})
			require.True(t, apierrors.IsNotFound(err), "an invalid repository must not create a RepositoryScan")

			body, err = json.Marshal(UpdateRepositoryScanRequest{
				Spec: corev1alpha1.RepositoryScanSpec{RepoURL: tt.repoURL, Branch: "dev", AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"}},
			})
			require.NoError(t, err)
			status, message = send(t, app, http.MethodPut, "/security/repositories/legacy-scan?namespace=demo", string(body))
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, message, tt.want)
			status, message = send(t, app, http.MethodPost, "/security/repositories/legacy-scan/scans?namespace=demo", "")
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, message, tt.want)
			tasks := &corev1alpha1.TaskList{}
			require.NoError(t, handlers.client.List(ctx, tasks))
			require.Empty(t, tasks.Items)
		})
	}
}

func TestRepositoryScanMutationsRejectInvalidValues(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	for _, tt := range []struct {
		name string
		spec string
		want string
	}{
		{name: "negative history days", spec: `"historyDays":-1`, want: "spec.historyDays must not be negative"},
		{name: "negative max findings", spec: `"maxFindingsPerRun":-5`, want: "spec.maxFindingsPerRun must not be negative"},
		{name: "negative validation findings", spec: `"validationMaxFindingsPerRun":-1`, want: "spec.validationMaxFindingsPerRun must not be negative"},
		{name: "minute out of range", spec: `"schedule":"61 * * * *"`, want: "spec.schedule is invalid"},
		{name: "minute far out of range", spec: `"schedule":"99 * * * *"`, want: "spec.schedule is invalid"},
		{name: "not a cron expression", spec: `"schedule":"every day"`, want: "spec.schedule is invalid"},
		{name: "zero every interval", spec: `"schedule":"@every 0s"`, want: "@every interval must be at least 1 minute"},
		{name: "negative every interval", spec: `"schedule":"@every -5m"`, want: "@every interval must be at least 1 minute"},
		{name: "one second every interval", spec: `"schedule":"@every 1s"`, want: "@every interval must be at least 1 minute"},
		{name: "sub-minute every interval", spec: `"schedule":"@every 30s"`, want: "@every interval must be at least 1 minute"},
		{name: "malformed every interval", spec: `"schedule":"@every soon"`, want: "spec.schedule is invalid"},
		{name: "patchVerification missing digest", spec: `"patchVerification":{"image":"ghcr.io/orka-agents/val:latest","command":"go test ./..."}`, want: "spec.patchVerification.image must be a digest-pinned OCI image reference with sha256"},
		{name: "patchVerification empty command", spec: `"patchVerification":{"image":"ghcr.io/orka-agents/val@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","command":"   "}`, want: "spec.patchVerification.command is required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			existing := securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL)
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeOff, existing)
			spec := fmt.Sprintf(`{"repoURL":%q,"analysisAgentRef":{"name":"analysis"},%s}`, securityTestRepoURL, tt.spec)
			for _, req := range []struct{ method, path, body string }{
				{http.MethodPost, "/security/repositories", `{"name":"new-scan","namespace":"demo","spec":` + spec + `}`},
				{http.MethodPut, "/security/repositories/scan-1?namespace=demo", `{"spec":` + spec + `}`},
			} {
				httpReq := httptest.NewRequest(req.method, req.path, strings.NewReader(req.body))
				httpReq.Header.Set(TransactionTokenHeaderName, token)
				httpReq.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(httpReq)
				require.NoError(t, err)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode, req.method)
				require.Contains(t, readRespBody(t, resp), tt.want)
			}
			err := handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "new-scan"}, &corev1alpha1.RepositoryScan{})
			require.True(t, apierrors.IsNotFound(err), "an invalid spec must not create a RepositoryScan")
			var got corev1alpha1.RepositoryScan
			require.NoError(t, handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "scan-1"}, &got))
			require.Equal(t, existing.Spec, got.Spec)
		})
	}
}

func TestCreateRepositoryScanAcceptsStandardSchedules(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	app, _ := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeOff)
	for i, schedule := range []string{"*/15 * * * *", "0 3 * * 1-5", "@daily", "@every 1m", "@every 5m", "@every 1h30m"} {
		body := fmt.Sprintf(`{"name":"scan-%d","namespace":"demo","spec":{"repoURL":%q,"analysisAgentRef":{"name":"analysis"},"schedule":%q}}`, i, securityTestRepoURL, schedule)
		req := httptest.NewRequest(http.MethodPost, "/security/repositories", strings.NewReader(body))
		req.Header.Set(TransactionTokenHeaderName, token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode, schedule)
	}
}

func TestRepositoryScanMutationsRequireAgentRuntime(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	agent := func(name string, cli *corev1alpha1.AgentCLIRuntime) *corev1alpha1.Agent {
		return &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "demo"}, Spec: corev1alpha1.AgentSpec{Runtime: cli}}
	}
	agents := []runtime.Object{
		agent("assistant", nil),
		agent("empty-runtime", &corev1alpha1.AgentCLIRuntime{}),
		agent("claude", &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude}),
		agent("external", &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "byo"}}),
		&corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "external-other", Namespace: "agents-team"}, Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "byo"}}}},
	}
	for _, tt := range []struct {
		name string
		refs string
		want string
	}{
		{name: "native analysis agent", refs: `"analysisAgentRef":{"name":"assistant"}`, want: `spec.analysisAgentRef agent "assistant" has no runtime configured`},
		{name: "analysis agent with empty runtime", refs: `"analysisAgentRef":{"name":"empty-runtime"}`, want: `spec.analysisAgentRef agent "empty-runtime" has no runtime configured`},
		{name: "native patch agent", refs: `"analysisAgentRef":{"name":"claude"},"patchAgentRef":{"name":"assistant"}`, want: `spec.patchAgentRef agent "assistant" has no runtime configured`},
		{name: "built-in runtime agent", refs: `"analysisAgentRef":{"name":"claude"}`},
		{name: "external runtime agent", refs: `"analysisAgentRef":{"name":"external"},"patchAgentRef":{"name":"claude"}`},
		{name: "missing agent", refs: `"analysisAgentRef":{"name":"not-created-yet"},"patchAgentRef":{"name":"also-missing"}`},
		{name: "agent in another namespace", refs: `"analysisAgentRef":{"name":"assistant","namespace":"other"}`},
		{name: "sandbox workspace rejects external validation agent", refs: `"analysisAgentRef":{"name":"claude"},"validationAgentRef":{"name":"external"},"pocExecution":{"image":"ghcr.io/orka-agents/val@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","sandboxWorkspaceClassRef":{"name":"gvisor-sandbox"}}`, want: `spec.pocExecution.sandboxWorkspaceClassRef cannot be used with external runtimeRef on spec.validationAgentRef agent "external"`},
		{name: "sandbox workspace rejects external fallback analysis agent", refs: `"analysisAgentRef":{"name":"external"},"pocExecution":{"image":"ghcr.io/orka-agents/val@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","sandboxWorkspaceClassRef":{"name":"gvisor-sandbox"}}`, want: `spec.pocExecution.sandboxWorkspaceClassRef cannot be used with external runtimeRef on spec.analysisAgentRef agent "external"`},
		{name: "sandbox workspace rejects cross-namespace external validation agent", refs: `"analysisAgentRef":{"name":"claude"},"validationAgentRef":{"name":"external-other","namespace":"agents-team"},"pocExecution":{"image":"ghcr.io/orka-agents/val@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","sandboxWorkspaceClassRef":{"name":"gvisor-sandbox"}}`, want: `spec.pocExecution.sandboxWorkspaceClassRef cannot be used with external runtimeRef on spec.validationAgentRef agent "external-other"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			existing := securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL)
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeOff, append([]runtime.Object{existing}, agents...)...)
			spec := fmt.Sprintf(`{"repoURL":%q,%s}`, securityTestRepoURL, tt.refs)
			for _, req := range []struct {
				method, path, body string
				success            int
			}{
				{http.MethodPost, "/security/repositories", `{"name":"new-scan","namespace":"demo","spec":` + spec + `}`, http.StatusCreated},
				{http.MethodPut, "/security/repositories/scan-1?namespace=demo", `{"spec":` + spec + `}`, http.StatusOK},
			} {
				httpReq := httptest.NewRequest(req.method, req.path, strings.NewReader(req.body))
				httpReq.Header.Set(TransactionTokenHeaderName, token)
				httpReq.Header.Set("Content-Type", "application/json")
				resp, err := app.Test(httpReq)
				require.NoError(t, err)
				message := readRespBody(t, resp)
				if tt.want == "" {
					require.Equal(t, req.success, resp.StatusCode, message)
					continue
				}
				require.Equal(t, http.StatusBadRequest, resp.StatusCode, req.method)
				require.Contains(t, message, tt.want)
			}
			if tt.want == "" {
				return
			}
			err := handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "new-scan"}, &corev1alpha1.RepositoryScan{})
			require.True(t, apierrors.IsNotFound(err), "a scan with a runtime-less agent must not be created")
			var got corev1alpha1.RepositoryScan
			require.NoError(t, handlers.client.Get(ctx, client.ObjectKey{Namespace: "demo", Name: "scan-1"}, &got))
			require.Equal(t, existing.Spec, got.Spec)
		})
	}
}

func TestListRepositoryScans_ContextTokenFiltersMismatchedScansInEnforceMode(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app := setupSecurityHandlersWithAuthz(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-match", securityTestRepoURL),
		securityAuthzTestRepositoryScan("scan-mismatch", "https://github.com/sozercan/other"),
	)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})

	req := httptest.NewRequest(http.MethodGet, "/security/repositories?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var got struct {
		Items    []corev1alpha1.RepositoryScan `json:"items"`
		Metadata ListMeta                      `json:"metadata"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Len(t, got.Items, 1)
	require.Equal(t, "scan-match", got.Items[0].Name)
	require.Equal(t, securityTestRepoURL, got.Items[0].Spec.RepoURL)
}

func TestRepositoryScanReadDelete_ContextTokenObjectAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")

	tests := []struct {
		name   string
		method string
		scope  string
	}{
		{
			name:   "get repository scan mismatched repo denied",
			method: http.MethodGet,
			scope:  ContextTokenScopeSecurityRead,
		},
		{
			name:   "delete repository scan mismatched repo denied",
			method: http.MethodDelete,
			scope:  ContextTokenScopeSecurityWrite,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupSecurityHandlersWithAuthzFixture(
				t,
				ctxTokenConfig,
				ContextTokenAuthorizationModeEnforce,
				securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
			)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": tt.scope,
				"tctx":  securityAuthzTestTctx("https://github.com/sozercan/other"),
			})

			req := httptest.NewRequest(tt.method, "/security/repositories/scan-1?namespace=demo", nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			var got corev1alpha1.RepositoryScan
			require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey("scan-1"), &got))
		})
	}
}

func TestThreatModelRedactsEditedContent(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, _ := setupSecurityHandlersWithAuthzFixture(
		t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	credential := "ghp_" + strings.Repeat("a", 36)
	body, err := json.Marshal(UpdateThreatModelRequest{
		Content: "Notes for `config/auth.go:12`.\n\n\t" + credential[:2] + "\u200b" + credential[2:] + "\n\nRotate keys.",
	})
	require.NoError(t, err)
	const want = "Notes for `config/auth.go:12`.\n\n\t[REDACTED]\n\nRotate keys."
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead + " " + ContextTokenScopeSecurityWrite,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		req := httptest.NewRequest(method, "/security/repositories/scan-1/threat-model?namespace=demo", strings.NewReader(string(body)))
		req.Header.Set(TransactionTokenHeaderName, token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var model store.ThreatModel
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&model))
		require.NoError(t, resp.Body.Close())
		if model.Content != want {
			t.Fatalf("%s returned unsanitized threat-model content", method)
		}
		require.Equal(t, "edited", model.Source)
		require.Equal(t, int64(1), model.Version)
	}
}

func TestThreatModelRejectsBlankSanitizedEdit(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := context.Background()
	const content = "Existing threat-model notes."
	require.NoError(t, handlers.securityStore.SaveThreatModel(ctx, &store.ThreatModel{
		Namespace: "demo", RepositoryScan: "scan-1", Content: content, Source: "edited",
	}))
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})
	for name, input := range map[string]string{
		"empty":         "",
		"whitespace":    " \n\t",
		"format runes":  "\u200b\u202e",
		"control runes": "\x00\x1b",
		"mixed":         " \n\t\u200b\x00",
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(UpdateThreatModelRequest{Content: input})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-1/threat-model?namespace=demo", strings.NewReader(string(body)))
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			model, err := handlers.securityStore.GetLatestThreatModel(ctx, "demo", "scan-1")
			require.NoError(t, err)
			require.Equal(t, content, model.Content)
			require.Equal(t, int64(1), model.Version)
		})
	}
}

func TestThreatModelExpectedVersionRejectsLostUpdate(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := context.Background()
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})
	put := func(t *testing.T, request UpdateThreatModelRequest) (int, string) {
		t.Helper()
		body, err := json.Marshal(request)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/security/repositories/scan-1/threat-model?namespace=demo", strings.NewReader(string(body)))
		req.Header.Set(TransactionTokenHeaderName, token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		require.NoError(t, err)
		defer resp.Body.Close() //nolint:errcheck
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(data)
	}
	requireStored := func(t *testing.T, content string, version int64) {
		t.Helper()
		model, err := handlers.securityStore.GetLatestThreatModel(ctx, "demo", "scan-1")
		require.NoError(t, err)
		require.Equal(t, content, model.Content)
		require.Equal(t, version, model.Version)
	}

	version := func(v int64) *int64 { return &v }

	status, _ := put(t, UpdateThreatModelRequest{Content: "Generated model.", ExpectedVersion: version(0)})
	require.Equal(t, http.StatusOK, status)
	requireStored(t, "Generated model.", 1)
	status, message := put(t, UpdateThreatModelRequest{Content: "Second creator.", ExpectedVersion: version(0)})
	require.Equal(t, http.StatusConflict, status)
	require.Contains(t, message, "threat model changed since it was loaded")
	requireStored(t, "Generated model.", 1)

	status, _ = put(t, UpdateThreatModelRequest{Content: "First editor.", ExpectedVersion: version(1)})
	require.Equal(t, http.StatusOK, status)
	requireStored(t, "First editor.", 2)
	status, message = put(t, UpdateThreatModelRequest{Content: "Second editor.", ExpectedVersion: version(1)})
	require.Equal(t, http.StatusConflict, status)
	require.Contains(t, message, "threat model changed since it was loaded")
	requireStored(t, "First editor.", 2)

	status, _ = put(t, UpdateThreatModelRequest{Content: "Negative version.", ExpectedVersion: version(-1)})
	require.Equal(t, http.StatusBadRequest, status)
	requireStored(t, "First editor.", 2)

	status, _ = put(t, UpdateThreatModelRequest{Content: "Legacy client."})
	require.Equal(t, http.StatusOK, status)
	requireStored(t, "Legacy client.", 3)
}

func TestThreatModel_ContextTokenRepositoryScanAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")

	tests := []struct {
		name   string
		method string
		scope  string
		body   string
	}{
		{
			name:   "get threat model mismatched repo denied",
			method: http.MethodGet,
			scope:  ContextTokenScopeSecurityRead,
		},
		{
			name:   "update threat model mismatched repo denied",
			method: http.MethodPut,
			scope:  ContextTokenScopeSecurityWrite,
			body:   `{"content":"updated","source":"edited"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupSecurityHandlersWithAuthzFixture(
				t,
				ctxTokenConfig,
				ContextTokenAuthorizationModeEnforce,
				securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
			)
			ctx := context.Background()
			require.NoError(t, handlers.securityStore.SaveThreatModel(ctx, &store.ThreatModel{
				Namespace:      "demo",
				RepositoryScan: "scan-1",
				Content:        "model",
				Source:         "generated",
			}))
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": tt.scope,
				"tctx":  securityAuthzTestTctx("https://github.com/sozercan/other"),
			})

			var body *strings.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tt.method, "/security/repositories/scan-1/threat-model?namespace=demo", body)
			req.Header.Set(TransactionTokenHeaderName, token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			model, err := handlers.securityStore.GetLatestThreatModel(ctx, "demo", "scan-1")
			require.NoError(t, err)
			require.Equal(t, "model", model.Content)
		})
	}
}

func TestSecurityScanRunAndFindingLists_ContextTokenRepositoryScanAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")

	tests := []struct {
		name string
		path string
		seed func(t *testing.T, handlers *Handlers)
	}{
		{
			name: "list scan runs mismatched repo denied",
			path: "/security/repositories/scan-1/scans?namespace=demo",
			seed: func(t *testing.T, handlers *Handlers) {
				t.Helper()
				require.NoError(t, handlers.securityStore.CreateScanRun(context.Background(), &store.ScanRun{
					ID:             "run-1",
					Namespace:      "demo",
					RepositoryScan: "scan-1",
					Mode:           "manual",
					Phase:          "completed",
				}))
			},
		},
		{
			name: "list findings mismatched repo denied",
			path: "/security/repositories/scan-1/findings?namespace=demo",
			seed: func(t *testing.T, handlers *Handlers) {
				t.Helper()
				require.NoError(t, handlers.securityStore.UpsertFinding(context.Background(), &store.Finding{
					ID:             "finding-1",
					Namespace:      "demo",
					RepositoryScan: "scan-1",
					Fingerprint:    "fp-1",
					Title:          "Command injection",
					Summary:        "Unsanitized user input reaches shell execution.",
					Severity:       "critical",
					Confidence:     "high",
					State:          "open",
				}))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupSecurityHandlersWithAuthzFixture(
				t,
				ctxTokenConfig,
				ContextTokenAuthorizationModeEnforce,
				securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
			)
			tt.seed(t, handlers)
			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityRead,
				"tctx":  securityAuthzTestTctx("https://github.com/sozercan/other"),
			})

			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
		})
	}
}

func TestListSecurityFindingsReturnsEmptyItemsArray(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, _ := setupSecurityHandlersWithAuthzFixture(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})

	req := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.JSONEq(t, "[]", string(body["items"]))
}

type scanRunCountingStore struct {
	store.SecurityStore
	calls map[string]int
}

func (s *scanRunCountingStore) GetScanRun(ctx context.Context, namespace, id string) (*store.ScanRun, error) {
	s.calls[id]++
	return s.SecurityStore.GetScanRun(ctx, namespace, id)
}

func TestListSecurityFindingsLoadsEachScanRunOnce(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t,
		testContextTokenConfig(t, provider, ""),
		ContextTokenAuthorizationModeOff,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := t.Context()
	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID: "run-shared", Namespace: "demo", RepositoryScan: "scan-1", TaskName: "scan-1-review", Phase: "succeeded",
		StartedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}))
	runs := []string{"run-shared", "run-shared", "run-shared", "run-missing", "run-missing", ""}
	for i, run := range runs {
		require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
			ID: fmt.Sprintf("fnd_%d", i), Namespace: "demo", RepositoryScan: "scan-1", ScanRunID: run,
			Fingerprint: fmt.Sprintf("fp_%d", i), Title: fmt.Sprintf("Finding %d", i), Category: "auth",
			Severity: "low", Confidence: "high", State: "open", FilePath: "internal/api/auth.go", Line: i + 1,
		}))
	}
	counting := &scanRunCountingStore{SecurityStore: handlers.securityStore, calls: map[string]int{}}
	handlers.securityStore = counting

	req := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityRead}))
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body struct {
		Items []store.Finding `json:"items"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Len(t, body.Items, len(runs))
	for _, finding := range body.Items {
		if finding.ScanRunID == "run-shared" {
			require.Equal(t, "scan-1-review", finding.ScanTaskName)
		} else {
			require.Empty(t, finding.ScanTaskName)
		}
	}
	require.Equal(t, map[string]int{"run-shared": 1, "run-missing": 1}, counting.calls)
}

func TestListSecurityFindingsSARIFAndFailOnAcrossPages(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeOff,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := context.Background()
	const totalFindings = 205
	for i := range totalFindings {
		severity := "low"
		if i == 0 {
			severity = "high"
		}
		err := handlers.securityStore.UpsertFinding(ctx, &store.Finding{
			ID:             fmt.Sprintf("fnd_%03d", i),
			Namespace:      "demo",
			RepositoryScan: "scan-1",
			Fingerprint:    fmt.Sprintf("fp_%03d", i),
			Title:          fmt.Sprintf("Finding %03d", i),
			Category:       "auth",
			Severity:       severity,
			Confidence:     "high",
			State:          "open",
			FilePath:       "internal/api/auth.go",
			Line:           i + 1,
		})
		require.NoError(t, err)
	}

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
	})

	req := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?namespace=demo&failOn=invalid", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	req = httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?namespace=demo&limit=10&failOn=high", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var gateResp struct {
		Items    []store.Finding     `json:"items"`
		Metadata map[string]string   `json:"metadata"`
		Gate     security.GateResult `json:"gate"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&gateResp))
	require.Len(t, gateResp.Items, 10)
	for _, item := range gateResp.Items {
		require.NotEqual(t, "fnd_000", item.ID, "high finding must be on a later page beyond the first page")
	}
	require.NotEmpty(t, gateResp.Metadata["continue"])
	require.False(t, gateResp.Gate.Passed, "gate must evaluate all pages, not just the first page")
	require.Equal(t, 1, gateResp.Gate.MatchedCount)
	require.Equal(t, totalFindings, gateResp.Gate.TotalOpen)

	for _, query := range []string{
		"namespace=demo&limit=10&format=sarif",
		"namespace=demo&limit=10&format=sarif&cursor=" + url.QueryEscape(gateResp.Metadata["continue"]),
	} {
		sarifReq := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?"+query, nil)
		sarifReq.Header.Set(TransactionTokenHeaderName, token)
		sarifResp, sarifErr := app.Test(sarifReq)
		require.NoError(t, sarifErr)
		require.Equal(t, http.StatusOK, sarifResp.StatusCode)
		var sarif security.SARIFLog
		require.NoError(t, json.NewDecoder(sarifResp.Body).Decode(&sarif))
		require.Len(t, sarif.Runs, 1)
		require.Len(t, sarif.Runs[0].Results, totalFindings, "SARIF export must include all matching findings across pages for %s", query)
	}

	conflictReq := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?namespace=demo&format=sarif&failOn=high", nil)
	conflictReq.Header.Set(TransactionTokenHeaderName, token)
	conflictResp, conflictErr := app.Test(conflictReq)
	require.NoError(t, conflictErr)
	require.Equal(t, http.StatusBadRequest, conflictResp.StatusCode)
}

func TestListSecurityFindingsGateRunTargetCommitAndCapHistory(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL)
	scan.UID = "scan-1-uid"
	scan.Generation = 2
	scan.Spec.Branch = "main"
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeOff,
		scan,
	)
	ctx := context.Background()
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
	})

	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:                       "run-capped-baseline",
		Namespace:                "demo",
		RepositoryScan:           "scan-1",
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		Phase:                    "succeeded",
		HeadCommit:               strings.Repeat("a", 40),
		SliceCount:               4,
		ReviewedSliceCount:       4,
		SkippedSliceCount:        0,
		StartedAt:                baseTime,
	}))
	require.NoError(t, handlers.securityStore.CreateDroppedFinding(ctx, &store.DroppedFinding{
		ID:             "drop-cap-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		ScanRunID:      "run-capped-baseline",
		TaskName:       "scan-1-review-1",
		Layer:          "cap",
		Reason:         "max_findings_per_run",
	}))
	for i := 1; i <= 52; i++ {
		require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
			ID:                       fmt.Sprintf("run-inc-%03d", i),
			Namespace:                "demo",
			RepositoryScan:           "scan-1",
			RepositoryScanUID:        string(scan.UID),
			RepositoryScanGeneration: scan.Generation,
			Phase:                    "succeeded",
			HeadCommit:               strings.Repeat("b", 40),
			SliceCount:               4,
			ReviewedSliceCount:       1,
			SkippedSliceCount:        3,
			StartedAt:                baseTime.Add(time.Duration(i) * time.Minute),
		}))
	}
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "fnd-other-branch",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		TargetKey:      security.FindingV2TargetKey(scan.Spec.RepoURL, "release", scan.Spec.SubPath),
		Fingerprint:    "fp-other-branch",
		Title:          "Release-only finding",
		Category:       "auth",
		Severity:       "critical",
		Confidence:     "high",
		State:          "open",
		FilePath:       "internal/api/auth.go",
		Line:           10,
	}))

	fetchGate := func(query string) security.GateResult {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/security/repositories/scan-1/findings?"+query, nil)
		req.Header.Set(TransactionTokenHeaderName, token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var payload struct {
			Gate security.GateResult `json:"gate"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
		return payload.Gate
	}

	gate := fetchGate("namespace=demo&failOn=high")
	require.False(t, gate.Passed)
	require.Equal(t, security.GateStateIncomplete, gate.State, "cap diagnostic beyond first 50 runs must keep gate incomplete")
	require.Equal(t, 0, gate.MatchedCount, "other-branch finding must be filtered out for target main")

	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:                       "run-incremental-all-slices",
		Namespace:                "demo",
		RepositoryScan:           "scan-1",
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		Mode:                     "incremental",
		Phase:                    "succeeded",
		BaseCommit:               strings.Repeat("b", 40),
		HeadCommit:               strings.Repeat("e", 40),
		SliceCount:               4,
		ReviewedSliceCount:       4,
		SkippedSliceCount:        0,
		StartedAt:                baseTime.Add(90 * time.Minute),
	}))
	gate = fetchGate("namespace=demo&failOn=high&commit=" + strings.Repeat("e", 40))
	require.False(t, gate.Passed)
	require.Equal(t, security.GateStateIncomplete, gate.State, "incremental run reviewing all slices must not clear older cap diagnostics")

	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:                       "run-full-rescan",
		Namespace:                "demo",
		RepositoryScan:           "scan-1",
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		Mode:                     "initial",
		Phase:                    "succeeded",
		HeadCommit:               strings.Repeat("c", 40),
		SliceCount:               4,
		ReviewedSliceCount:       4,
		SkippedSliceCount:        0,
		StartedAt:                baseTime.Add(2 * time.Hour),
	}))

	gate = fetchGate("namespace=demo&failOn=high&commit=" + strings.Repeat("d", 40))
	require.False(t, gate.Passed)
	require.Equal(t, security.GateStateNotEvaluated, gate.State, "mismatched requested commit must return not_evaluated")

	gate = fetchGate("namespace=demo&failOn=high&commit=" + strings.Repeat("c", 40))
	require.True(t, gate.Passed)
	require.Equal(t, security.GateStateClean, gate.State, "uncapped full rescan must clear inherited cap incompleteness")
	require.Equal(t, 0, gate.MatchedCount)

	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:                       "run-failed-with-cap",
		Namespace:                "demo",
		RepositoryScan:           "scan-1",
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		Mode:                     "incremental",
		Phase:                    "failed",
		BaseCommit:               strings.Repeat("c", 40),
		HeadCommit:               strings.Repeat("f", 40),
		SliceCount:               4,
		ReviewedSliceCount:       2,
		SkippedSliceCount:        0,
		StartedAt:                baseTime.Add(3 * time.Hour),
	}))
	require.NoError(t, handlers.securityStore.CreateDroppedFinding(ctx, &store.DroppedFinding{
		ID:             "drop-cap-failed-run",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		ScanRunID:      "run-failed-with-cap",
		TaskName:       "scan-1-review-failed",
		Layer:          "cap",
		Reason:         "max_findings_per_run",
	}))
	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:                       "run-incremental-after-failed-cap",
		Namespace:                "demo",
		RepositoryScan:           "scan-1",
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		Mode:                     "incremental",
		Phase:                    "succeeded",
		BaseCommit:               strings.Repeat("c", 40),
		HeadCommit:               strings.Repeat("f", 40),
		SliceCount:               4,
		ReviewedSliceCount:       2,
		SkippedSliceCount:        2,
		StartedAt:                baseTime.Add(4 * time.Hour),
	}))
	gate = fetchGate("namespace=demo&failOn=high&commit=" + strings.Repeat("f", 40))
	require.False(t, gate.Passed)
	require.Equal(t, security.GateStateIncomplete, gate.State, "cap diagnostic on a failed run must keep subsequent incremental recovery incomplete")
}

func TestGetSecurityFindingFormatRuleContract(t *testing.T) {
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeOff,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := context.Background()
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
	})

	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "fnd_rule_sink",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		Fingerprint:    "fp_rule_sink",
		Title:          "Archive traversal",
		Category:       "path-traversal",
		Severity:       "high",
		Confidence:     "high",
		State:          "open",
		RootCause:      "Unsanitized archive entry path joined directly",
		FilePath:       "internal/archive/extract.go",
		Line:           42,
		Evidence: []store.FindingEvidenceRef{
			{Kind: "file", Path: "internal/archive/extract.go", StartLine: 40, EndLine: 45, Role: "sink", Symbol: "filepath.Join"},
		},
	}))
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "fnd_rule_nosink",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		Fingerprint:    "fp_rule_nosink",
		Title:          "Missing tenant guard",
		Category:       "authz",
		Severity:       "medium",
		Confidence:     "high",
		State:          "open",
		RootCause:      "Handler skips tenant check",
		FilePath:       "internal/api/handler.go",
		Line:           10,
	}))
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "fnd_rule_secret",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		Fingerprint:    "fp_rule_secret",
		Title:          "Leaked secret",
		Category:       "ghp_1234567890abcdefghijklmnopqrstuvwxyz",
		Severity:       "high",
		Confidence:     "high",
		State:          "open",
		FilePath:       "internal/api/auth.go",
		Line:           20,
	}))

	req := httptest.NewRequest(http.MethodGet, "/security/findings/fnd_rule_sink?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var defaultFinding store.Finding
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&defaultFinding))
	require.Equal(t, "fnd_rule_sink", defaultFinding.ID)
	require.Equal(t, "Archive traversal", defaultFinding.Title)

	req = httptest.NewRequest(http.MethodGet, "/security/findings/fnd_rule_sink?namespace=demo&format=rule", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var sinkRule security.DistilledRule
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&sinkRule))
	require.Equal(t, "filepath.Join", sinkRule.SinkSymbol)
	require.NotEmpty(t, sinkRule.SemgrepYAML)
	require.NotEmpty(t, sinkRule.ScanPolicyHint)

	req = httptest.NewRequest(http.MethodGet, "/security/findings/fnd_rule_nosink?namespace=demo&format=rule", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var noSinkRule security.DistilledRule
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&noSinkRule))
	require.Empty(t, noSinkRule.SemgrepYAML)
	require.NotEmpty(t, noSinkRule.ScanPolicyHint)

	req = httptest.NewRequest(http.MethodGet, "/security/findings/fnd_rule_secret?namespace=demo&format=rule", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestGetSecurityFinding_ContextTokenAuthorizesFindingRepositoryScan(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	app, handlers := setupSecurityHandlersWithAuthzFixture(
		t,
		ctxTokenConfig,
		ContextTokenAuthorizationModeEnforce,
		securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL),
	)
	ctx := context.Background()
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "finding-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		Fingerprint:    "fp-1",
		Title:          "Command injection",
		Summary:        "Unsanitized user input reaches shell execution.",
		Severity:       "critical",
		Confidence:     "high",
		State:          "open",
	}))
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
		"tctx":  securityAuthzTestTctx("https://github.com/sozercan/other"),
	})

	req := httptest.NewRequest(http.MethodGet, "/security/findings/finding-1?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestListSecurityPatchProposals_ContextTokenUsesPatchAgentAuthorization(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := securityAuthzTestRepositoryScan("scan-1", securityTestRepoURL)
	scan.Spec.PatchAgentRef = &corev1alpha1.AgentReference{Name: "patch"}
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan)

	ctx := context.Background()
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "finding-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		Fingerprint:    "fp-1",
		Title:          "Command injection",
		Summary:        "Unsanitized user input reaches shell execution.",
		Severity:       "critical",
		Confidence:     "high",
		State:          "open",
	}))
	require.NoError(t, handlers.securityStore.CreatePatchProposal(ctx, &store.PatchProposal{
		ID:             "proposal-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		FindingID:      "finding-1",
		Status:         "ready",
	}))
	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityRead,
		"tctx":  securityAuthzTestTctx(securityTestRepoURL),
	})

	req := httptest.NewRequest(http.MethodGet, "/security/findings/finding-1/patches?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestSecurityFindingMutations_ContextTokenTransactionContextAuthorizationDenials(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}

	tests := []struct {
		name    string
		path    string
		initial string
	}{
		{
			name:    "dismiss finding mismatched repo denied",
			path:    "/security/findings/finding-1/dismiss?namespace=demo",
			initial: "open",
		},
		{
			name:    "reopen finding mismatched repo denied",
			path:    "/security/findings/finding-1/reopen?namespace=demo",
			initial: "dismissed",
		},
		{
			name:    "validate finding mismatched repo denied",
			path:    "/security/findings/finding-1/validate?namespace=demo",
			initial: "open",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan.DeepCopyObject())
			ctx := context.Background()
			require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
				ID:             "finding-1",
				Namespace:      "demo",
				RepositoryScan: "scan-1",
				ScanRunID:      "scan-run-1",
				Fingerprint:    "fp-1",
				Title:          "Command injection",
				Summary:        "Unsanitized user input reaches shell execution.",
				Severity:       "critical",
				Confidence:     "high",
				State:          tt.initial,
			}))

			token := issueTestContextToken(t, provider, nil, map[string]any{
				"scope": ContextTokenScopeSecurityWrite,
				"tctx": map[string]any{
					"namespace": "demo",
					"repo":      "https://github.com/sozercan/other",
					"branch":    "main",
					"agent":     "demo/analysis",
				},
			})
			req := httptest.NewRequest(http.MethodPost, tt.path, nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			finding, err := handlers.securityStore.GetFinding(ctx, "demo", "finding-1")
			require.NoError(t, err)
			require.Equal(t, tt.initial, finding.State)
			var tasks corev1alpha1.TaskList
			require.NoError(t, handlers.client.List(ctx, &tasks, client.InNamespace("demo")))
			require.Empty(t, tasks.Items)
		})
	}
}

func TestSecurityFindingMutationsResolveCanonicalAlias(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, canonicalState, aliasState string) (*fiber.App, *Handlers) {
		t.Helper()

		scheme := runtime.NewScheme()
		require.NoError(t, corev1alpha1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))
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
				PatchAgentRef:                &corev1alpha1.AgentReference{Name: "patch"},
			},
		}
		analysisAgent := securityRuntimeTestAgent(scan.Spec.AnalysisAgentRef.Name)
		patchAgent := securityRuntimeTestAgent(scan.Spec.PatchAgentRef.Name)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, analysisAgent, patchAgent).Build()
		db, err := sqlite.NewDB(":memory:")
		require.NoError(t, err)
		securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
		handlers := NewHandlers(HandlersConfig{Client: fakeClient, SecurityStore: securityStore})

		ctx := context.Background()
		require.NoError(t, securityStore.UpsertFinding(ctx, &store.Finding{
			ID:             "finding-1",
			Namespace:      "demo",
			RepositoryScan: "scan-1",
			ScanRunID:      "scan-run-1",
			Fingerprint:    "fp-1",
			Title:          "Command injection",
			Summary:        "Unsanitized user input reaches shell execution.",
			Severity:       "critical",
			Confidence:     "high",
			State:          canonicalState,
		}))
		require.NoError(t, securityStore.UpsertFinding(ctx, &store.Finding{
			ID:               "finding-alias",
			Namespace:        "demo",
			RepositoryScan:   "scan-1",
			ScanRunID:        "scan-run-2",
			Fingerprint:      "fp-alias",
			Title:            "Command injection alias",
			Summary:          "A duplicate observation of the command injection finding.",
			Severity:         "critical",
			Confidence:       "high",
			State:            aliasState,
			DuplicateOf:      "finding-1",
			ValidationStatus: "failed",
		}))

		app := fiber.New()
		app.Post("/security/findings/:id/dismiss", handlers.DismissSecurityFinding)
		app.Post("/security/findings/:id/reopen", handlers.ReopenSecurityFinding)
		app.Post("/security/findings/:id/validate", handlers.ValidateSecurityFinding)
		app.Post("/security/findings/:id/patch", handlers.GenerateSecurityPatch)
		return app, handlers
	}

	t.Run("dismiss", func(t *testing.T) {
		app, handlers := setup(t, "open", "open")
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/dismiss?namespace=demo", nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		canonical, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-1")
		require.NoError(t, err)
		require.Equal(t, "dismissed", canonical.State)
		alias, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-alias")
		require.NoError(t, err)
		require.Equal(t, "open", alias.State)
	})

	t.Run("reopen", func(t *testing.T) {
		app, handlers := setup(t, "dismissed", "dismissed")
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/reopen?namespace=demo", nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		canonical, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-1")
		require.NoError(t, err)
		require.Equal(t, "open", canonical.State)
		alias, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-alias")
		require.NoError(t, err)
		require.Equal(t, "dismissed", alias.State)
	})

	for _, tt := range []struct {
		name, state, proposal, want string
		pr                          *int
	}{
		{name: "open pull request", state: "dismissed", proposal: "pr_opened", pr: new(7), want: "pr_open"},
		{name: "patch ready", state: "dismissed", proposal: "succeeded", want: "patch_ready"},
		{name: "patch running", state: "dismissed", proposal: "pending", want: "patch_pending"},
		{name: "patch failed", state: "dismissed", proposal: "failed", want: "open"},
		{name: "resolved finding came back", state: "resolved", proposal: "pr_opened", pr: new(7), want: "open"},
	} {
		t.Run("reopen with "+tt.name, func(t *testing.T) {
			app, handlers := setup(t, "open", "dismissed")
			finding, err := handlers.securityStore.GetFinding(t.Context(), "demo", "finding-1")
			require.NoError(t, err)
			finding.PatchProposalID, finding.PRNumber = "proposal-1", tt.pr
			require.NoError(t, handlers.securityStore.UpsertFinding(t.Context(), finding))
			require.NoError(t, handlers.securityStore.CreatePatchProposal(t.Context(), &store.PatchProposal{
				ID: "proposal-1", Namespace: "demo", RepositoryScan: finding.RepositoryScan, FindingID: finding.ID, TaskName: "patch-1", Status: tt.proposal,
			}))
			require.NoError(t, handlers.securityStore.UpdateFindingState(t.Context(), "demo", finding.ID, tt.state))
			resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/reopen?namespace=demo", nil))
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
			finding, err = handlers.securityStore.GetFinding(t.Context(), "demo", finding.ID)
			require.NoError(t, err)
			require.Equal(t, tt.want, finding.State)

			if tt.state != findingStateDismissed {
				return
			}
			resp, err = app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/reopen?namespace=demo", nil))
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
			finding, err = handlers.securityStore.GetFinding(t.Context(), "demo", finding.ID)
			require.NoError(t, err)
			require.Equal(t, tt.want, finding.State, "a repeated reopen changed the state")
		})
	}

	t.Run("validate", func(t *testing.T) {
		app, handlers := setup(t, "open", "open")
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/validate?namespace=demo", nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, resp.StatusCode)

		canonical, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-1")
		require.NoError(t, err)
		require.Equal(t, "pending", canonical.ValidationStatus)
		alias, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-alias")
		require.NoError(t, err)
		require.Equal(t, "failed", alias.ValidationStatus)
		var tasks corev1alpha1.TaskList
		require.NoError(t, handlers.client.List(context.Background(), &tasks, client.InNamespace("demo")))
		require.Len(t, tasks.Items, 1)
		require.Equal(t, "finding-1", tasks.Items[0].Labels[labels.LabelSecurityFindingID])

		canonical.ScanRunID = "scan-run-3"
		require.NoError(t, handlers.securityStore.UpsertFinding(context.Background(), canonical))
		resp, err = app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/validate?namespace=demo", nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
		require.NoError(t, handlers.client.List(context.Background(), &tasks, client.InNamespace("demo")))
		require.Len(t, tasks.Items, 2)
		scanRuns := make([]string, 0, len(tasks.Items))
		for i := range tasks.Items {
			task := &tasks.Items[i]
			require.Equal(t, "finding-1", task.Labels[labels.LabelSecurityFindingID])
			scanRunID := task.Labels[labels.LabelSecurityScanID]
			prefix := fmt.Sprintf("scan-1-validation-%s-finding-1-%s-", security.StageValidation, scanRunID)
			require.True(t, strings.HasPrefix(task.Name, prefix), "task %q does not identify its canonical scan occurrence", task.Name)
			scanRuns = append(scanRuns, scanRunID)
		}
		require.ElementsMatch(t, []string{"scan-run-1", "scan-run-3"}, scanRuns)
	})

	t.Run("generate patch", func(t *testing.T) {
		app, handlers := setup(t, "validated", "open")
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/patch?namespace=demo", nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode)

		canonical, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-1")
		require.NoError(t, err)
		require.Equal(t, "patch_pending", canonical.State)
		require.NotEmpty(t, canonical.PatchProposalID)
		alias, err := handlers.securityStore.GetFinding(context.Background(), "demo", "finding-alias")
		require.NoError(t, err)
		require.Equal(t, "open", alias.State)
		require.Empty(t, alias.PatchProposalID)
		proposals, err := handlers.securityStore.ListPatchProposals(context.Background(), "demo", "finding-1")
		require.NoError(t, err)
		require.Len(t, proposals, 1)
		require.Equal(t, "finding-1", proposals[0].FindingID)
	})
}

func TestCreateSecurityPullRequest_ContextTokenTransactionContextAuthorizationDenied(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
			PatchAgentRef:    &corev1alpha1.AgentReference{Name: "patch"},
		},
	}
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan)
	ctx := context.Background()
	require.NoError(t, handlers.securityStore.UpsertFinding(ctx, &store.Finding{
		ID:             "finding-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		ScanRunID:      "scan-run-1",
		Fingerprint:    "fp-1",
		Title:          "Command injection",
		Summary:        "Unsanitized user input reaches shell execution.",
		Severity:       "critical",
		Confidence:     "high",
		State:          "validated",
	}))

	token := issueTestContextToken(t, provider, nil, map[string]any{
		"scope": ContextTokenScopeSecurityWrite,
		"tctx": map[string]any{
			"namespace": "demo",
			"repo":      "https://github.com/sozercan/other",
			"branch":    "main",
			"agent":     "demo/patch",
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/pull-request?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	finding, err := handlers.securityStore.GetFinding(ctx, "demo", "finding-1")
	require.NoError(t, err)
	require.Equal(t, "validated", finding.State)
}

func TestCreateManualSecurityScan_ContextTokenStampsTaskRequesterAndTransaction(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Ref:              "refs/tags/v1.0.0",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent := securityRuntimeTestAgent(scan.Spec.AnalysisAgentRef.Name)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, analysisAgent)

	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite + " " + ContextTokenScopeConfigMapsRead})
	req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-1/scans?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var run store.ScanRun
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&run))
	require.NotEmpty(t, run.TaskName)

	task := &corev1alpha1.Task{}
	require.NoError(t, handlers.client.Get(context.Background(), clientObjectKey(run.TaskName), task))
	require.NotNil(t, task.Spec.RequestedBy)
	require.Equal(t, testContextTokenSubject, task.Spec.RequestedBy.Subject)
	require.NotNil(t, task.Spec.Transaction)
	require.Equal(t, testContextTokenTransactionID, task.Spec.Transaction.ID)
	require.Equal(t, labels.SelectorValue(testContextTokenTransactionID), task.Labels[labels.LabelTransactionID])
	require.Equal(t, testContextTokenTransactionID, task.Annotations[labels.AnnotationTransactionID])
	require.Empty(t, task.Spec.Env)
	require.Contains(t, task.Spec.Prompt, `"kind":"`+security.AgentResultKindThreatModel+`"`)
	require.Contains(t, task.Spec.Prompt, `"repositoryScan":"scan-1"`)
	require.Contains(t, task.Spec.Prompt, `"scanId":"`+run.ID+`"`)
	require.Contains(t, task.Spec.Prompt, `"policyDigest":"`+run.PolicyDigest+`"`)
	require.NotNil(t, task.Spec.Workspace)
	require.Empty(t, task.Spec.Workspace.Branch)
	require.Equal(t, "refs/tags/v1.0.0", task.Spec.Workspace.Ref)
}

func TestCreateManualSecurityScanConcurrentRequestsReturnCreatedAndConflict(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-concurrent", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent := securityRuntimeTestAgent(scan.Spec.AnalysisAgentRef.Name)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, analysisAgent)
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})

	type response struct {
		status int
		body   string
		err    error
	}
	start := make(chan struct{})
	responses := make(chan response, 2)
	for range 2 {
		go func() {
			<-start
			req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-concurrent/scans?namespace=demo", nil)
			req.Header.Set(TransactionTokenHeaderName, token)
			resp, err := app.Test(req)
			if err != nil {
				responses <- response{err: err}
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			responses <- response{status: resp.StatusCode, body: string(body), err: readErr}
		}()
	}
	close(start)

	created := 0
	conflicts := 0
	for range 2 {
		result := <-responses
		require.NoError(t, result.err)
		switch result.status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
			require.Contains(t, result.body, "a security scan is already running for this repository")
		default:
			t.Fatalf("concurrent scan status = %d body=%q", result.status, result.body)
		}
	}
	require.Equal(t, 1, created)
	require.Equal(t, 1, conflicts)

	var tasks corev1alpha1.TaskList
	require.NoError(t, handlers.client.List(context.Background(), &tasks, client.InNamespace("demo")))
	require.Len(t, tasks.Items, 1)
	runs, _, err := handlers.securityStore.ListScanRuns(context.Background(), "demo", "scan-concurrent", 10, "")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, "pending", runs[0].Phase)
}

func TestCreateManualSecurityScanReleasesAdmissionWhenTaskCreationFails(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	ctxTokenConfig := testContextTokenConfig(t, provider, "")
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-create-failure", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent := securityRuntimeTestAgent(scan.Spec.AnalysisAgentRef.Name)
	app, handlers := setupSecurityHandlersWithAuthzFixture(t, ctxTokenConfig, ContextTokenAuthorizationModeEnforce, scan, analysisAgent)
	baseClient := handlers.client
	baseWithWatch, ok := baseClient.(client.WithWatch)
	require.True(t, ok)
	handlers.client = interceptor.NewClient(baseWithWatch, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1alpha1.Task); ok {
				return errors.New("injected task create failure")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	token := issueTestContextToken(t, provider, nil, map[string]any{"scope": ContextTokenScopeSecurityWrite})
	req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-create-failure/scans?namespace=demo", nil)
	req.Header.Set(TransactionTokenHeaderName, token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	ctx := context.Background()
	runs, _, err := handlers.securityStore.ListScanRuns(ctx, "demo", scan.Name, 10, "")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.True(t, runs[0].CancellationPending)
	_, err = security.RetireStaleScanRuns(ctx, handlers.securityStore, baseClient, baseClient, scan)
	require.NoError(t, err)
	runs, _, err = handlers.securityStore.ListScanRuns(ctx, "demo", scan.Name, 10, "")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, "failed", runs[0].Phase)
	require.NotNil(t, runs[0].CompletedAt)
	require.Equal(t, "scan task creation failed", runs[0].ErrorMessage)
	var tasks corev1alpha1.TaskList
	require.NoError(t, baseClient.List(ctx, &tasks, client.InNamespace("demo")))
	require.Empty(t, tasks.Items)

	require.NoError(t, handlers.securityStore.CreateScanRun(ctx, &store.ScanRun{
		ID:             "scan-create-failure-retry",
		Namespace:      "demo",
		RepositoryScan: scan.Name,
		TaskName:       "scan-create-failure-retry-task",
		Mode:           "manual",
		Phase:          "pending",
		IdempotencyKey: "scanidem:create-failure-retry",
		StartedAt:      time.Now(),
	}))
}

func TestCreateSecurityPullRequestReturnsGovernedReceiptWithoutGitHubMutation(t *testing.T) {
	t.Parallel()
	githubCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		githubCalled = true
		t.Fatalf("receipt lookup must not call the repository forge: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: server.URL,
			Branch:  "main",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))

	handlers := NewHandlers(HandlersConfig{
		Client:        fakeClient,
		SecurityStore: securityStore,
	})

	ctx := context.Background()
	prNumber := 99
	prURL := server.URL + "/pull/99"
	require.NoError(t, securityStore.UpsertFinding(ctx, &store.Finding{
		ID:              "finding-1",
		Namespace:       "demo",
		RepositoryScan:  "scan-1",
		ScanRunID:       "scan-run-1",
		Fingerprint:     "fp-1",
		Title:           "Command injection",
		Summary:         "Unsanitized user input reaches shell execution.",
		Severity:        "critical",
		Confidence:      "high",
		State:           "pr_open",
		RootCause:       "Shell command arguments are concatenated directly.",
		Remediation:     "Use argument arrays and validate inputs.",
		PatchProposalID: "patch-1",
		PRNumber:        &prNumber,
		PRURL:           prURL,
	}))
	require.NoError(t, securityStore.CreatePatchProposal(ctx, &store.PatchProposal{
		ID:             "patch-1",
		Namespace:      "demo",
		RepositoryScan: "scan-1",
		FindingID:      "finding-1",
		TaskName:       "patch-task-1",
		Branch:         "orka/security/fnd-123",
		Status:         "pr_opened",
		PRNumber:       &prNumber,
		PRURL:          prURL,
	}))
	require.NoError(t, securityStore.UpsertFinding(ctx, &store.Finding{
		ID:               "finding-alias",
		Namespace:        "demo",
		RepositoryScan:   "scan-1",
		ScanRunID:        "scan-run-2",
		Fingerprint:      "fp-alias",
		Title:            "Command injection alias",
		Summary:          "A duplicate observation of the command injection finding.",
		Severity:         "critical",
		Confidence:       "high",
		State:            "open",
		DuplicateOf:      "finding-1",
		PatchProposalID:  "",
		ValidationStatus: "validated",
	}))

	app := fiber.New()
	app.Post("/security/findings/:id/pull-request", handlers.CreateSecurityPullRequest)

	req := httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/pull-request?namespace=demo", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body struct {
		PRNumber int    `json:"prNumber"`
		PRURL    string `json:"prURL"`
		Status   string `json:"status"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Equal(t, prNumber, body.PRNumber)
	require.Equal(t, prURL, body.PRURL)
	require.Equal(t, "Open", body.Status)
	require.False(t, githubCalled)

	aliasReq := httptest.NewRequest(http.MethodPost, "/security/findings/finding-alias/pull-request?namespace=demo", nil)
	aliasResp, err := app.Test(aliasReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, aliasResp.StatusCode)
	var aliasBody struct {
		PRNumber int    `json:"prNumber"`
		PRURL    string `json:"prURL"`
		Status   string `json:"status"`
	}
	require.NoError(t, json.NewDecoder(aliasResp.Body).Decode(&aliasBody))
	require.Equal(t, prNumber, aliasBody.PRNumber)
	require.Equal(t, prURL, aliasBody.PRURL)
	require.Equal(t, "Open", aliasBody.Status)

	proposals, err := securityStore.ListPatchProposals(ctx, "demo", "finding-1")
	require.NoError(t, err)
	require.Len(t, proposals, 1)
	require.Equal(t, "pr_opened", proposals[0].Status)
	require.Equal(t, prURL, proposals[0].PRURL)
	require.Equal(t, prNumber, *proposals[0].PRNumber)

	finding, err := securityStore.GetFinding(ctx, "demo", "finding-1")
	require.NoError(t, err)
	require.Equal(t, "pr_open", finding.State)
	require.Equal(t, "patch-1", finding.PatchProposalID)
	require.Equal(t, prURL, finding.PRURL)
	require.Equal(t, prNumber, *finding.PRNumber)

	require.NoError(t, securityStore.UpdateFindingState(ctx, "demo", finding.ID, "resolved"))
	reobserved, err := securityStore.GetFinding(ctx, "demo", finding.ID)
	require.NoError(t, err)
	reobserved.State = "open"
	reobserved.PatchProposalID = ""
	reobserved.PRNumber = nil
	reobserved.PRURL = ""
	require.NoError(t, securityStore.UpsertObservedFinding(ctx, reobserved))

	staleReq := httptest.NewRequest(http.MethodPost, "/security/findings/finding-1/pull-request?namespace=demo", nil)
	staleResp, err := app.Test(staleReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, staleResp.StatusCode)
	reopened, err := securityStore.GetFinding(ctx, "demo", finding.ID)
	require.NoError(t, err)
	require.Equal(t, "open", reopened.State)
	require.Empty(t, reopened.PatchProposalID)
	require.Nil(t, reopened.PRNumber)
	require.Empty(t, reopened.PRURL)
}

func TestCreateSecurityPatchTaskRequestsGovernedPublication(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scan-1",
			Namespace: "demo",
		},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:                      securityTestRepoURL,
			ForkRepo:                     securityTestRepoURL,
			Branch:                       "main",
			Ref:                          "f00dbabe",
			PRBaseBranch:                 "main",
			ReadCredentialRef:            &corev1.LocalObjectReference{Name: "source-read"},
			PublicationReadCredentialRef: &corev1.LocalObjectReference{Name: "target-read"},
			PublicationCredentialRef:     &corev1.LocalObjectReference{Name: "target-write"},
			ForgeCredentialRef:           &corev1.LocalObjectReference{Name: "forge"},
			AnalysisAgentRef:             corev1alpha1.AgentReference{Name: "analysis"},
			PatchAgentRef:                &corev1alpha1.AgentReference{Name: "patch"},
		},
	}

	patchAgent, cachedRuntime, apiReader := securityExternalRuntimePolicySkew(
		scheme, scan.Spec.PatchAgentRef.Name, corev1alpha1.WorkspaceIntentWrite, []string{"read_evidence"},
	)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, patchAgent, cachedRuntime).Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))

	handlers := NewHandlers(HandlersConfig{
		Client:        fakeClient,
		APIReader:     securityRuntimePolicySkewReader{Reader: fakeClient, policyReader: apiReader},
		SecurityStore: securityStore,
	})

	finding := &store.Finding{
		ID:         "fnd_123",
		Namespace:  "demo",
		ScanRunID:  "scan-run-123",
		Title:      "Command injection",
		Severity:   "high",
		Confidence: "high",
	}

	proposal, err := handlers.createSecurityPatchTask(context.Background(), nil, scan, finding)
	require.NoError(t, err)
	require.NotNil(t, proposal)
	require.Equal(t, "pending", proposal.Status)
	require.NotEmpty(t, proposal.Branch)

	var tasks corev1alpha1.TaskList
	require.NoError(t, fakeClient.List(context.Background(), &tasks, client.InNamespace("demo")))
	require.Len(t, tasks.Items, 1)
	task := tasks.Items[0]
	require.Equal(t, proposal.TaskName, task.Name)
	require.Equal(t, finding.ScanRunID, task.Labels[labels.LabelSecurityScanID])
	require.Equal(t, corev1alpha1.TaskTypeAgent, task.Spec.Type)
	require.Equal(t, "patch", task.Spec.AgentRef.Name)
	require.NotNil(t, task.Spec.AgentRuntime)
	require.Equal(t, []string{"read_evidence"}, task.Spec.AgentRuntime.AllowedTools)
	require.Empty(t, task.Spec.Env)
	require.Contains(t, task.Spec.Prompt, proposal.Branch)
	require.NotNil(t, task.Spec.Workspace)
	workspace := task.Spec.Workspace
	require.Equal(t, corev1alpha1.WorkspaceIntentWrite, workspace.Intent)
	require.Equal(t, securityTestRepoURL, workspace.GitRepo)
	require.Equal(t, securityTestRepoURL, workspace.PublicationGitRepo)
	require.Equal(t, "main", workspace.Branch)
	require.Equal(t, "f00dbabe", workspace.Ref)
	require.Equal(t, proposal.Branch, workspace.PushBranch)
	require.Equal(t, "main", workspace.PRBaseBranch)
	require.True(t, workspace.CreatePR)
	for name, tc := range map[string]struct {
		ref  *corev1alpha1.WorkspaceCredentialReference
		want string
	}{
		"read":             {ref: workspace.ReadCredentialRef, want: "source-read"},
		"publication read": {ref: workspace.PublicationReadCredentialRef, want: "target-read"},
		"publication":      {ref: workspace.PublicationCredentialRef, want: "target-write"},
		"forge":            {ref: workspace.ForgeCredentialRef, want: "forge"},
	} {
		require.NotNil(t, tc.ref, name)
		require.Equal(t, tc.want, tc.ref.Name, name)
	}
	proposals, err := securityStore.ListPatchProposals(context.Background(), "demo", finding.ID)
	require.NoError(t, err)
	require.Len(t, proposals, 1)
	require.Equal(t, proposal.ID, proposals[0].ID)
	require.Equal(t, proposal.Branch, proposals[0].Branch)
}

func TestCreateSecurityValidationTaskMaterializesRuntimeRefAllowedTools(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-validation", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: securityTestRepoURL, AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent, cachedRuntime, apiReader := securityExternalRuntimePolicySkew(
		scheme, scan.Spec.AnalysisAgentRef.Name, corev1alpha1.WorkspaceIntentRead, []string{},
	)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan, analysisAgent, cachedRuntime).Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
	handlers := NewHandlers(HandlersConfig{Client: fakeClient, APIReader: securityRuntimePolicySkewReader{Reader: fakeClient, policyReader: apiReader}, SecurityStore: securityStore})
	finding := &store.Finding{
		ID: "finding-validation", Namespace: "demo", RepositoryScan: scan.Name, Severity: "high", Confidence: "high",
	}

	require.NoError(t, handlers.createSecurityValidationTask(context.Background(), nil, scan, finding))
	var tasks corev1alpha1.TaskList
	require.NoError(t, fakeClient.List(context.Background(), &tasks, client.InNamespace("demo")))
	require.Len(t, tasks.Items, 1)
	require.NotNil(t, tasks.Items[0].Spec.AgentRuntime)
	require.NotNil(t, tasks.Items[0].Spec.AgentRuntime.AllowedTools)
	require.Empty(t, tasks.Items[0].Spec.AgentRuntime.AllowedTools)
	storedFinding, err := securityStore.GetFinding(context.Background(), "demo", finding.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", storedFinding.ValidationStatus)
}

func TestCreateSecurityPatchTaskRejectsLegacyCredentialReuse(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-legacy", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			GitSecretRef:     &corev1.LocalObjectReference{Name: "legacy-all-powerful"},
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(scan).Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
	handlers := NewHandlers(HandlersConfig{Client: fakeClient, SecurityStore: securityStore})
	finding := &store.Finding{ID: "fnd_legacy", Namespace: "demo", Title: "Legacy authority reuse"}

	proposal, err := handlers.createSecurityPatchTask(context.Background(), nil, scan, finding)
	require.Nil(t, proposal)
	var fiberErr *fiber.Error
	require.ErrorAs(t, err, &fiberErr)
	require.Equal(t, http.StatusBadRequest, fiberErr.Code)
	require.Contains(t, fiberErr.Message, "spec.readCredentialRef is required")

	var tasks corev1alpha1.TaskList
	require.NoError(t, fakeClient.List(context.Background(), &tasks, client.InNamespace("demo")))
	require.Empty(t, tasks.Items)
	proposals, err := securityStore.ListPatchProposals(context.Background(), "demo", finding.ID)
	require.NoError(t, err)
	require.Empty(t, proposals)
}

func TestValidateRepositoryScanSpecPoCExecution(t *testing.T) {
	pinnedImage := "ghcr.io/example/runner@sha256:" + strings.Repeat("a", 64)
	baseSpec := func() corev1alpha1.RepositoryScanSpec {
		return corev1alpha1.RepositoryScanSpec{
			RepoURL:          "https://github.com/org/repo",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analyst"},
		}
	}

	fallbackSpec := baseSpec()
	fallbackSpec.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Image:   pinnedImage,
		Command: "go test ./...",
	}
	fallbackSpec.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		AllowedHarnesses: []string{"go-test", "pytest", "sh"},
		Timeout:          &metav1.Duration{Duration: 5 * time.Second},
	}
	require.NoError(t, validateRepositoryScanSpecValues(fallbackSpec))

	missingImage := baseSpec()
	missingImage.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{}
	require.ErrorContains(t, validateRepositoryScanSpecValues(missingImage), "digest-pinned OCI image")

	unpinnedImage := baseSpec()
	unpinnedImage.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image: "ghcr.io/example/runner:latest",
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(unpinnedImage), "digest-pinned OCI image")

	badHarness := baseSpec()
	badHarness.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image:            pinnedImage,
		AllowedHarnesses: []string{"ruby"},
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(badHarness), "unsupported harness")

	subSecondTimeout := baseSpec()
	subSecondTimeout.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		Image:   pinnedImage,
		Timeout: &metav1.Duration{Duration: 500 * time.Millisecond},
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(subSecondTimeout), "at least 1s")

	profileOnly := baseSpec()
	profileOnly.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile:               security.VerificationProfileGoV1,
		RequireFailBeforePass: true,
	}
	require.NoError(t, validateRepositoryScanSpecValues(profileOnly))

	profileWithImage := baseSpec()
	profileWithImage.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile: security.VerificationProfileGoV1,
		Image:   pinnedImage,
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(profileWithImage), "mutually exclusive")

	profileDoesNotFallbackToPoC := baseSpec()
	profileDoesNotFallbackToPoC.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile: security.VerificationProfileGoV1,
	}
	profileDoesNotFallbackToPoC.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{
		AllowedHarnesses: []string{"go-test"},
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(profileDoesNotFallbackToPoC), "digest-pinned OCI image")

	withDeps := baseSpec()
	withDeps.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile: security.VerificationProfileGoV1,
		DependencyResolution: &corev1alpha1.RepositoryScanDependencyResolutionSpec{
			Ecosystem:       security.DependencyEcosystemGoMod,
			MirrorURL:       "https://proxy.internal.example",
			ResolverImage:   pinnedImage,
			BundleClaimName: "tenant-deps",
		},
	}
	require.NoError(t, validateRepositoryScanSpecValues(withDeps))

	withBadDeps := baseSpec()
	withBadDeps.PatchVerification = &corev1alpha1.RepositoryScanPatchVerificationSpec{
		Profile: security.VerificationProfileGoV1,
		DependencyResolution: &corev1alpha1.RepositoryScanDependencyResolutionSpec{
			Ecosystem:       "npm",
			MirrorURL:       "https://proxy.internal.example",
			ResolverImage:   pinnedImage,
			BundleClaimName: "tenant-deps",
		},
	}
	require.ErrorContains(t, validateRepositoryScanSpecValues(withBadDeps), "unsupported dependency resolution ecosystem")
}

func clientObjectKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: "demo", Name: name}
}
