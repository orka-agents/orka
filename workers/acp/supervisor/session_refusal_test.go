package supervisor

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func createIdleTestSession(t *testing.T, server *Server, cfg Config, profile harnessv2.RuntimeProfile) (harnessv2.CreateRuntimeSessionRequest, *sessionState) {
	t.Helper()
	create := testCreateSessionRequest(t, cfg, profile)
	if created := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg); created.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", created.Code, created.Body.String())
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	return create, server.sessions[create.RuntimeSessionID]
}

func awaitingWorkspaceDelta(
	t *testing.T, server *Server, cfg Config, create harnessv2.CreateRuntimeSessionRequest, state *sessionState, limits harnessv2.WorkspaceDeltaLimits,
) harnessv2.CreateWorkspaceDeltaRequest {
	t.Helper()
	prompt := testStartPromptRequest(t, cfg, create.Metadata.Fence)
	server.mu.Lock()
	defer server.mu.Unlock()
	state.descriptor.State = harnessv2.RuntimeSessionStateValidating
	state.prompt = &promptState{request: prompt, settlement: &harnessv2.PromptSettlement{}, settlementDigest: testDigest("settled")}
	request := harnessv2.CreateWorkspaceDeltaRequest{
		Protocol: harnessv2.ProtocolVersion, Metadata: prompt.Metadata, DeltaID: "delta-1", Intent: state.workspaceIntent,
		VerifiedBaseline: create.Workspace.Baseline, PromptSettlementDigest: testDigest("settled"), Limits: limits,
	}
	request.Metadata.OperationID = "workspace-delta-1"
	request.Metadata.ExpiresAt = time.Now().UTC().Add(time.Minute)
	request.Metadata.RequestDigest = ""
	sealRequest(t, &request.Metadata.RequestDigest, request)
	return request
}

func assertRefusal(t *testing.T, response *httptest.ResponseRecorder, status int, code harnessv2.ErrorCode, retryable bool) {
	t.Helper()
	var failure harnessv2.ErrorResponse
	decodeResponse(t, response, &failure)
	if response.Code != status || failure.Code != code || failure.Retryable != retryable {
		t.Fatalf("response = %d %#v, want %d %s retryable=%t", response.Code, failure, status, code, retryable)
	}
}

func TestStartPromptRefusalLeavesSessionWithoutPrompt(t *testing.T) {
	for _, test := range []struct {
		name      string
		prepare   func(*Server, *sessionState)
		status    int
		code      harnessv2.ErrorCode
		retryable bool
	}{
		{name: "session awaiting workspace validation", prepare: func(_ *Server, state *sessionState) {
			state.descriptor.State = harnessv2.RuntimeSessionStateValidating
		}, status: http.StatusConflict, code: harnessv2.ErrorCodeAlreadyAccepted},
		{name: "authorization for another tool policy", prepare: func(_ *Server, state *sessionState) {
			state.profile.ToolPolicyDigest = testDigest("another tool policy")
		}, status: http.StatusGone, code: harnessv2.ErrorCodeStaleFence},
		{name: "every prompt slot in use", prepare: func(server *Server, _ *sessionState) {
			for range cap(server.promptSlots) {
				server.promptSlots <- struct{}{}
			}
		}, status: http.StatusTooManyRequests, code: harnessv2.ErrorCodeRateLimited, retryable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, cfg, profile := newTestServer(t, "immediate")
			create, state := createIdleTestSession(t, server, cfg, profile)
			server.mu.Lock()
			test.prepare(server, state)
			server.mu.Unlock()
			held := len(server.promptSlots)
			prompt := testStartPromptRequest(t, cfg, create.Metadata.Fence)
			response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1/prompts/prompt-1", prompt, cfg)
			assertRefusal(t, response, test.status, test.code, test.retryable)
			server.mu.Lock()
			defer server.mu.Unlock()
			if state.prompt != nil || len(server.promptSlots) != held {
				t.Fatalf("a refused prompt was kept or changed slots in use from %d to %d", held, len(server.promptSlots))
			}
		})
	}
}

func TestStartPromptSettlesAndFreesItsSlotWhenTheClientDisconnects(t *testing.T) {
	server, cfg, profile := newTestServer(t, "wait")
	create, state := createIdleTestSession(t, server, cfg, profile)
	prompt := testStartPromptRequest(t, cfg, create.Metadata.Fence)
	server.Handler().ServeHTTP(
		&zeroByteDisconnectedWriter{header: http.Header{}},
		mutationHTTPRequest(t, http.MethodPut, "/v2/runtime-sessions/session-1/prompts/prompt-1", prompt, cfg),
	)
	server.mu.Lock()
	defer server.mu.Unlock()
	if state.prompt == nil || state.prompt.settlement == nil || state.prompt.settlement.Outcome == harnessv2.PromptOutcomeSucceeded {
		t.Fatal("a prompt whose client disconnected was not settled as unsuccessful")
	}
	if len(server.promptSlots) != 0 {
		t.Fatalf("a prompt whose client disconnected left %d slots in use", len(server.promptSlots))
	}
}

func TestWorkspaceDeltaRefusesRequestsThatDoNotMatchTheSettledPrompt(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*sessionState)
		code    harnessv2.ErrorCode
	}{
		{name: "prompt still running", prepare: func(state *sessionState) { state.prompt.settlement = nil }, code: harnessv2.ErrorCodeSessionPoisoned},
		{name: "prompt of another task", prepare: func(state *sessionState) { state.prompt.request.Metadata.TaskUID = "another-task" }, code: harnessv2.ErrorCodeDigestConflict},
		{name: "another baseline", prepare: func(state *sessionState) { state.descriptor.WorkspaceBaseline.Revision = "another-revision" }, code: harnessv2.ErrorCodeDigestConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, cfg, profile := newTestServer(t, "immediate")
			create, state := createIdleTestSession(t, server, cfg, profile)
			request := awaitingWorkspaceDelta(t, server, cfg, create, state, harnessv2.WorkspaceDeltaLimits{MaxBytes: 1 << 20, MaxEntries: 100})
			server.mu.Lock()
			test.prepare(state)
			server.mu.Unlock()
			response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1/workspace-deltas/delta-1", request, cfg)
			assertRefusal(t, response, http.StatusConflict, test.code, false)
			server.mu.Lock()
			defer server.mu.Unlock()
			if state.descriptor.State != harnessv2.RuntimeSessionStateValidating || len(state.deltas) != 0 {
				t.Fatalf("a mismatched request left state %s and %d deltas", state.descriptor.State, len(state.deltas))
			}
		})
	}
}

func TestCreateSessionRefusesSessionsBeyondResidentCapacity(t *testing.T) {
	server, cfg, profile := newTestServer(t, "immediate")
	server.cfg.Capabilities.Limits.MaxResidentSessions = 1
	createIdleTestSession(t, server, cfg, profile)
	second := testCreateSessionRequest(t, cfg, profile)
	second.RuntimeSessionID = "session-2"
	second.Metadata.Fence.RuntimeSessionUID = "session-uid-2"
	second.Metadata.OperationID = "create-session-2"
	second.Metadata.RequestDigest = ""
	sealRequest(t, &second.Metadata.RequestDigest, second)
	response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-2", second, cfg)
	assertRefusal(t, response, http.StatusTooManyRequests, harnessv2.ErrorCodeRateLimited, true)
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.sessions) != 1 {
		t.Fatalf("resident sessions = %d, want 1", len(server.sessions))
	}
}

func TestCreateSessionFailureReleasesProxiesAndFiles(t *testing.T) {
	server, cfg, profile := newTestServer(t, "immediate")
	var paths acp.SessionPaths
	server.cfg.Provider.EnvironmentForSession = func(_ harnessv2.CreateRuntimeSessionRequest, prepared acp.SessionPaths, _ ProviderProxyBinding) (map[string]string, error) {
		paths = prepared
		return nil, errors.New("provider environment is unavailable")
	}
	create := testCreateSessionRequest(t, cfg, profile)
	response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg)
	assertRefusal(t, response, http.StatusInternalServerError, harnessv2.ErrorCodeSessionPoisoned, true)
	if paths.Root == "" {
		t.Fatal("creation failed before the session files were prepared")
	}
	if _, err := os.Lstat(paths.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed creation left its session files: %v", err)
	}
	server.providerProxy.mu.RLock()
	defer server.providerProxy.mu.RUnlock()
	server.mcpProxy.mu.RLock()
	defer server.mcpProxy.mu.RUnlock()
	if len(server.providerProxy.sessions) != 0 || len(server.mcpProxy.sessions) != 0 {
		t.Fatalf("a failed creation left %d provider and %d MCP credentials", len(server.providerProxy.sessions), len(server.mcpProxy.sessions))
	}
}

func TestCreateSessionProtectsAnotherLineagesDurableWorkspace(t *testing.T) {
	const savedFile = "saved.txt"
	for _, test := range []struct {
		name       string
		repository string
		resume     bool
		minimum    uint64
	}{
		{name: "resume refuses another repository", repository: "github.com/orka-agents/another", resume: true},
		{name: "resume refuses an older generation", resume: true, minimum: 9},
		{name: "new session does not see another repository", repository: "github.com/orka-agents/another"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, cfg, profile := newTestServer(t, "immediate")
			server.cfg.DurableWorkspaceDir = t.TempDir()
			create := testCreateSessionRequest(t, cfg, profile)
			create.Workspace.ExpectDurableResume = test.resume
			create.Workspace.ExpectDurableResumeMinGeneration = test.minimum
			create.Metadata.RequestDigest = ""
			sealRequest(t, &create.Metadata.RequestDigest, create)
			repository := test.repository
			if repository == "" {
				repository = create.Workspace.Baseline.RepositoryIdentity
			}
			component := string(create.Metadata.Fence.RuntimeSessionUID)
			saved, _, err := acp.PrepareDurableSessionWorkspace(server.cfg.DurableWorkspaceDir, component, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(saved, savedFile), []byte("unpublished work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := acp.CommitDurableSessionWorkspace(server.cfg.DurableWorkspaceDir, component, acp.DurableWorkspaceBinding{
				RepositoryIdentity: repository, Revision: create.Workspace.Baseline.Revision, SessionIdentityHighWater: 1, SessionGeneration: 1,
			}); err != nil {
				t.Fatal(err)
			}
			started := false
			var visible error
			server.cfg.Provider.PrepareSession = func(paths acp.SessionPaths) error {
				started = true
				_, visible = os.Lstat(filepath.Join(paths.Workspace, savedFile))
				return errors.New("stop before the adapter starts")
			}
			response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg)
			if !test.resume {
				if !started || !errors.Is(visible, os.ErrNotExist) {
					t.Fatalf("new session started=%t and looked up another repository's file with %v", started, visible)
				}
				return
			}
			assertRefusal(t, response, http.StatusConflict, harnessv2.ErrorCodeWorkspaceResumeLost, false)
			if _, err := os.Lstat(filepath.Join(saved, savedFile)); err != nil || started {
				t.Fatalf("refused resume started=%t and left the saved file with %v", started, err)
			}
		})
	}
}
