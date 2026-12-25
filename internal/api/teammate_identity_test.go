package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/connectors"
)

const (
	teammateIdentityTestNamespace = "default"
	teammateIdentityTestName      = "viewer"
	teammateIdentityTestUID       = "viewer-uid"
	teammateIdentityTestUsername  = "system:serviceaccount:default:viewer"
)

type teammateAccountReader struct {
	client.Reader
	account *corev1.ServiceAccount
	err     error
	keys    []client.ObjectKey
}

func (r *teammateAccountReader) Get(
	_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption,
) error {
	r.keys = append(r.keys, key)
	if r.err != nil {
		return r.err
	}
	if r.account == nil || client.ObjectKeyFromObject(r.account) != key {
		return apierrors.NewNotFound(corev1.Resource("serviceaccounts"), key.Name)
	}
	r.account.DeepCopyInto(object.(*corev1.ServiceAccount))
	return nil
}

func teammateTestAccount(namespace, name, uid string, dedicated bool) *corev1.ServiceAccount {
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)}}
	if dedicated {
		account.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
	}
	return account
}

func teammateIdentityReader(dedicated bool) *teammateAccountReader {
	return &teammateAccountReader{account: teammateTestAccount(
		teammateIdentityTestNamespace, teammateIdentityTestName, teammateIdentityTestUID, dedicated)}
}

func teammateIdentityApp(t *testing.T, user authenticationv1.UserInfo, guard *TeammateIdentityGuard) func() (int, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, authenticationv1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
			object.(*authenticationv1.TokenReview).Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: user}
			return nil
		},
	}).Build()
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Use(NewAuthMiddleware(kube, AuthConfig{TeammateIdentities: guard}))
	app.Get("/test", func(c fiber.Ctx) error { return c.SendString(GetUserInfo(c).Username) })
	token := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
	return func() (int, string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/test", nil)
		request.Header.Set(AuthHeader, BearerPrefix+token)
		response, err := app.Test(request, testRequestConfig)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response.StatusCode, string(body)
	}
}

func TestTeammateIdentityGuardDecidesFromTheLiveServiceAccount(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		username string
		uid      string
		account  *corev1.ServiceAccount
		err      error
		status   int
		reads    int
	}{
		"dedicated account": {
			account: teammateTestAccount("default", "viewer", teammateIdentityTestUID, true),
			status:  http.StatusForbidden, reads: 1,
		},
		"ordinary account": {
			account: teammateTestAccount("default", "viewer", teammateIdentityTestUID, false),
			status:  http.StatusOK, reads: 1,
		},
		"absent account": {status: http.StatusUnauthorized, reads: 1},
		"replaced account": {
			account: teammateTestAccount("default", "viewer", "replacement-uid", false),
			status:  http.StatusUnauthorized, reads: 1,
		},
		"identity without a UID": {
			uid: "-", account: teammateTestAccount("default", "viewer", "", false),
			status: http.StatusUnauthorized,
		},
		"malformed name in the protected namespace": {
			username: "system:serviceaccount:default:viewer:extra", status: http.StatusUnauthorized, reads: 1,
		},
		"forbidden read": {
			err:    apierrors.NewForbidden(corev1.Resource("serviceaccounts"), "viewer", errors.New("private diagnostic")),
			status: http.StatusServiceUnavailable, reads: 1,
		},
		"failed read": {err: errors.New("private diagnostic"), status: http.StatusServiceUnavailable, reads: 1},
		"same name in another namespace": {
			username: "system:serviceaccount:other:viewer",
			account:  teammateTestAccount("other", "viewer", teammateIdentityTestUID, true), status: http.StatusOK,
		},
		"namespace sharing a prefix": {username: "system:serviceaccount:default-2:viewer", status: http.StatusOK},
		"person":                     {username: "alex", status: http.StatusOK},
		"person named after the account": {
			username: "viewer", account: teammateTestAccount("default", "viewer", teammateIdentityTestUID, true),
			status: http.StatusOK,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			user := authenticationv1.UserInfo{Username: teammateIdentityTestUsername, UID: teammateIdentityTestUID}
			if test.username != "" {
				user.Username = test.username
			}
			if test.uid == "-" {
				user.UID = ""
			}
			reader := &teammateAccountReader{account: test.account, err: test.err}
			request := teammateIdentityApp(t, user, NewTeammateIdentityGuard(reader, teammateIdentityTestNamespace))
			status, body := request()
			require.Equal(t, test.status, status, body)
			require.NotContains(t, body, "private")
			require.Len(t, reader.keys, test.reads)
			for _, key := range reader.keys {
				require.Equal(t, teammateIdentityTestNamespace, key.Namespace)
			}
			if test.status == http.StatusOK {
				require.Equal(t, user.Username, body)
			}
		})
	}
}

func TestTeammateIdentityGuardWithoutAReaderFailsClosed(t *testing.T) {
	t.Parallel()
	user := authenticationv1.UserInfo{Username: teammateIdentityTestUsername, UID: teammateIdentityTestUID}
	status, body := teammateIdentityApp(t, user, NewTeammateIdentityGuard(nil, teammateIdentityTestNamespace))()
	require.Equal(t, http.StatusServiceUnavailable, status, body)
}

func TestTeammateIdentityGuardIgnoresOtherAuthenticationMethods(t *testing.T) {
	t.Parallel()
	reader := teammateIdentityReader(true)
	guard := NewTeammateIdentityGuard(reader, teammateIdentityTestNamespace)
	for _, method := range []string{AuthTypeOIDC, AuthTypeGitHubSession, AuthTypeContextToken} {
		require.NoError(t, guard.authorize(t.Context(), &UserInfo{
			Username: teammateIdentityTestUsername, UID: teammateIdentityTestUID, AuthType: method,
		}), method)
	}
	require.NoError(t, guard.authorize(t.Context(), nil))
	require.Empty(t, reader.keys)
}

func TestTeammateIdentityGuardRetriesAfterAFailedRead(t *testing.T) {
	t.Parallel()
	reader := teammateIdentityReader(false)
	reader.err = errors.New("unavailable")
	user := authenticationv1.UserInfo{Username: teammateIdentityTestUsername, UID: teammateIdentityTestUID}
	request := teammateIdentityApp(t, user, NewTeammateIdentityGuard(reader, teammateIdentityTestNamespace))
	status, body := request()
	require.Equal(t, http.StatusServiceUnavailable, status, body)
	reader.err = nil
	for range 3 {
		status, body = request()
		require.Equal(t, http.StatusOK, status, body)
	}
	require.Len(t, reader.keys, 2)
}

func TestTeammateIdentityGuardBoundsItsDecisions(t *testing.T) {
	t.Parallel()
	reader := teammateIdentityReader(false)
	guard := NewTeammateIdentityGuard(reader, teammateIdentityTestNamespace)
	caller := &UserInfo{Username: teammateIdentityTestUsername, UID: teammateIdentityTestUID, AuthType: AuthTypeTokenReview}
	require.NoError(t, guard.authorize(t.Context(), caller))
	require.NoError(t, guard.authorize(t.Context(), caller))
	require.Len(t, reader.keys, 1)

	replacement := *caller
	replacement.UID = "replacement-uid"
	reader.account = teammateTestAccount(teammateIdentityTestNamespace, teammateIdentityTestName, replacement.UID, true)
	var refused *fiber.Error
	require.ErrorAs(t, guard.authorize(t.Context(), &replacement), &refused)
	require.Equal(t, fiber.StatusForbidden, refused.Code)
	require.Len(t, reader.keys, 2)
	require.Len(t, guard.decisions, 2)

	for identity, decision := range guard.decisions {
		decision.expiry = time.Now().Add(-time.Second)
		guard.decisions[identity] = decision
	}
	require.ErrorAs(t, guard.authorize(t.Context(), caller), &refused)
	require.Equal(t, fiber.StatusUnauthorized, refused.Code)
	require.ErrorAs(t, guard.authorize(t.Context(), &replacement), &refused)
	require.Equal(t, fiber.StatusForbidden, refused.Code)
	require.Len(t, reader.keys, 4)
	require.Len(t, guard.decisions, 1)
}

func TestTeammateIdentityIsRefusedOnEveryAuthenticatedRoute(t *testing.T) {
	t.Parallel()
	f := newExternalAuthorizationFixture(t)
	base, ok := f.kube.(client.WithWatch)
	require.True(t, ok)
	f.kube = interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if err := c.Create(ctx, object, options...); err != nil {
				return err
			}
			if review, ok := object.(*authenticationv1.TokenReview); ok {
				review.Status.Audiences = review.Spec.Audiences
			}
			return nil
		},
	})
	reader := teammateIdentityReader(true)
	f.config.APIReader = f.kube
	f.config.Teammates = TeammateAPIConfig{Enabled: true, Store: f.store}
	f.config.TeammateEvidenceCallers = []string{teammateIdentityTestUsername}
	f.config.TeammateIdentities = NewTeammateIdentityGuard(reader, f.config.WatchNamespace)
	f.server = NewServer(f.kube, nil, f.config)
	f.allowAll()
	f.kubeCalls = 0
	before := f.changes(t)

	withoutTokenReview := []string{
		"POST /api/v1/gateways/:namespace/:name/events", "GET " + connectors.CallbackPath,
		"GET /api/v1/auth/config", "POST /api/v1/auth/github",
	}
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}
	prefixes := []string{"/api/v1/", "/openai/v1/", "/anthropic/v1/", "/internal/v1/"}
	parameters := regexp.MustCompile(`:[A-Za-z]+|\*`)
	checked := map[string]bool{}
	for _, route := range f.server.app.GetRoutes(true) {
		key := route.Method + " " + route.Path
		covered := route.Path == mcpEndpointPath ||
			slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(route.Path, prefix) })
		if checked[key] || !covered || !slices.Contains(methods, route.Method) || slices.Contains(withoutTokenReview, key) {
			continue
		}
		checked[key] = true
		status, body := f.request(t, route.Method, parameters.ReplaceAllString(route.Path, "protected"), `{}`)
		require.Equal(t, http.StatusForbidden, status, "%s: %s", key, body)
		require.Contains(t, body, teammateIdentityRefusedMessage, key)
	}
	for _, key := range []string{
		"POST /mcp", "GET /api/v1/auth/whoami", "GET /api/v1/teammates/:name/messages", "POST /openai/v1/responses",
		"POST /anthropic/v1/messages", "GET " + TeammateEvidenceClaimPath, "GET " + TeammateEvidenceTurnPath,
		"GET /internal/v1/tasks/:namespace/:taskName/gateway-messages/origin", "POST /internal/v1/results/:namespace/:taskName",
	} {
		require.True(t, checked[key], "%s was not exercised", key)
	}
	for _, tc := range externalAuthorizationCases(t) {
		require.True(t, checked[tc.route], "%s was not exercised", tc.route)
	}
	require.Equal(t, len(checked), f.tokenReviews)
	require.Len(t, reader.keys, 1)
	require.Empty(t, f.reviews)
	require.Zero(t, f.kubeCalls)
	require.Zero(t, f.externalCalls.Load())
	require.Equal(t, before, f.changes(t))
}

func TestTeammateIdentityGuardKeepsOrdinaryMCPCalls(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t)
	reader := teammateIdentityReader(false)
	f.config.TeammateIdentities = NewTeammateIdentityGuard(reader, f.config.WatchNamespace)
	f.server = NewServer(f.kube, nil, f.config)
	f.allowAll()
	result := f.mcpTool(t, "list_tasks", map[string]any{})
	require.False(t, result.IsError, result.Content)
	require.NotEmpty(t, f.reviews)
	require.Equal(t, 1, f.tokenReviews)
	require.Equal(t, []client.ObjectKey{{Namespace: teammateIdentityTestNamespace, Name: teammateIdentityTestName}}, reader.keys)
}

func TestTeammateIdentityGuardKeepsOrdinaryEvidenceCallers(t *testing.T) {
	t.Parallel()
	for _, dedicated := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedicated=%t", dedicated), func(t *testing.T) {
			t.Parallel()
			f := newTeammateEvidenceFixture(t)
			reader := &teammateAccountReader{account: teammateTestAccount("orka-system", "orka-admission", "caller-uid", dedicated)}
			app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
			f.config.TeammateIdentities = NewTeammateIdentityGuard(reader, "orka-system")
			RegisterTeammateEvidenceRoutes(app, f.config)
			for _, target := range []string{teammateEvidenceClaimQuery, teammateEvidenceTurnQuery} {
				request := httptest.NewRequest(http.MethodGet, target, nil)
				request.Header.Set(AuthHeader, BearerPrefix+f.token)
				response, err := app.Test(request)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				if dedicated {
					require.Equal(t, http.StatusForbidden, response.StatusCode)
				} else {
					require.Equal(t, http.StatusOK, response.StatusCode)
				}
			}
			require.Len(t, f.reviewed, 1)
			require.Equal(t, []string{TeammateEvidenceAudience}, f.reviewed[0].Audiences)
			require.Len(t, reader.keys, 1)
			if dedicated {
				f.requireStoreUntouched(t)
			}
		})
	}
}

func TestTeammateIdentityGuardIsWiredInTheController(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "cmd", "main.go"))
	require.NoError(t, err)
	require.Regexp(t,
		`TeammateIdentities:\s+api\.NewTeammateIdentityGuard\(mgr\.GetAPIReader\(\), watchNamespace\),`, string(source))
}

func TestTeammateIdentityGuardChecksOIDCSubject(t *testing.T) {
	t.Parallel()
	caller := &UserInfo{AuthType: AuthTypeOIDC, Subject: teammateIdentityTestUsername, Username: "display"}
	guard := NewTeammateIdentityGuard(teammateIdentityReader(true), teammateIdentityTestNamespace)
	var denied *fiber.Error
	require.ErrorAs(t, guard.authorize(t.Context(), caller), &denied)
	require.Equal(t, http.StatusForbidden, denied.Code)
	ordinary := NewTeammateIdentityGuard(teammateIdentityReader(false), teammateIdentityTestNamespace)
	require.NoError(t, ordinary.authorize(t.Context(), caller))
}
