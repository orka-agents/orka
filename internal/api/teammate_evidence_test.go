package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateEvidenceTestCaller = "system:serviceaccount:orka-system:orka-admission"
	teammateEvidenceClaimQuery = TeammateEvidenceClaimPath + "?namespace=demo&teammateUID=mate-uid"
	teammateEvidenceTurnQuery  = TeammateEvidenceTurnPath + "?namespace=demo&teammateUID=mate-uid"
)

type teammateEvidenceStoreStub struct {
	claim         storagev1.TeammateClaim
	turn          storagev1.TeammateTurn
	err           error
	claimRequests []storagev1.TeammateClaimRequest
	turnRequests  []storagev1.TeammateTurnRequest
}

func (s *teammateEvidenceStoreStub) ReconcileTeammateClaim(
	_ context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	s.claimRequests = append(s.claimRequests, request)
	return s.claim, s.err
}

func (s *teammateEvidenceStoreStub) AdvanceTeammateTurn(
	_ context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	s.turnRequests = append(s.turnRequests, request)
	return s.turn, s.err
}

type teammateEvidenceFixture struct {
	token    string
	config   TeammateEvidenceConfig
	store    *teammateEvidenceStoreStub
	status   authenticationv1.TokenReviewStatus
	access   authorizationv1.SubjectAccessReviewStatus
	reviewed []authenticationv1.TokenReviewSpec
	accessed []authorizationv1.SubjectAccessReviewSpec
}

func newTeammateEvidenceFixture(t *testing.T) *teammateEvidenceFixture {
	t.Helper()
	f := &teammateEvidenceFixture{
		token: fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano()),
		store: &teammateEvidenceStoreStub{
			claim: storagev1.TeammateClaim{
				UID: "mate-uid", AgentUID: "agent-uid", ServiceAccountUID: "account-uid", State: "Held",
				ActiveEntryID: "entry-1", Generation: 3, StopGeneration: 2, Epoch: 5, Queued: 4,
			},
			turn: storagev1.TeammateTurn{
				EntryID: "entry-1", TaskName: "turn-task", TaskUID: "task-uid", State: "Claimed",
				ClaimGeneration: 7, StopGeneration: 2, Epoch: 5, LeaseUntil: time.Unix(1_800_000_000, 0).UTC(),
				AttemptID: "private-attempt", SoulDigest: "private-soul", CharterDigest: "private-charter",
				Messages: []storagev1.TeammateMessage{{ID: "private-message", Text: "private-text"}},
			},
		},
		status: authenticationv1.TokenReviewStatus{
			Authenticated: true,
			Audiences:     []string{TeammateEvidenceAudience},
			User: authenticationv1.UserInfo{
				Username: teammateEvidenceTestCaller,
				UID:      "caller-uid",
				Extra: map[string]authenticationv1.ExtraValue{
					"authentication.kubernetes.io/pod-name": {"orka-admission-0"},
					"authentication.kubernetes.io/pod-uid":  {"pod-uid"},
				},
			},
		},
		access: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, authenticationv1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authenticationv1.TokenReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			f.reviewed = append(f.reviewed, review.Spec)
			review.Status = f.status
			return nil
		},
	}).Build()
	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		f.accessed = append(f.accessed, review.Spec)
		review.Status = f.access
		return true, review, nil
	})
	f.config = TeammateEvidenceConfig{
		Client: kube, Clientset: clientset, Store: f.store, WatchNamespace: "demo",
		CallerUsernames: []string{teammateEvidenceTestCaller},
	}
	return f
}

func (f *teammateEvidenceFixture) request(t *testing.T, method, target string) (int, string) {
	t.Helper()
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	RegisterTeammateEvidenceRoutes(app, f.config)
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(AuthHeader, BearerPrefix+f.token)
	response, err := app.Test(req, testRequestConfig)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return response.StatusCode, string(body)
}

func (f *teammateEvidenceFixture) requireStoreUntouched(t *testing.T) {
	t.Helper()
	require.Empty(t, f.store.claimRequests)
	require.Empty(t, f.store.turnRequests)
}

func TestTeammateEvidenceReturnsOnlyInspectionMetadata(t *testing.T) {
	f := newTeammateEvidenceFixture(t)

	status, body := f.request(t, http.MethodGet, teammateEvidenceClaimQuery)
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, `{"namespace":"demo","teammateUID":"mate-uid","found":true,"claim":{
		"uid":"mate-uid","agentUID":"agent-uid","serviceAccountUID":"account-uid","state":"Held",
		"activeEntryID":"entry-1","generation":3,"stopGeneration":2,"epoch":5}}`, body)
	require.Equal(t, []storagev1.TeammateClaimRequest{{
		TeammateScope: storagev1.TeammateScope{Namespace: "demo", UID: "mate-uid"}, Action: "inspect",
	}}, f.store.claimRequests)

	status, body = f.request(t, http.MethodGet, teammateEvidenceTurnQuery+"&entryID=entry-1")
	require.Equal(t, http.StatusOK, status, body)
	require.NotContains(t, body, "private")
	var evidence TeammateEvidence
	require.NoError(t, json.Unmarshal([]byte(body), &evidence))
	require.Equal(t, TeammateEvidence{
		Namespace: "demo", TeammateUID: "mate-uid", Found: true,
		Turn: &TeammateTurnEvidence{
			EntryID: "entry-1", TaskName: "turn-task", TaskUID: "task-uid", State: "Claimed",
			ClaimGeneration: 7, StopGeneration: 2, Epoch: 5, LeaseUntil: f.store.turn.LeaseUntil,
		},
	}, evidence)
	require.Equal(t, []storagev1.TeammateTurnRequest{{
		TeammateScope: storagev1.TeammateScope{Namespace: "demo", UID: "mate-uid"}, Action: "inspect", EntryID: "entry-1",
	}}, f.store.turnRequests)

	require.NotEmpty(t, f.reviewed)
	require.Equal(t, []string{TeammateEvidenceAudience}, f.reviewed[0].Audiences)
	require.Len(t, f.accessed, 2)
	for _, review := range f.accessed {
		require.Equal(t, teammateEvidenceTestCaller, review.User)
		require.Equal(t, &authorizationv1.ResourceAttributes{
			Namespace: "demo", Verb: "get", Group: "core.orka.ai", Resource: "teammates", Subresource: "evidence",
		}, review.ResourceAttributes)
	}
}

func TestTeammateEvidenceRefusesOtherCallersBeforeStorage(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*teammateEvidenceFixture)
		status int
	}{
		{"unauthenticated", func(f *teammateEvidenceFixture) { f.status.Authenticated = false }, http.StatusUnauthorized},
		{"other audience", func(f *teammateEvidenceFixture) { f.status.Audiences = []string{"other"} }, http.StatusUnauthorized},
		{"token review unavailable", func(f *teammateEvidenceFixture) { f.status.Error = "private diagnostic" }, http.StatusServiceUnavailable},
		{"other ServiceAccount", func(f *teammateEvidenceFixture) {
			f.status.User.Username = "system:serviceaccount:demo:orka-admission"
		}, http.StatusForbidden},
		{"person", func(f *teammateEvidenceFixture) {
			f.status.User.Username = "alex"
			f.config.CallerUsernames = []string{"alex"}
		}, http.StatusForbidden},
		{"token without a Pod", func(f *teammateEvidenceFixture) { f.status.User.Extra = nil }, http.StatusForbidden},
		{"no configured callers", func(f *teammateEvidenceFixture) { f.config.CallerUsernames = nil }, http.StatusForbidden},
		{"missing role", func(f *teammateEvidenceFixture) { f.access.Allowed = false }, http.StatusForbidden},
		{"access review error", func(f *teammateEvidenceFixture) { f.access.EvaluationError = "private diagnostic" }, http.StatusServiceUnavailable},
		{"other watched namespace", func(f *teammateEvidenceFixture) { f.config.WatchNamespace = "elsewhere" }, http.StatusForbidden},
		{"no store", func(f *teammateEvidenceFixture) { f.config.Store = nil }, http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTeammateEvidenceFixture(t)
			test.mutate(f)
			for _, target := range []string{teammateEvidenceClaimQuery, teammateEvidenceTurnQuery} {
				status, body := f.request(t, http.MethodGet, target)
				require.Equal(t, test.status, status, body)
				require.NotContains(t, body, "private")
				require.NotContains(t, body, "entry-1")
			}
			f.requireStoreUntouched(t)
		})
	}
}

func TestTeammateEvidenceRefusesWritesAndMalformedScopes(t *testing.T) {
	f := newTeammateEvidenceFixture(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		status, _ := f.request(t, method, teammateEvidenceClaimQuery)
		require.GreaterOrEqual(t, status, http.StatusBadRequest, method)
	}
	for _, target := range []string{
		TeammateEvidenceClaimPath,
		TeammateEvidenceClaimPath + "?namespace=demo",
		TeammateEvidenceClaimPath + "?namespace=Demo&teammateUID=mate-uid",
		TeammateEvidenceClaimPath + "?namespace=demo&teammateUID=mate%20uid",
		teammateEvidenceTurnQuery + "&entryID=entry%0A1",
	} {
		status, body := f.request(t, http.MethodGet, target)
		require.Equal(t, http.StatusBadRequest, status, body)
	}
	f.requireStoreUntouched(t)
}

func TestTeammateEvidenceDistinguishesAbsenceFromFailure(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
	}{
		{"absent", storagev1.ErrNotFound, http.StatusOK},
		{"unavailable", storagev1.ErrUnavailable, http.StatusServiceUnavailable},
		{"unexpected", errors.New("private storage diagnostic"), http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTeammateEvidenceFixture(t)
			f.store.err = test.err
			for _, target := range []string{teammateEvidenceClaimQuery, teammateEvidenceTurnQuery} {
				status, body := f.request(t, http.MethodGet, target)
				require.Equal(t, test.status, status, body)
				require.NotContains(t, body, "private")
				if status == http.StatusOK {
					require.JSONEq(t, `{"namespace":"demo","teammateUID":"mate-uid","found":false}`, body)
				}
			}
		})
	}
}

func TestTeammateEvidenceRefusesMismatchedRecords(t *testing.T) {
	f := newTeammateEvidenceFixture(t)
	f.store.claim.UID = "other-uid"
	status, body := f.request(t, http.MethodGet, teammateEvidenceClaimQuery)
	require.Equal(t, http.StatusInternalServerError, status, body)
	require.NotContains(t, body, "agent-uid")

	status, body = f.request(t, http.MethodGet, teammateEvidenceTurnQuery+"&entryID=entry-2")
	require.Equal(t, http.StatusInternalServerError, status, body)
	require.NotContains(t, body, "turn-task")
}

func TestParseTeammateEvidenceCallers(t *testing.T) {
	t.Parallel()
	callers, err := ParseTeammateEvidenceCallers(teammateEvidenceTestCaller + ", " + teammateEvidenceTestCaller)
	require.NoError(t, err)
	require.Equal(t, []string{teammateEvidenceTestCaller}, callers)

	callers, err = ParseTeammateEvidenceCallers(" ")
	require.NoError(t, err)
	require.Empty(t, callers)

	for _, raw := range []string{"alex", "system:serviceaccounts:orka-system", "system:serviceaccount:*:orka-admission", teammateEvidenceTestCaller + ","} {
		_, err := ParseTeammateEvidenceCallers(raw)
		require.Error(t, err, raw)
	}
}
