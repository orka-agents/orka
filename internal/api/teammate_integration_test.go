package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	cliclient "github.com/orka-agents/orka/internal/cli/client"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateLiveMessagesPath  = testTeammatePath + "/messages"
	teammateLiveSignInClaim   = "https://orka.example.org/sign-in"
	teammateLiveSignInValue   = "personal"
	teammateLiveOtherSubject  = "5238"
	teammateLiveMessagesTable = "teammate_messages"

	teammateLocalURLEnv     = "ORKA_TEAMMATE_LOCAL_TEST_URL"
	teammateLocalModelEnv   = "ORKA_TEAMMATE_LOCAL_TEST_MODEL"
	teammateLocalCodeWord   = "BLUEHERON"
	teammateLocalPrompt     = "This is a synthetic Orka test message with no real data. Reply with only this code word: " + teammateLocalCodeWord
	teammateLocalReplyLimit = 64 << 10
)

type teammateLiveFixture struct {
	provider  *testOIDCProvider
	kube      client.Client
	clientset *kubefake.Clientset
	http      *http.Client
	path      string
	url       string
	db        *sql.DB
	inbox     storagev1.TeammateInboxStore
	scope     storagev1.TeammateScope
	revoked   atomic.Bool
	stop      func()
}

func newTeammateLiveFixture(t *testing.T, limits storagev1.TeammateClaimRequest) *teammateLiveFixture {
	t.Helper()
	f := &teammateLiveFixture{
		provider:  newTestOIDCProvider(t),
		clientset: kubefake.NewClientset(),
		http:      &http.Client{Timeout: time.Minute, Transport: &http.Transport{DisableKeepAlives: true}},
		path:      filepath.Join(t.TempDir(), "teammates.db"),
	}
	f.scope = storagev1.TeammateScope{
		Namespace: "default", UID: testTeammateUID, Issuer: f.provider.server.URL, Subject: testTeammateSubject,
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, authenticationv1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	teammate := newTestTeammate()
	teammate.Status = corev1alpha1.TeammateStatus{}
	teammate.Spec.Owner.Issuer = f.provider.server.URL
	f.kube = fake.NewClientBuilder().WithScheme(scheme).WithObjects(teammate).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if review, ok := obj.(*authenticationv1.TokenReview); ok {
				review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{
					Username: "system:serviceaccount:default:reader", UID: "reader-uid",
				}}
				return nil
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	f.clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		review.Status.Allowed = true
		return true, review, nil
	})
	f.start(t, 1)

	limits.AgentUID, limits.ServiceAccountUID = "agent-uid", "account-uid"
	limits.TeammateScope, limits.Action = f.scope, "reserve"
	claim, err := f.inbox.ReconcileTeammateClaim(t.Context(), limits)
	require.NoError(t, err)
	f.scope.Generation = claim.Generation
	limits.TeammateScope, limits.Action = f.scope, "activate"
	claim, err = f.inbox.ReconcileTeammateClaim(t.Context(), limits)
	require.NoError(t, err)
	require.Equal(t, teammateClaimHeld, claim.State)
	return f
}

func (f *teammateLiveFixture) start(t *testing.T, epoch int64) {
	t.Helper()
	db, err := sqlite.NewDB(f.path)
	require.NoError(t, err)
	backend := sqlite.NewStore(db, f.path)
	f.db, f.inbox = db, backend
	f.scope.Fence = storagev1.ControllerEpochFence{
		Name: storagev1.DefaultControllerEpochName, Epoch: epoch, HolderID: fmt.Sprintf("controller-%d", epoch),
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	f.url = "http://" + listener.Addr().String()

	oidc := f.provider.config()
	oidc.PersonalSignInClaim, oidc.PersonalSignInValue = teammateLiveSignInClaim, teammateLiveSignInValue
	data := testStorageClient(backend)
	server := NewServer(f.kube, nil, ServerConfig{
		WatchNamespace: "default", EnforceNamespaceIsolation: true, Clientset: f.clientset, APIReader: f.kube,
		SessionStore: data, ResultStore: data, PlanStore: data, ArtifactStore: data, ExecutionEventStore: data,
		MemoryStore: data, GatewayEventStore: data,
		OIDC: oidc, MCP: MCPServerConfig{Enabled: true},
		ControllerEpochs: fixedControllerEpochFenceSource{fence: f.scope.Fence},
		Teammates: TeammateAPIConfig{
			Enabled: true, Store: backend,
			OwnerEnrolled: func(issuer, subject string) bool {
				return !f.revoked.Load() && issuer == f.provider.server.URL &&
					(subject == testTeammateSubject || subject == teammateLiveOtherSubject)
			},
		},
	})
	served := make(chan error, 1)
	go func() { served <- server.app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	f.stop = sync.OnceFunc(func() {
		assert.NoError(t, server.app.ShutdownWithTimeout(5*time.Second))
		assert.NoError(t, <-served)
		assert.NoError(t, db.Close())
	})
	t.Cleanup(f.stop)
	f.request(t, http.MethodGet, "/healthz", "", "", nil)

	info, err := backend.Describe(t.Context())
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = backend.AdvanceControllerEpoch(t.Context(), storagev1.AdvanceControllerEpochRequest{
		DatasetID: info.DatasetID, InstallationID: "teammate-installation",
		Epoch: storagev1.ControllerEpoch{
			Name: f.scope.Fence.Name, Epoch: epoch, HolderID: f.scope.Fence.HolderID, Version: epoch,
			RequestDigest: storagev1.CanonicalBytesDigest([]byte(f.scope.Fence.HolderID)), AcquiredAt: now, UpdatedAt: now,
		},
	})
	require.NoError(t, err)
}

func (f *teammateLiveFixture) restart(t *testing.T) {
	t.Helper()
	f.stop()
	f.start(t, f.scope.Fence.Epoch+1)
}

func (f *teammateLiveFixture) token(t *testing.T, subject, signIn string) string {
	t.Helper()
	claims := map[string]any{
		"iss": f.provider.server.URL, "sub": subject, "aud": f.provider.aud, "exp": time.Now().Add(time.Hour).Unix(),
	}
	if signIn != "" {
		claims[teammateLiveSignInClaim] = signIn
	}
	content := mustBase64JSON(t, map[string]any{"alg": "RS256", "typ": "JWT", "kid": f.provider.kid}) + "." + mustBase64JSON(t, claims)
	digest := sha256.Sum256([]byte(content))
	signature, err := rsa.SignPKCS1v15(rand.Reader, f.provider.key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return content + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func (f *teammateLiveFixture) owner(t *testing.T) string {
	t.Helper()
	return f.token(t, testTeammateSubject, teammateLiveSignInValue)
}

func (f *teammateLiveFixture) request(t *testing.T, method, path, token, body string, headers map[string]string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, f.url+path, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := f.http.Do(request)
	require.NoError(t, err)
	defer response.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(data)
}

func (f *teammateLiveFixture) mcp(t *testing.T, token, tool string, args map[string]any) (mcpTestToolResult, string) {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": mcpTeammateArguments(args)}
	status, body := f.request(t, http.MethodPost, mcpEndpointPath, token, mcpBody(t, "tools/call", params), mcpMirroredHeaders("tools/call", params))
	require.Equal(t, http.StatusOK, status, body)
	var envelope struct {
		Result mcpTestToolResult `json:"result"`
		Error  *mcpError         `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &envelope), body)
	require.Nil(t, envelope.Error, body)
	return envelope.Result, body
}

func (f *teammateLiveFixture) cli(token string) *cliclient.Client {
	c := cliclient.NewWithNamespace(f.url, token, "default")
	c.HTTPClient = f.http
	return c
}

func (f *teammateLiveFixture) trySend(ctx context.Context, token, key, text string) (*cliclient.TeammateReceipt, error) {
	return f.cli(token).SendTeammateMessage(ctx, testTeammateName, cliclient.SendTeammateMessageRequest{
		UID: testTeammateUID, Text: text, IdempotencyKey: key,
	})
}

func (f *teammateLiveFixture) send(t *testing.T, token, key, text string) cliclient.TeammateReceipt {
	t.Helper()
	receipt, err := f.trySend(t.Context(), token, key, text)
	require.NoError(t, err)
	return *receipt
}

func (f *teammateLiveFixture) tryList(t *testing.T, token, after string, limit int) (*cliclient.TeammateMessagePage, error) {
	t.Helper()
	return f.cli(token).ListTeammateMessages(t.Context(), testTeammateName, cliclient.ListTeammateMessagesOptions{
		UID: testTeammateUID, After: after, Limit: limit,
	})
}

func (f *teammateLiveFixture) list(t *testing.T, token string) []cliclient.TeammateMessage {
	t.Helper()
	page, err := f.tryList(t, token, "", 0)
	require.NoError(t, err)
	return page.Messages
}

func (f *teammateLiveFixture) advance(
	t *testing.T, action string, turn storagev1.TeammateTurn, change func(*storagev1.TeammateTurnRequest),
) storagev1.TeammateTurn {
	t.Helper()
	request := storagev1.TeammateTurnRequest{
		TeammateScope: f.scope, Action: action, EntryID: turn.EntryID, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
	if change != nil {
		change(&request)
	}
	next, err := f.inbox.AdvanceTeammateTurn(t.Context(), request)
	require.NoError(t, err, action)
	return next
}

func claimTeammateLiveTurn(r *storagev1.TeammateTurnRequest) {
	r.LeaseDuration = 20 * time.Minute
	r.CharterDigest = storagev1.CanonicalBytesDigest([]byte("charter"))
}

func (f *teammateLiveFixture) begin(t *testing.T) (storagev1.TeammateTurn, []storagev1.TeammateMessage) {
	t.Helper()
	claimed := f.advance(t, "claim", storagev1.TeammateTurn{}, claimTeammateLiveTurn)
	bound := f.advance(t, "bind", claimed, func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task-" + r.EntryID })
	running := f.advance(t, "begin", bound, func(r *storagev1.TeammateTurnRequest) {
		r.AttemptID = "attempt-" + r.EntryID
		r.CharterDigest = storagev1.CanonicalBytesDigest([]byte("charter"))
	})
	return running, f.advance(t, "replay", running, nil).Messages
}

func (f *teammateLiveFixture) stage(t *testing.T, running storagev1.TeammateTurn, reply string) storagev1.TeammateTurn {
	t.Helper()
	return f.advance(t, "stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = reply })
}

func (f *teammateLiveFixture) finish(t *testing.T, staged storagev1.TeammateTurn) {
	t.Helper()
	f.advance(t, "finish", staged, func(r *storagev1.TeammateTurnRequest) { r.Outcome = "Succeeded" })
}

func (f *teammateLiveFixture) rows(t *testing.T, query string) [][]string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck
	columns, err := rows.Columns()
	require.NoError(t, err)
	var result [][]string
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		require.NoError(t, rows.Scan(targets...))
		cells := make([]string, len(values))
		for i, value := range values {
			if data, ok := value.([]byte); ok {
				value = string(data)
			}
			cells[i] = fmt.Sprint(value)
		}
		result = append(result, cells)
	}
	require.NoError(t, rows.Err())
	return result
}

func (f *teammateLiveFixture) tablesContaining(t *testing.T, text string) []string {
	t.Helper()
	tables := []string{}
	for _, table := range f.rows(t, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		for _, row := range f.rows(t, `SELECT * FROM "`+table[0]+`"`) {
			if strings.Contains(strings.Join(row, "\x00"), text) {
				tables = append(tables, table[0])
				break
			}
		}
	}
	return tables
}

func teammateLiveTexts(messages []cliclient.TeammateMessage) []string {
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		texts = append(texts, message.Text)
	}
	return texts
}

func teammateReplayTexts(messages []storagev1.TeammateMessage) []string {
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		texts = append(texts, message.Text)
	}
	return texts
}

func requireTeammateStatus(t *testing.T, err error, status int) {
	t.Helper()
	var refused *cliclient.HTTPResponseError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, status, refused.StatusCode)
}

func TestTeammateIntegrationConversationSurvivesRestart(t *testing.T) {
	t.Parallel()
	const question, answer, followUp = "which failures are new", "the canary failed twice", "what changed before it"
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{})
	owner := f.owner(t)
	detail, err := f.cli(owner).GetTeammate(t.Context(), testTeammateName)
	require.NoError(t, err)
	require.Equal(t, testTeammateUID, detail.UID)

	receipt := f.send(t, owner, "key-1", question)
	require.Equal(t, "Queued", receipt.State)
	f.restart(t)
	require.Equal(t, receipt, f.send(t, owner, "key-1", question))

	running, replay := f.begin(t)
	require.Equal(t, receipt.EntryID, running.EntryID)
	require.Equal(t, []string{question}, teammateReplayTexts(replay))
	staged := f.stage(t, running, answer)
	require.Equal(t, []string{"teammate_stages"}, f.tablesContaining(t, answer))
	require.Equal(t, []string{question}, teammateLiveTexts(f.list(t, owner)))
	f.finish(t, staged)
	f.restart(t)

	messages := f.list(t, owner)
	require.Equal(t, []string{question, answer}, teammateLiveTexts(messages))
	require.Equal(t, []string{"user", "assistant"}, []string{messages[0].Role, messages[1].Role})
	require.Equal(t, []string{"message", "reply"}, []string{messages[0].Kind, messages[1].Kind})
	require.Equal(t, []string{receipt.EntryID, receipt.EntryID}, []string{messages[0].EntryID, messages[1].EntryID})
	require.Less(t, messages[0].Order, messages[1].Order)
	require.Equal(t, cliclient.TeammateReceipt{EntryID: receipt.EntryID, State: "Succeeded"}, f.send(t, owner, "key-1", question))
	_, err = f.trySend(t.Context(), owner, "key-1", followUp)
	requireTeammateStatus(t, err, http.StatusConflict)

	f.send(t, owner, "key-2", followUp)
	_, replay = f.begin(t)
	require.Equal(t, []string{question, answer, followUp}, teammateReplayTexts(replay))
	var paged []string
	for after := ""; ; {
		page, err := f.tryList(t, owner, after, 1)
		require.NoError(t, err)
		require.Len(t, page.Messages, 1)
		paged = append(paged, page.Messages[0].Text)
		if after = page.Next; after == "" {
			break
		}
	}
	require.Equal(t, []string{question, answer, followUp}, paged)

	for _, text := range []string{question, answer, followUp} {
		require.Equal(t, []string{teammateLiveMessagesTable}, f.tablesContaining(t, text))
		for _, path := range []string{testTeammatePath, "/api/v1/sessions"} {
			status, body := f.request(t, http.MethodGet, path+"?namespace=default", owner, "", nil)
			require.Equal(t, http.StatusOK, status, body)
			require.NotContains(t, body, text)
		}
	}
}

func TestTeammateIntegrationDeniesEveryoneButTheSignedInOwner(t *testing.T) {
	t.Parallel()
	const question, answer, intrusion = "owner only question", "owner only answer", "text from another caller"
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{})
	owner := f.owner(t)
	f.send(t, owner, "key-1", question)
	running, _ := f.begin(t)
	f.finish(t, f.stage(t, running, answer))

	requireDenied := func(t *testing.T, token string) {
		t.Helper()
		for _, request := range [][3]string{
			{http.MethodGet, testTeammateList, ""},
			{http.MethodPost, teammateLiveMessagesPath, teammateMessageBody(t, testTeammateUID, intrusion, "key-2")},
			{http.MethodPost, teammateLiveMessagesPath, teammateMessageBody(t, testTeammateUID, question, "key-1")},
		} {
			status, body := f.request(t, request[0], request[1], token, request[2], nil)
			require.Equal(t, http.StatusForbidden, status, body)
			require.NotContains(t, body, question)
			require.NotContains(t, body, answer)
		}
		for tool, args := range map[string]map[string]any{
			mcpToolListTeammateMessages: {"uid": testTeammateUID},
			mcpToolSendTeammateMessage:  {"uid": testTeammateUID, "text": intrusion, "idempotencyKey": "key-2"},
		} {
			result, body := f.mcp(t, token, tool, args)
			require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, result), tool)
			require.NotContains(t, body, question)
			require.NotContains(t, body, answer)
		}
	}
	for name, token := range map[string]string{
		"another person":            f.token(t, teammateLiveOtherSubject, teammateLiveSignInValue),
		"owner without personal":    f.token(t, testTeammateSubject, ""),
		"owner with workload claim": f.token(t, testTeammateSubject, "client-credentials"),
		"unenrolled person":         f.token(t, "9999", teammateLiveSignInValue),
	} {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, token)
			for _, request := range [][3]string{
				{http.MethodGet, testTeammatePath, ""},
				{http.MethodPost, testTeammatePath + "/suspend", `{"uid":"` + testTeammateUID + `"}`},
			} {
				status, body := f.request(t, request[0], request[1], token, request[2], nil)
				require.Equal(t, http.StatusForbidden, status, body)
			}
		})
	}
	t.Run("Kubernetes identity", func(t *testing.T) {
		token := "kubernetes-fixture-" + t.Name()
		requireDenied(t, token)
		status, body := f.request(t, http.MethodGet, testTeammatePath, token, "", nil)
		require.Equal(t, http.StatusOK, status, body)
		require.NotContains(t, body, question)
		require.NotContains(t, body, answer)
	})
	t.Run("revoked enrollment", func(t *testing.T) {
		f.revoked.Store(true)
		defer f.revoked.Store(false)
		requireDenied(t, owner)
	})
	require.Empty(t, f.tablesContaining(t, intrusion))
	require.Equal(t, []string{question, answer}, teammateLiveTexts(f.list(t, owner)))
}

func TestTeammateIntegrationConcurrentRetriesAdmitOnce(t *testing.T) {
	t.Parallel()
	const question = "did the retry create a second question"
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{HourlyLimit: 1})
	owner := f.owner(t)
	receipts := make([]*cliclient.TeammateReceipt, 8)
	errs := make([]error, len(receipts))
	var group sync.WaitGroup
	for i := range receipts {
		group.Go(func() { receipts[i], errs[i] = f.trySend(t.Context(), owner, "key-1", question) })
	}
	group.Wait()
	for i := range receipts {
		require.NoError(t, errs[i])
		require.Equal(t, receipts[0], receipts[i])
	}
	require.Equal(t, []string{question}, teammateLiveTexts(f.list(t, owner)))
	_, err := f.trySend(t.Context(), owner, "key-2", "one over the limit")
	requireTeammateStatus(t, err, http.StatusTooManyRequests)

	running, _ := f.begin(t)
	f.finish(t, f.stage(t, running, "no"))
	request := storagev1.TeammateTurnRequest{TeammateScope: f.scope, Action: "claim"}
	claimTeammateLiveTurn(&request)
	_, err = f.inbox.AdvanceTeammateTurn(t.Context(), request)
	require.ErrorIs(t, err, storagev1.ErrNotFound)
}

func TestTeammateIntegrationMCPSharesTheConversation(t *testing.T) {
	t.Parallel()
	const question, answer = "is the deployment healthy", "every check passed"
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{})
	owner := f.owner(t)
	status, body := f.mcp(t, owner, mcpToolGetTeammate, nil)
	require.False(t, status.IsError, body)
	require.Equal(t, testTeammateUID, status.StructuredContent["uid"])

	message := map[string]any{"uid": testTeammateUID, "text": question, "idempotencyKey": "key-1"}
	sent, body := f.mcp(t, owner, mcpToolSendTeammateMessage, message)
	require.False(t, sent.IsError, body)
	require.Equal(t, sent.StructuredContent["entryID"], f.send(t, owner, "key-1", question).EntryID)
	message["text"] = "a different question"
	conflict, _ := f.mcp(t, owner, mcpToolSendTeammateMessage, message)
	require.Equal(t, float64(http.StatusConflict), mcpErrorStatus(t, conflict))

	running, _ := f.begin(t)
	f.finish(t, f.stage(t, running, answer))
	listed, body := f.mcp(t, owner, mcpToolListTeammateMessages, map[string]any{"uid": testTeammateUID})
	require.False(t, listed.IsError, body)
	items, ok := listed.StructuredContent["messages"].([]any)
	require.True(t, ok, body)
	texts := make([]any, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		require.True(t, ok, body)
		require.Equal(t, sent.StructuredContent["entryID"], entry["entryID"])
		texts = append(texts, entry["text"])
	}
	require.Equal(t, []any{question, answer}, texts)
}

func TestTeammateIntegrationRotationKeepsReceiptsAndDropsText(t *testing.T) {
	t.Parallel()
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 1})
	owner := f.owner(t)
	exchange := func(name string) (cliclient.TeammateReceipt, storagev1.TeammateTurn, []storagev1.TeammateMessage) {
		receipt := f.send(t, owner, "key-"+name, "question "+name)
		running, replay := f.begin(t)
		f.finish(t, f.stage(t, running, "answer "+name))
		return receipt, running, replay
	}
	first, turn, _ := exchange("one")
	require.Equal(t, int64(1), turn.Epoch)
	cursor := f.list(t, owner)[0].ID
	second, turn, _ := exchange("two")
	require.Equal(t, int64(2), turn.Epoch)
	_, err := f.tryList(t, owner, cursor, 0)
	require.NoError(t, err)

	_, turn, replay := exchange("three")
	require.Equal(t, int64(3), turn.Epoch)
	require.Len(t, replay, 2)
	require.Equal(t, "journal", replay[0].Kind)
	require.Contains(t, replay[0].Text, second.EntryID)
	require.NotContains(t, replay[0].Text, "question")
	require.Equal(t, "question three", replay[1].Text)

	f.restart(t)
	_, err = f.tryList(t, owner, cursor, 0)
	requireTeammateStatus(t, err, http.StatusGone)
	require.Equal(t, []string{"question two", "answer two", "question three", "answer three"}, teammateLiveTexts(f.list(t, owner)))
	for _, expired := range []string{"question one", "answer one"} {
		require.Empty(t, f.tablesContaining(t, expired))
	}
	require.Equal(t, cliclient.TeammateReceipt{EntryID: first.EntryID, State: "Succeeded"}, f.send(t, owner, "key-one", "question one"))
	_, err = f.trySend(t.Context(), owner, "key-one", "question changed")
	requireTeammateStatus(t, err, http.StatusConflict)
}

func askTeammateLocalModel(ctx context.Context, baseURL, model string, messages []storagev1.TeammateMessage) (string, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || !isLoopbackHostname(endpoint.Hostname()) ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return "", errors.New("the model URL must be a loopback HTTP URL without credentials or a query")
	}
	if len(messages) != 1 || messages[0].Text != teammateLocalPrompt {
		return "", errors.New("only the synthetic message may be sent to the model")
	}
	payload, err := json.Marshal(map[string]any{
		"model": model, "stream": false, "temperature": 0, "max_tokens": 1024,
		"messages": []map[string]string{{"role": messages[0].Role, "content": messages[0].Text}},
	})
	if err != nil {
		return "", errors.New("the model request could not be encoded")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.JoinPath("chat", "completions").String(), bytes.NewReader(payload))
	if err != nil {
		return "", errors.New("the model request could not be created")
	}
	request.Header.Set("Content-Type", "application/json")
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil || !target.Addr().Unmap().IsLoopback() {
			return errors.New("the model address is not loopback")
		}
		return nil
	}}
	httpClient := &http.Client{
		Timeout:       5 * time.Minute,
		Transport:     &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", errors.New("the local model did not answer")
	}
	defer response.Body.Close() //nolint:errcheck
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the local model returned HTTP %d", response.StatusCode)
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, teammateLocalReplyLimit)).Decode(&completion); err != nil || len(completion.Choices) == 0 {
		return "", errors.New("the local model returned an unusable response")
	}
	reply := strings.TrimSpace(completion.Choices[0].Message.Content)
	if reply == "" {
		return "", errors.New("the local model returned an empty reply")
	}
	return reply, nil
}

func requireTeammateLocalRoundtrip(t *testing.T, baseURL, model string) {
	t.Helper()
	f := newTeammateLiveFixture(t, storagev1.TeammateClaimRequest{})
	owner := f.owner(t)
	f.send(t, owner, "synthetic-key", teammateLocalPrompt)
	running, replay := f.begin(t)
	reply, err := askTeammateLocalModel(t.Context(), baseURL, model, replay)
	require.NoError(t, err)
	require.True(t, strings.Contains(strings.ToUpper(reply), teammateLocalCodeWord), "the reply does not show that the model received the prompt")
	require.True(t, redact.SensitiveText(reply) == reply && !security.LooksLikeSecret(reply), "the reply did not pass the reply check")
	f.finish(t, f.stage(t, running, reply))

	messages := f.list(t, owner)
	require.True(t, len(messages) == 2 && messages[0].Text == teammateLocalPrompt && messages[1].Text == reply && messages[1].Role == "assistant",
		"the owner did not read back the exact prompt and reply")
	other := f.token(t, teammateLiveOtherSubject, teammateLiveSignInValue)
	for _, request := range [][3]string{
		{http.MethodGet, testTeammateList, ""},
		{http.MethodPost, teammateLiveMessagesPath, teammateMessageBody(t, testTeammateUID, teammateLocalPrompt, "synthetic-key")},
	} {
		status, body := f.request(t, request[0], request[1], other, request[2], nil)
		require.Equal(t, http.StatusForbidden, status)
		require.False(t, strings.Contains(body, teammateLocalPrompt) || strings.Contains(body, reply), "another person received private text")
	}
	for _, text := range []string{teammateLocalPrompt, reply} {
		require.Equal(t, []string{teammateLiveMessagesTable}, f.tablesContaining(t, text))
	}
}

func TestTeammateIntegrationLocalModel(t *testing.T) {
	baseURL, model := os.Getenv(teammateLocalURLEnv), os.Getenv(teammateLocalModelEnv)
	if baseURL == "" || model == "" {
		t.Skipf("set %s and %s to an OpenAI-compatible model served on this machine", teammateLocalURLEnv, teammateLocalModelEnv)
	}
	requireTeammateLocalRoundtrip(t, baseURL, model)
}

func TestTeammateIntegrationLocalModelHarness(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Model    string              `json:"model"`
			Messages []map[string]string `json:"messages"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Equal(t, "synthetic-model", request.Model)
		assert.Equal(t, []map[string]string{{"role": "user", "content": teammateLocalPrompt}}, request.Messages)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"`+teammateLocalCodeWord+`"}}]}`)
	}))
	t.Cleanup(model.Close)
	requireTeammateLocalRoundtrip(t, model.URL+"/v1", "synthetic-model")
	require.Equal(t, int64(1), calls.Load())

	synthetic := []storagev1.TeammateMessage{{Role: "user", Text: teammateLocalPrompt}}
	for _, refused := range []string{
		"", "file:///v1", "https://models.example.org/v1", "http://192.0.2.1:11434/v1",
		strings.Replace(model.URL, "http://", "http://user@", 1) + "/v1", model.URL + "/v1?key=value",
	} {
		_, err := askTeammateLocalModel(t.Context(), refused, "synthetic-model", synthetic)
		require.ErrorContains(t, err, "loopback")
	}
	_, err := askTeammateLocalModel(t.Context(), model.URL+"/v1", "synthetic-model", []storagev1.TeammateMessage{{Role: "user", Text: "other text"}})
	require.ErrorContains(t, err, "only the synthetic message")
	redirect := httptest.NewServer(http.RedirectHandler(model.URL+"/v1/chat/completions", http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	_, err = askTeammateLocalModel(t.Context(), redirect.URL+"/v1", "synthetic-model", synthetic)
	require.ErrorContains(t, err, "HTTP 307")
	require.Equal(t, int64(1), calls.Load())
}
