package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/worker"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestRunStoresTheConsolidationReportAsTheTaskResult(t *testing.T) {
	stored := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/begin"):
			_, _ = io.WriteString(w, `{"status":"skipped","report":{"status":"skipped","skippedReason":"too few Sessions"}}`)
		case strings.HasPrefix(r.URL.Path, "/internal/v1/results/"):
			body, _ := io.ReadAll(r.Body)
			stored <- string(body)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskName, "nightly")
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.AIProvider, "openai")
	t.Setenv(workerenv.AIModel, "test-model")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv(workerenv.MemoryConsolidationMode, "DryRun")
	require.NoError(t, run(""))
	select {
	case body := <-stored:
		require.Contains(t, body, "too few Sessions")
	default:
		t.Fatal("no Task result was stored")
	}
}

func preserveConnectorState(t *testing.T) {
	t.Helper()
	names, bindings := connectorBackedToolNames, connectorBindings
	t.Cleanup(func() { connectorBackedToolNames, connectorBindings = names, bindings })
}

func TestLoadWorkerToolsMarksOnlyConnectorBackedTools(t *testing.T) {
	preserveConnectorState(t)
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(
		connectorTestTool("gh_search", "github-conn"), connectorTestTool("plain", ""),
		connectorTestPolicy("github-conn", corev1alpha1.OutboundAccessPolicySpec{
			Connection: &corev1alpha1.ConnectionOutboundAccess{ProviderRef: corev1alpha1.LocalObjectReference{Name: "github"}},
		}),
	).Build()
	_, loaded, err := loadWorkerTools(
		t.Context(), c, "default", "t1", []string{"gh_search", "plain"}, worker.NewToolExecutor,
	)
	require.NoError(t, err)
	require.True(t, isConnectorBackedTool(loaded["gh_search"]))
	require.NotNil(t, loaded["plain"])
	require.False(t, isConnectorBackedTool(loaded["plain"]))
	require.True(t, connectorBackedToolNames["gh_search"], "the controller must make this call")
	require.False(t, connectorBackedToolNames["plain"])
}

func TestLoadWorkerToolsLetsAVerifiedRemoteToolRun(t *testing.T) {
	preserveConnectorState(t)
	f := newNativeRemoteFixture(t)
	ctx, loaded, err := loadWorkerTools(
		t.Context(), f.client, "team", "task", []string{"health"},
		func() *worker.ToolExecutor { return f.executor },
	)
	require.NoError(t, err)
	toolCtx := &tools.ToolContext{Client: f.client, Namespace: "team", TaskID: "task", TaskUID: "task-uid"}
	result, err := executeNativeRemoteTool(ctx, toolCtx, loaded["health"], json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Contains(t, result, "healthy")
}

func TestWorkerToolContextRefusesUnauthorizedSecretReads(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	env := workerenv.AIWorkerEnv{EnforceTransactionCredentialAuth: true}
	env.TaskName, env.TaskNamespace = "t1", "team"
	toolCtx, err := newWorkerToolContext(t.Context(), c, env)
	require.NoError(t, err)
	require.True(t, toolCtx.RequireSecretReadAuthorization)
	require.NotNil(t, toolCtx.AuthorizeSecretRead(t.Context(), "team", "secret"))
}
