package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/retrieval"
)

const (
	teammateWikiTool       = "wiki-page-retry"
	teammateWikiOtherTool  = "team-handbook"
	teammateWikiSource     = "retry.md"
	teammateWikiEndpoint   = "/pages/retry.md"
	teammateWikiRevision   = "3f1c9a7be2d4560819afc3d27b6e05f48a91d2c6"
	teammateWikiFragment   = "at most twice"
	teammateWikiText       = "Retry a failed read " + teammateWikiFragment + ".\nStop when the turn is stopped.\n"
	teammateWikiArguments  = `{}`
	teammateWikiSecretName = "wiki-page-reader"
	teammateWikiSecretKey  = "bearer"
)

type teammateWikiExchange struct {
	method      string
	uri         string
	contentType string
	operation   string
	body        string
	dump        string
	status      int
}

type teammateWikiServer struct {
	*httptest.Server
	mu        sync.Mutex
	exchanges []teammateWikiExchange
}

type teammateWikiPage struct {
	Source   string `json:"source"`
	Revision string `json:"revision"`
	Text     string `json:"text"`
}

type teammateWikiFixture struct {
	*teammateBrokerFixture
	server     *teammateWikiServer
	secret     *corev1.Secret
	executions int
}

func newTeammateWikiServer(t *testing.T, bearer string) *teammateWikiServer {
	t.Helper()
	pages, err := retrieval.NewHandler(teammateWikiRevision, []retrieval.Document{
		{Path: teammateWikiSource, Text: teammateWikiText},
		{Path: "index.md", Text: "Pages: retry.md\n"},
	})
	require.NoError(t, err)
	server := &teammateWikiServer{}
	server.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorized := r.Header.Get("Authorization") == "Bearer "+bearer
		r.Header.Del("Authorization")
		dump, err := httputil.DumpRequest(r, true)
		if err != nil {
			t.Errorf("dump wiki request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read wiki request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		recorder := httptest.NewRecorder()
		if authorized {
			pages.ServeHTTP(recorder, r)
		} else {
			recorder.WriteHeader(http.StatusUnauthorized)
		}
		server.mu.Lock()
		server.exchanges = append(server.exchanges, teammateWikiExchange{
			method: r.Method, uri: r.RequestURI, contentType: r.Header.Get("Content-Type"),
			operation: r.Header.Get("Idempotency-Key"), body: string(body), dump: string(dump), status: recorder.Code,
		})
		server.mu.Unlock()
		w.Header().Set("Content-Type", recorder.Header().Get("Content-Type"))
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(recorder.Body.Bytes())
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *teammateWikiServer) seen() []teammateWikiExchange {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.exchanges)
}

func newTeammateWikiFixture(t *testing.T, name string) *teammateWikiFixture {
	t.Helper()
	bearer := strings.Repeat("w", 32)
	f := &teammateWikiFixture{teammateBrokerFixture: newTeammateBrokerFixture(t), server: newTeammateWikiServer(t, bearer)}
	namespace := f.teammate.Namespace
	f.secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: teammateWikiSecretName, Namespace: namespace},
		Data:       map[string][]byte{teammateWikiSecretKey: []byte(bearer)},
	}
	data, err := os.ReadFile("../../examples/adaptive-retrieval/page-tool.yaml")
	require.NoError(t, err)
	f.tool = new(corev1alpha1.Tool)
	require.NoError(t, yaml.UnmarshalStrict(data, f.tool))
	require.Equal(t, teammateWikiTool, f.tool.Name)
	require.NotNil(t, f.tool.Spec.HTTP)
	require.Equal(t, "https://reference.example.invalid"+teammateWikiEndpoint, f.tool.Spec.HTTP.URL)
	f.tool.ObjectMeta = metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "wiki-tool-uid", Generation: 1}
	f.tool.Spec.HTTP.URL = f.server.URL + teammateWikiEndpoint
	f.tool.Spec.HTTP.AuthSecretRef = &corev1alpha1.SecretKeySelector{Name: teammateWikiSecretName, Key: teammateWikiSecretKey}
	f.tool.Status = validatedToolStatus(1)
	f.teammate.Spec.Purview.Tools = []string{name}
	f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{teammateBrokerToolName, name}}
	f.executor = func(ctx context.Context, request harnessv2.MCPBrokerCallRequest, descriptor harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
		f.executions++
		var secrets []runtime.Object
		if f.secret != nil {
			secrets = append(secrets, f.secret.DeepCopy())
		}
		return RegistryACPMCPToolExecutor{
			Reader:     fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(f.task.DeepCopy(), f.tool.DeepCopy()).Build(),
			KubeClient: k8sfake.NewSimpleClientset(secrets...),
			HTTPClient: f.server.Client(),
		}.ExecuteACPMCPTool(ctx, request, descriptor)
	}
	return f
}

func (f *teammateWikiFixture) requirePage(t *testing.T) {
	t.Helper()
	recorder := f.call(t, f.tool.Name, teammateWikiArguments)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response harnessv2.MCPBrokerCallResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.False(t, response.IsError, string(response.Result))
	decoder := json.NewDecoder(bytes.NewReader(response.Result))
	decoder.DisallowUnknownFields()
	var page teammateWikiPage
	require.NoError(t, decoder.Decode(&page))
	require.Equal(t, teammateWikiPage{Source: teammateWikiSource, Revision: teammateWikiRevision, Text: teammateWikiText}, page)
	require.Regexp(t, `^[a-f0-9]{40}$`, page.Revision)
}

func requireTeammateWikiArgumentsRefused(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	require.NotContains(t, recorder.Body.String(), teammateWikiFragment)
	if recorder.Code != http.StatusOK {
		require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
		return
	}
	var response harnessv2.MCPBrokerCallResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.IsError, string(response.Result))
}

func TestTeammateWikiPageSendsOnlyTheFixedRequest(t *testing.T) {
	t.Parallel()
	f := newTeammateWikiFixture(t, teammateWikiTool)
	f.requirePage(t)

	exchanges := f.server.seen()
	require.Len(t, exchanges, 1)
	sent := exchanges[0]
	require.Equal(t, http.StatusOK, sent.status)
	require.Equal(t, http.MethodPost, sent.method)
	require.Equal(t, teammateWikiEndpoint, sent.uri)
	require.Equal(t, "application/json", sent.contentType)
	require.Equal(t, "mcp-operation-1", sent.operation)
	require.Equal(t, teammateWikiArguments, sent.body)
	private := make([]string, 0, 2+len(f.inbox.replay))
	private = append(private, f.teammate.Spec.Owner.Subject, f.teammate.Spec.Owner.Issuer)
	for _, message := range f.inbox.replay {
		private = append(private, message.Text)
	}
	for _, value := range private {
		require.NotContains(t, sent.dump, value)
	}
	require.NotContains(t, f.inbox.actions, "turn:"+teammateBrokerActionHistory)
}

func TestTeammateWikiPageRefusesArgumentsBeforeExecution(t *testing.T) {
	t.Parallel()
	for _, name := range []string{teammateWikiTool, teammateWikiOtherTool} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateWikiFixture(t, name)
			for _, arguments := range []string{
				`{"query":"which failed"}`,
				`{"query":""}`,
				`{"query":null}`,
				`{"arguments":{}}`,
				`{"source":"retry.md","revision":"` + teammateWikiRevision + `"}`,
			} {
				requireTeammateWikiArgumentsRefused(t, f.call(t, name, arguments))
				require.Zero(t, f.executions, arguments)
				require.Empty(t, f.server.seen(), arguments)
			}

			f.requirePage(t)
			require.Equal(t, 1, f.executions)
			require.Len(t, f.server.seen(), 1)
		})
	}
}

func TestTeammateWikiPageStopsAfterRevocation(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		revoke     func(*teammateWikiFixture)
		status     int
		executions int
	}{
		"suspended claim": {
			revoke: func(f *teammateWikiFixture) { f.inbox.claim.State = "Suspended" },
			status: http.StatusForbidden, executions: 1,
		},
		"stopped turn": {
			revoke: func(f *teammateWikiFixture) { f.inbox.claim.StopGeneration++ },
			status: http.StatusForbidden, executions: 1,
		},
		"removed from purview": {
			revoke: func(f *teammateWikiFixture) { f.teammate.Spec.Purview.Tools = nil },
			status: http.StatusForbidden, executions: 1,
		},
		"removed from ceiling": {
			revoke: func(f *teammateWikiFixture) {
				f.agent.Spec.Runtime.Ceiling.AllowedTools = []string{teammateBrokerToolName}
			},
			status: http.StatusForbidden, executions: 1,
		},
		"Tool absent from namespace": {
			revoke: func(f *teammateWikiFixture) { f.tool.Namespace = "elsewhere" },
			status: http.StatusForbidden, executions: 1,
		},
		"Tool validation withdrawn": {
			revoke: func(f *teammateWikiFixture) { f.tool.Status = corev1alpha1.ToolStatus{} },
			status: http.StatusBadGateway, executions: 2,
		},
		"Tool Secret removed": {
			revoke: func(f *teammateWikiFixture) { f.secret = nil },
			status: http.StatusBadGateway, executions: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateWikiFixture(t, teammateWikiTool)
			f.requirePage(t)
			require.Len(t, f.server.seen(), 1)

			test.revoke(f)
			response := f.call(t, teammateWikiTool, teammateWikiArguments)
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.NotContains(t, response.Body.String(), teammateWikiFragment)
			require.Equal(t, test.executions, f.executions)
			require.Len(t, f.server.seen(), 1)
		})
	}
}

func TestTeammateWikiPageHidesEndpointAuthFailure(t *testing.T) {
	t.Parallel()
	f := newTeammateWikiFixture(t, teammateWikiTool)
	rejected := strings.Repeat("x", 32)
	f.secret.Data[teammateWikiSecretKey] = []byte(rejected)
	response := f.call(t, teammateWikiTool, teammateWikiArguments)
	require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), teammateWikiFragment)
	require.NotContains(t, response.Body.String(), rejected)
	exchanges := f.server.seen()
	require.Len(t, exchanges, 1)
	require.Equal(t, http.StatusUnauthorized, exchanges[0].status)
}

func TestTeammateWikiPageWithholdsResultRevokedInFlight(t *testing.T) {
	t.Parallel()
	f := newTeammateWikiFixture(t, teammateWikiTool)
	execute := f.executor
	f.executor = func(ctx context.Context, request harnessv2.MCPBrokerCallRequest, descriptor harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
		result, err := execute(ctx, request, descriptor)
		f.inbox.claim.State = "Suspended"
		return result, err
	}
	for range 2 {
		response := f.call(t, teammateWikiTool, teammateWikiArguments)
		require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		require.NotContains(t, response.Body.String(), teammateWikiFragment)
	}
	require.Equal(t, 1, f.executions)
	exchanges := f.server.seen()
	require.Len(t, exchanges, 1)
	require.Equal(t, http.StatusOK, exchanges[0].status)
}

func TestTeammateWikiDraftAndCitationSurviveReplyChecks(t *testing.T) {
	t.Parallel()
	const revision = "fce756da1f7f8d5e4fb7e78b67bf724907abc4a6"
	for _, candidate := range []string{
		`{"audience":"guild","page":"retry.md","base":"` + revision + `","text":"Wait 29 seconds."}`,
		"Wait 29 seconds. Source retry.md at " + revision,
	} {
		reply, refused := acpTeammateCheckedReply(candidate)
		require.False(t, refused)
		require.Equal(t, candidate, reply)
	}
}

func TestTeammateWikiPageUsesExactSchemaKeyword(t *testing.T) {
	t.Parallel()
	f := newTeammateWikiFixture(t, teammateWikiOtherTool)
	f.tool.Spec.Parameters.Raw = []byte(`{"type":"object","maxProperties":0,"maxproperties":1}`)
	requireTeammateWikiArgumentsRefused(t, f.call(t, f.tool.Name, `{"text":"which failed"}`))
	require.Zero(t, f.executions)
	require.Empty(t, f.server.seen())
}
