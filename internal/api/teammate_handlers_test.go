package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

const (
	testTeammateName    = "installation"
	testTeammateUID     = "teammate-uid"
	testTeammateIssuer  = "https://login.example.org"
	testTeammateSubject = "4127"
	testTeammateText    = "private-question-about-the-deployment"
	testTeammatePath    = "/api/v1/teammates/" + testTeammateName
	testTeammateList    = testTeammatePath + "/messages?uid=" + testTeammateUID
	testTeammateStatus  = `{"name":"installation","namespace":"default","uid":"teammate-uid","status":` +
		`{"claimGeneration":7,"stopGeneration":2,"epoch":4,"observedGeneration":5,"queued":6,"activeEntryID":"entry-9",` +
		`"agentUID":"agent-uid","serviceAccountUID":"account-uid","lastWakeTime":"2026-12-13T09:00:00Z","conditions":[]}}`
	testTeammateEmptyStatus = `{"name":"installation","namespace":"default","uid":"teammate-uid","status":` +
		`{"claimGeneration":0,"stopGeneration":0,"epoch":0,"observedGeneration":0,"queued":0,"conditions":[]}}`
)

type fakeTeammateInbox struct {
	claim     storagev1.TeammateClaim
	receipt   storagev1.TeammateReceipt
	page      storagev1.TeammatePage
	claimErr  error
	admitErr  error
	listErr   error
	claims    []storagev1.TeammateClaimRequest
	inputs    []storagev1.TeammateInput
	pages     []storagev1.TeammatePageRequest
	deadlines []time.Time
}

func (s *fakeTeammateInbox) observe(ctx context.Context) {
	deadline, _ := ctx.Deadline()
	s.deadlines = append(s.deadlines, deadline)
}

func (s *fakeTeammateInbox) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	s.observe(ctx)
	s.claims = append(s.claims, request)
	return s.claim, s.claimErr
}

func (s *fakeTeammateInbox) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	s.observe(ctx)
	s.inputs = append(s.inputs, input)
	return s.receipt, s.admitErr
}

func (s *fakeTeammateInbox) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	s.observe(ctx)
	s.pages = append(s.pages, request)
	return s.page, s.listErr
}

func (s *fakeTeammateInbox) AdvanceTeammateTurn(context.Context, storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	return storagev1.TeammateTurn{}, errors.New("the API must not advance turns")
}

func newTestTeammateInbox() *fakeTeammateInbox {
	return &fakeTeammateInbox{
		claim:   storagev1.TeammateClaim{UID: testTeammateUID, State: "Held", Generation: 7, Epoch: 5, StopGeneration: 2},
		receipt: storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"},
	}
}

func newTestTeammate() *corev1alpha1.Teammate {
	teammate := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{
		Name: testTeammateName, Namespace: "default", UID: testTeammateUID, Finalizers: []string{"example.com/hold"},
	}}
	teammate.Spec.Owner.Issuer = testTeammateIssuer
	teammate.Spec.Owner.Subject = testTeammateSubject
	teammate.Spec.Owner.Username = "alex"
	lastWake := metav1.NewTime(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	teammate.Status = corev1alpha1.TeammateStatus{
		ObservedGeneration: 5, ClaimGeneration: 7, StopGeneration: 2, Epoch: 4, Queued: 6,
		TeammateUID: testTeammateUID, AgentUID: "agent-uid", ServiceAccountUID: "account-uid",
		ActiveEntryID: "entry-9", LastWakeTime: &lastWake,
	}
	return teammate
}

type teammateAPIFixture struct {
	app      *fiber.App
	api      *teammateAPI
	inbox    *fakeTeammateInbox
	live     client.WithWatch
	user     *UserInfo
	personal bool
	enrolled bool
	reads    int
	patches  []string
	onPatch  func() error
}

func newTeammateAPIFixture(t *testing.T) *teammateAPIFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	f := &teammateAPIFixture{
		inbox: newTestTeammateInbox(), personal: true, enrolled: true,
		user: &UserInfo{AuthType: AuthTypeOIDC, Issuer: testTeammateIssuer, Subject: testTeammateSubject, Namespace: "default"},
		live: fake.NewClientBuilder().WithScheme(scheme).WithObjects(newTestTeammate()).Build(),
	}
	reader := interceptor.NewClient(f.live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			f.reads++
			return c.Get(ctx, key, obj, opts...)
		},
	})
	writer := interceptor.NewClient(f.live, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the cached client must not be read")
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			f.patches = append(f.patches, string(data))
			if f.onPatch != nil {
				if err := f.onPatch(); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	f.api = newTeammateAPI(NewHandlers(HandlersConfig{WatchNamespace: "default", EnforceNamespaceIsolation: true}), writer, ServerConfig{
		APIReader: reader, ControllerEpochs: publisherEpochSourceForTest(),
		Teammates: TeammateAPIConfig{
			Enabled: true, Store: f.inbox,
			OwnerEnrolled: func(issuer, subject string) bool { return f.enrolled && issuer != "" && subject != "" },
		},
	})
	f.api.verifyOwner = func(c fiber.Ctx) (string, string, bool) {
		ui := GetUserInfo(c)
		return ui.Issuer, ui.Subject, f.personal
	}
	f.app = fiber.New(fiber.Config{ErrorHandler: customErrorHandler, StreamRequestBody: true})
	f.app.Use(drainUnreadRequestBody)
	f.app.Use(func(c fiber.Ctx) error {
		if f.user != nil {
			c.Locals(UserInfoContextKey, f.user)
		}
		return c.Next()
	})
	f.app.Get("/api/v1/teammates/:name", f.api.Get)
	f.app.Post("/api/v1/teammates/:name/suspend", f.api.Suspend)
	f.app.Post("/api/v1/teammates/:name/resume", f.api.Resume)
	f.app.Get("/api/v1/teammates/:name/messages", f.api.ListMessages)
	f.app.Post("/api/v1/teammates/:name/messages", f.api.SendMessage)
	return f
}

func (f *teammateAPIFixture) request(t *testing.T, method, path, body string) (int, string, http.Header) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := f.app.Test(request, fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer response.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(data), response.Header
}

func (f *teammateAPIFixture) current(t *testing.T) *corev1alpha1.Teammate {
	t.Helper()
	teammate := &corev1alpha1.Teammate{}
	require.NoError(t, f.live.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: testTeammateName}, teammate))
	return teammate
}

func (f *teammateAPIFixture) replace(t *testing.T, uid types.UID) {
	t.Helper()
	current := f.current(t)
	current.Finalizers = nil
	require.NoError(t, f.live.Update(t.Context(), current))
	require.NoError(t, f.live.Delete(t.Context(), current))
	replacement := newTestTeammate()
	replacement.UID = uid
	require.NoError(t, f.live.Create(t.Context(), replacement))
}

func (f *teammateAPIFixture) requireInboxUntouched(t *testing.T) {
	t.Helper()
	require.Empty(t, f.inbox.claims)
	require.Empty(t, f.inbox.inputs)
	require.Empty(t, f.inbox.pages)
}

func teammateMessageBody(t *testing.T, uid, text, key string) string {
	t.Helper()
	data, err := json.Marshal(map[string]string{"uid": uid, "text": text, "idempotencyKey": key})
	require.NoError(t, err)
	return string(data)
}

func TestTeammateSendUsesTheClaimGenerationAndCurrentFence(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	before := time.Now()
	status, body, header := f.request(t, http.MethodPost, testTeammatePath+"/messages?namespace=default",
		teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1"))
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, `{"entryID":"entry-1","state":"Queued"}`, body)
	require.Equal(t, "no-store", header.Get("Cache-Control"))
	require.Equal(t, []storagev1.TeammateClaimRequest{{
		TeammateScope: storagev1.TeammateScope{Namespace: "default", UID: testTeammateUID}, Action: "inspect",
	}}, f.inbox.claims)
	fence, err := publisherEpochSourceForTest().CurrentFence(t.Context())
	require.NoError(t, err)
	require.Equal(t, []storagev1.TeammateInput{{
		TeammateScope: storagev1.TeammateScope{
			Namespace: "default", UID: testTeammateUID, Issuer: testTeammateIssuer, Subject: testTeammateSubject,
			Generation: 7, Fence: fence,
		},
		Kind: "message", Key: "key-1", Text: testTeammateText,
	}}, f.inbox.inputs)
	require.Len(t, f.inbox.deadlines, 2)
	for _, deadline := range f.inbox.deadlines {
		require.True(t, deadline.After(before))
		require.False(t, deadline.After(time.Now().Add(teammateAPITimeout)))
	}
}

func TestTeammateListPagesInOrder(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	created := time.Date(2026, 12, 13, 9, 12, 0, 0, time.UTC)
	f.inbox.page = storagev1.TeammatePage{Next: "message-2", Messages: []storagev1.TeammateMessage{{
		ID: "message-2", EntryID: "entry-1", Order: 2, Epoch: 1, Kind: "message", Role: "user", Text: testTeammateText, CreatedAt: created,
	}}}
	status, body, header := f.request(t, http.MethodGet, testTeammateList+"&after=message-1&limit=2", "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, `{"messages":[{"id":"message-2","entryID":"entry-1","order":2,"epoch":1,"kind":"message","role":"user",`+
		`"text":"`+testTeammateText+`","createdAt":"2026-12-13T09:12:00Z"}],"next":"message-2"}`, body)
	require.Equal(t, "no-store", header.Get("Cache-Control"))
	require.Equal(t, []storagev1.TeammatePageRequest{{
		TeammateScope: storagev1.TeammateScope{
			Namespace: "default", UID: testTeammateUID, Issuer: testTeammateIssuer, Subject: testTeammateSubject, Generation: 7,
		},
		After: "message-1", Limit: 2,
	}}, f.inbox.pages)

	f.inbox.page = storagev1.TeammatePage{}
	status, body, _ = f.request(t, http.MethodGet, testTeammateList, "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, `{"messages":[],"next":""}`, body)
	require.Equal(t, teammateDefaultPageSize, f.inbox.pages[1].Limit)
}

func TestTeammateAccessRequiresTheEnrolledPersonalOwner(t *testing.T) {
	t.Parallel()
	matching := UserInfo{Issuer: testTeammateIssuer, Subject: testTeammateSubject, Namespace: "default"}
	as := func(mutate func(*UserInfo)) *UserInfo {
		ui := matching
		ui.AuthType = AuthTypeOIDC
		mutate(&ui)
		return &ui
	}
	for name, tc := range map[string]struct {
		user         *UserInfo
		notPersonal  bool
		revoked      bool
		reads        int
		messagesOnly bool
	}{
		"no identity":          {},
		"no personal sign-in":  {user: as(func(*UserInfo) {}), notPersonal: true},
		"enrollment revoked":   {user: as(func(*UserInfo) {}), revoked: true},
		"another subject":      {user: as(func(ui *UserInfo) { ui.Subject = "9999" }), reads: 1},
		"another issuer":       {user: as(func(ui *UserInfo) { ui.Issuer = "https://other.example.org" }), reads: 1},
		"empty subject":        {user: as(func(ui *UserInfo) { ui.Subject = "" })},
		"context token":        {user: as(func(ui *UserInfo) { ui.AuthType = AuthTypeContextToken; ui.ContextToken = &ContextToken{} })},
		"carried token":        {user: as(func(ui *UserInfo) { ui.ContextToken = &ContextToken{} })},
		"Kubernetes identity":  {user: as(func(ui *UserInfo) { ui.AuthType = AuthTypeTokenReview }), messagesOnly: true},
		"another namespace":    {user: as(func(ui *UserInfo) { ui.Namespace = "other" })},
		"namespace-less owner": {user: as(func(ui *UserInfo) { ui.Namespace = "" })},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateAPIFixture(t)
			f.user, f.personal, f.enrolled = tc.user, !tc.notPersonal, !tc.revoked
			requests := [][3]string{
				{http.MethodPost, testTeammatePath + "/messages", teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1")},
				{http.MethodPost, testTeammatePath + "/messages", `{"not":"parsed ` + testTeammateText},
				{http.MethodGet, testTeammateList, ""},
			}
			if !tc.messagesOnly {
				requests = append(requests,
					[3]string{http.MethodGet, testTeammatePath, ""},
					[3]string{http.MethodPost, testTeammatePath + "/suspend", `{"uid":"` + testTeammateUID + `"}`},
					[3]string{http.MethodPost, testTeammatePath + "/resume", `{"uid":"` + testTeammateUID + `"}`})
			}
			for _, request := range requests {
				f.reads = 0
				status, body, _ := f.request(t, request[0], request[1], request[2])
				require.Equal(t, http.StatusForbidden, status, "%s %s: %s", request[0], request[1], body)
				require.NotContains(t, body, testTeammateText)
				require.Equal(t, tc.reads, f.reads)
			}
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateStatusShowsOnlyOperationalFields(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	status, body, _ := f.request(t, http.MethodGet, testTeammatePath, "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, testTeammateStatus, body)

	f.user = &UserInfo{AuthType: AuthTypeTokenReview, Username: "system:serviceaccount:default:viewer", Namespace: "default"}
	f.personal, f.enrolled = false, false
	status, body, _ = f.request(t, http.MethodGet, testTeammatePath, "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, testTeammateStatus, body)
	f.requireInboxUntouched(t)

	status, body, _ = f.request(t, http.MethodGet, "/api/v1/teammates/absent", "")
	require.Equal(t, http.StatusNotFound, status, body)
	status, body, _ = f.request(t, http.MethodGet, "/api/v1/teammates/Not_A_Name", "")
	require.Equal(t, http.StatusBadRequest, status, body)
}

func TestTeammateStatusBeforeTheFirstReconcile(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	current := f.current(t)
	current.Status = corev1alpha1.TeammateStatus{}
	require.NoError(t, f.live.Update(t.Context(), current))
	status, body, _ := f.request(t, http.MethodGet, testTeammatePath, "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, testTeammateEmptyStatus, body)
	f.requireInboxUntouched(t)
}

func TestTeammateStatusMatchesThroughMCP(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		clear bool
		want  string
	}{
		"reconciled":                 {want: testTeammateStatus},
		"before the first reconcile": {clear: true, want: testTeammateEmptyStatus},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMCPTeammateFixture(t)
			if tc.clear {
				current := &corev1alpha1.Teammate{}
				require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: testTeammateName}, current))
				current.Status = corev1alpha1.TeammateStatus{}
				require.NoError(t, f.kube.Update(t.Context(), current))
			}
			result := f.call(t, testTeammateSubject, mcpToolGetTeammate, mcpTeammateArguments(nil))
			require.False(t, result.IsError, result.Content)
			structured, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(structured))
			require.Empty(t, f.inbox.claims)
			require.Empty(t, f.inbox.pages)
		})
	}
}

func TestTeammateSuspendChangesOnlySuspend(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	control := `{"uid":"` + testTeammateUID + `"}`
	status, body, _ := f.request(t, http.MethodPost, testTeammatePath+"/suspend", control)
	require.Equal(t, http.StatusOK, status, body)
	require.True(t, f.current(t).Spec.Suspend)
	require.Len(t, f.patches, 1)
	var patch map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(f.patches[0]), &patch))
	require.Equal(t, map[string]any{"suspend": true}, patch["spec"])
	require.Equal(t, testTeammateUID, patch["metadata"]["uid"])
	require.NotEmpty(t, patch["metadata"]["resourceVersion"])
	require.Len(t, patch, 2)
	require.Len(t, patch["metadata"], 2)

	status, body, _ = f.request(t, http.MethodPost, testTeammatePath+"/suspend", control)
	require.Equal(t, http.StatusOK, status, body)
	require.Len(t, f.patches, 1, "a repeated request writes nothing")

	f.user = &UserInfo{AuthType: AuthTypeTokenReview, Username: "system:serviceaccount:default:admin", Namespace: "default"}
	f.enrolled = false
	status, body, _ = f.request(t, http.MethodPost, testTeammatePath+"/resume", control)
	require.Equal(t, http.StatusOK, status, body)
	require.False(t, f.current(t).Spec.Suspend)
	f.requireInboxUntouched(t)
}

func TestTeammateSuspendNeverCrossesAReplacement(t *testing.T) {
	t.Parallel()
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "core.orka.ai", Resource: "teammates"}, testTeammateName, errors.New("stale"))
	control := `{"uid":"` + testTeammateUID + `"}`

	t.Run("an ordinary conflict is retried", func(t *testing.T) {
		t.Parallel()
		f := newTeammateAPIFixture(t)
		f.onPatch = func() error {
			f.onPatch = nil
			return conflict
		}
		status, body, _ := f.request(t, http.MethodPost, testTeammatePath+"/suspend", control)
		require.Equal(t, http.StatusOK, status, body)
		require.Len(t, f.patches, 2)
		require.True(t, f.current(t).Spec.Suspend)
	})

	t.Run("a replacement during the write is refused", func(t *testing.T) {
		t.Parallel()
		f := newTeammateAPIFixture(t)
		f.onPatch = func() error {
			f.onPatch = nil
			f.replace(t, "replacement-uid")
			return conflict
		}
		status, body, _ := f.request(t, http.MethodPost, testTeammatePath+"/suspend", control)
		require.Equal(t, http.StatusConflict, status, body)
		require.Len(t, f.patches, 1)
		require.False(t, f.current(t).Spec.Suspend)
	})
}

func TestTeammateRequestsRequireTheLiveUID(t *testing.T) {
	t.Parallel()
	requests := func(t *testing.T, uid string) [][3]string {
		return [][3]string{
			{http.MethodPost, testTeammatePath + "/messages", teammateMessageBody(t, uid, testTeammateText, "key-1")},
			{http.MethodGet, testTeammatePath + "/messages?uid=" + uid, ""},
			{http.MethodPost, testTeammatePath + "/suspend", `{"uid":"` + uid + `"}`},
			{http.MethodPost, testTeammatePath + "/resume", `{"uid":"` + uid + `"}`},
		}
	}
	for name, tc := range map[string]struct {
		uid     string
		status  int
		prepare func(*testing.T, *teammateAPIFixture)
	}{
		"missing":  {"", http.StatusBadRequest, nil},
		"replaced": {testTeammateUID, http.StatusConflict, func(t *testing.T, f *teammateAPIFixture) { f.replace(t, "replacement-uid") }},
		"deleting": {testTeammateUID, http.StatusConflict, func(t *testing.T, f *teammateAPIFixture) {
			require.NoError(t, f.live.Delete(t.Context(), f.current(t)))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateAPIFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			for _, request := range requests(t, tc.uid) {
				status, body, _ := f.request(t, request[0], request[1], request[2])
				require.Equal(t, tc.status, status, "%s %s: %s", request[0], request[1], body)
				require.NotContains(t, body, testTeammateText)
			}
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateInboxRequiresAnActiveClaimAndFence(t *testing.T) {
	t.Parallel()
	send := func(t *testing.T, f *teammateAPIFixture) (int, string) {
		status, body, _ := f.request(t, http.MethodPost, testTeammatePath+"/messages",
			teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1"))
		return status, body
	}
	list := func(t *testing.T, f *teammateAPIFixture) (int, string) {
		status, body, _ := f.request(t, http.MethodGet, testTeammateList, "")
		return status, body
	}
	for name, tc := range map[string]struct {
		prepare func(*teammateAPIFixture)
		send    int
		list    int
	}{
		"suspended":         {func(f *teammateAPIFixture) { f.inbox.claim.State = "Suspended" }, http.StatusOK, http.StatusOK},
		"pending":           {func(f *teammateAPIFixture) { f.inbox.claim.State = "Pending" }, http.StatusConflict, http.StatusConflict},
		"retiring":          {func(f *teammateAPIFixture) { f.inbox.claim.State = "Retiring" }, http.StatusConflict, http.StatusConflict},
		"older epoch":       {func(f *teammateAPIFixture) { f.inbox.claim.Epoch = 3 }, http.StatusConflict, http.StatusConflict},
		"older stop":        {func(f *teammateAPIFixture) { f.inbox.claim.StopGeneration = 1 }, http.StatusConflict, http.StatusConflict},
		"replacement claim": {func(f *teammateAPIFixture) { f.inbox.claim.Generation = 8 }, http.StatusConflict, http.StatusConflict},
		"no generation": {func(f *teammateAPIFixture) { f.inbox.claim.Generation = 0 },
			http.StatusConflict, http.StatusConflict},
		"no claim": {func(f *teammateAPIFixture) { f.inbox.claimErr = storagev1.ErrNotFound },
			http.StatusConflict, http.StatusConflict},
		"inbox unavailable": {func(f *teammateAPIFixture) { f.inbox.claimErr = storagev1.ErrUnavailable },
			http.StatusServiceUnavailable, http.StatusServiceUnavailable},
		"inbox unsupported": {func(f *teammateAPIFixture) { f.api.config.Store = nil },
			http.StatusNotImplemented, http.StatusNotImplemented},
		"no live reader": {func(f *teammateAPIFixture) { f.api.reader = nil },
			http.StatusServiceUnavailable, http.StatusServiceUnavailable},
		"no epoch source": {func(f *teammateAPIFixture) { f.api.epochs = nil },
			http.StatusServiceUnavailable, http.StatusOK},
		"epoch unreadable": {func(f *teammateAPIFixture) {
			f.api.epochs = fixedControllerEpochFenceSource{err: errors.New("lease unavailable")}
		}, http.StatusServiceUnavailable, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateAPIFixture(t)
			tc.prepare(f)
			status, body := send(t, f)
			require.Equal(t, tc.send, status, body)
			require.Equal(t, tc.send == http.StatusOK, len(f.inbox.inputs) == 1)
			status, body = list(t, f)
			require.Equal(t, tc.list, status, body)
			require.Equal(t, tc.list == http.StatusOK, len(f.inbox.pages) == 1)
		})
	}
}

func TestTeammateStorageErrorsAreMappedWithoutPrivateText(t *testing.T) {
	previousLog := log
	var logs bytes.Buffer
	log = zap.New(zap.WriteTo(&logs))
	t.Cleanup(func() { log = previousLog })
	for name, tc := range map[string]struct {
		err    error
		status int
		hint   string
	}{
		"outcome unknown":  {storagev1.ErrOutcomeUnknown, http.StatusServiceUnavailable, "idempotencyKey"},
		"deadline":         {context.DeadlineExceeded, http.StatusServiceUnavailable, "retry"},
		"unavailable":      {storagev1.ErrUnavailable, http.StatusServiceUnavailable, "retry"},
		"not ready":        {storagev1.ErrNotReady, http.StatusServiceUnavailable, "retry"},
		"fenced":           {storagev1.ErrFenced, http.StatusServiceUnavailable, "retry"},
		"framed limit":     {storagev1.ErrTeammateInputTooLarge, http.StatusRequestEntityTooLarge, "128 KiB"},
		"too large":        {storagev1.ErrTooLarge, http.StatusRequestEntityTooLarge, "128 KiB"},
		"cursor expired":   {storagev1.ErrTeammateCursorExpired, http.StatusGone, "omit after"},
		"key reused":       {storagev1.ErrDuplicateMismatch, http.StatusConflict, "different text"},
		"capacity":         {storagev1.ErrCapacity, http.StatusTooManyRequests, "limit"},
		"invalid":          {storagev1.ErrValidation, http.StatusBadRequest, "invalid"},
		"claim changed":    {storagev1.ErrConflict, http.StatusConflict, "not active"},
		"claim gone":       {storagev1.ErrNotFound, http.StatusConflict, "not active"},
		"family undefined": {wire.UnservedFamilyError{Family: "teammateInbox"}, http.StatusNotImplemented, "teammateInbox"},
		"unclassified":     {errors.New("backend failure"), http.StatusInternalServerError, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeammateAPIFixture(t)
			failure := fmt.Errorf("%w: %s", tc.err, testTeammateText)
			f.inbox.admitErr, f.inbox.listErr = failure, failure
			for _, request := range [][3]string{
				{http.MethodPost, testTeammatePath + "/messages", teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1")},
				{http.MethodGet, testTeammateList, ""},
			} {
				status, body, header := f.request(t, request[0], request[1], request[2])
				require.Equal(t, tc.status, status, body)
				require.Contains(t, body, tc.hint)
				require.NotContains(t, body, testTeammateText)
				if status == http.StatusServiceUnavailable {
					require.NotEmpty(t, header.Get("Retry-After"))
				}
			}
		})
	}
	require.Contains(t, logs.String(), "Teammate inbox request failed")
	require.NotContains(t, logs.String(), testTeammateText)
}

func TestTeammateMessageValidation(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("é", teammateMessageTextLimit/2)
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"multibyte at the limit": {teammateMessageBody(t, testTeammateUID, exact, "key-1"), http.StatusOK},
		"one byte over":          {teammateMessageBody(t, testTeammateUID, exact+"x", "key-1"), http.StatusRequestEntityTooLarge},
		"oversized body":         {teammateMessageBody(t, testTeammateUID, strings.Repeat("x", teammateMessageBodyLimit), "key-1"), http.StatusRequestEntityTooLarge},
		"blank text":             {teammateMessageBody(t, testTeammateUID, " \n", "key-1"), http.StatusBadRequest},
		"no key":                 {teammateMessageBody(t, testTeammateUID, "hello", ""), http.StatusBadRequest},
		"long key":               {teammateMessageBody(t, testTeammateUID, "hello", strings.Repeat("k", teammateIdempotencyKeyLimit+1)), http.StatusBadRequest},
		"control character key":  {teammateMessageBody(t, testTeammateUID, "hello", "a\nb"), http.StatusBadRequest},
		"unknown field":          {`{"uid":"teammate-uid","text":"hello","idempotencyKey":"k","subject":"4127"}`, http.StatusBadRequest},
		"trailing object":        {teammateMessageBody(t, testTeammateUID, "hello", "k") + `{}`, http.StatusBadRequest},
		"invalid UTF-8":          {"{\"uid\":\"teammate-uid\",\"text\":\"\xff\",\"idempotencyKey\":\"k\"}", http.StatusBadRequest},
		"empty body":             {"", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateAPIFixture(t)
			status, body, _ := f.request(t, http.MethodPost, testTeammatePath+"/messages", tc.body)
			require.Equal(t, tc.status, status, body)
			require.Equal(t, tc.status == http.StatusOK, len(f.inbox.inputs) == 1)
		})
	}

	f := newTeammateAPIFixture(t)
	for _, query := range []string{"limit=0", "limit=101", "limit=x", "after=a%0Ab", "after=" + strings.Repeat("a", teammateCursorLimit+1)} {
		status, body, _ := f.request(t, http.MethodGet, testTeammateList+"&"+query, "")
		require.Equal(t, http.StatusBadRequest, status, "%s: %s", query, body)
	}
	f.requireInboxUntouched(t)
}

func TestTeammateRoutesCloseWhenDisabled(t *testing.T) {
	t.Parallel()
	f := newTeammateAPIFixture(t)
	f.api.config.Enabled = false
	for _, request := range [][3]string{
		{http.MethodGet, testTeammatePath, ""},
		{http.MethodPost, testTeammatePath + "/suspend", `{"uid":"` + testTeammateUID + `"}`},
		{http.MethodPost, testTeammatePath + "/resume", `{"uid":"` + testTeammateUID + `"}`},
		{http.MethodGet, testTeammateList, ""},
		{http.MethodPost, testTeammatePath + "/messages", teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1")},
	} {
		status, body, _ := f.request(t, request[0], request[1], request[2])
		require.Equal(t, http.StatusNotImplemented, status, body)
	}
	require.Zero(t, f.reads)
	require.Empty(t, f.patches)
	f.requireInboxUntouched(t)
}

type teammateTurnLookup struct {
	*fakeTeammateInbox
	linked storagev1.TeammateTurn
}

func (s *teammateTurnLookup) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	if request.Action != "inspect" || request.Generation != s.claim.Generation || request.UID != s.claim.UID || request.Subject != testTeammateSubject || request.Issuer != testTeammateIssuer {
		return storagev1.TeammateTurn{}, storagev1.ErrConflict
	}
	return s.linked, nil
}
func TestTeammateTurnVerifierRequiresLiveLink(t *testing.T) {
	f := newTeammateAPIFixture(t)
	tm := newTestTeammate()
	ref := TeammateTurn{Namespace: tm.Namespace, TaskName: "answer", TaskUID: "task-uid", TeammateName: tm.Name, TeammateUID: testTeammateUID, EntryID: "entry"}
	s := &teammateTurnLookup{f.inbox, storagev1.TeammateTurn{TaskName: ref.TaskName, TaskUID: ref.TaskUID, EntryID: ref.EntryID, ClaimGeneration: 2}}
	cfg := TeammateAPIConfig{Enabled: true, Store: s, OwnerEnrolled: func(string, string) bool { return f.enrolled }}
	verify := cfg.TurnVerifier(f.live)
	check := func(want bool) {
		t.Helper()
		ok, err := verify.VerifyTeammateTurnOwner(t.Context(), f.user, ref)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	check(false)
	f.user.personalSignIn = true
	check(true)
	s.linked.TaskUID = ""
	check(false)
	s.linked.TaskUID = "different"
	check(false)
	s.linked.TaskUID = ref.TaskUID
	f.enrolled = false
	check(false)
	f.enrolled = true
	f.replace(t, "other")
	check(false)
}
