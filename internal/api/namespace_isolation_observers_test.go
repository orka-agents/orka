package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/operatoraccess"
	"github.com/orka-agents/orka/internal/store"
)

const (
	testObserverUsername  = "system:serviceaccount:audit:collector"
	testBystanderUsername = "system:serviceaccount:audit:bystander"
	testObserverList      = "audit/collector"
	testAHPTurnTaskName   = "ahp-turn-observed"
)

var firstObserverReadRoutes = []string{
	"GET /api/v1/tasks",
	"GET /api/v1/tasks/:id",
	"GET /api/v1/tasks/:id/events",
	"GET /api/v1/tasks/:id/logs",
	"GET /api/v1/tasks/:id/stream",
	"GET /api/v1/tasks/:id/trace",
	"GET /api/v1/tasks/:id/result",
	"GET /api/v1/tasks/:id/artifacts",
	"GET /api/v1/tasks/:id/artifacts/:filename",
	"GET /api/v1/tasks/:id/plan",
	"GET /api/v1/tasks/:id/approvals",
}

func TestParseNamespaceIsolationObservers(t *testing.T) {
	t.Parallel()
	empty, err := ParseNamespaceIsolationObservers("", "orka-system")
	require.NoError(t, err)
	require.Zero(t, empty.Len())

	observers, err := ParseNamespaceIsolationObservers("audit/collector,siem/exporter.v1", "orka-system", " ", "")
	require.NoError(t, err)
	require.Equal(t, []string{"system:serviceaccount:audit:collector", "system:serviceaccount:siem:exporter.v1"}, observers.Usernames())

	for name, raw := range map[string]string{
		"only a comma":              ",",
		"empty entry":               "audit/collector,,siem/exporter",
		"trailing comma":            "audit/collector,",
		"whitespace only":           " ",
		"leading whitespace":        " audit/collector",
		"trailing whitespace":       "audit/collector ",
		"whitespace around a comma": "audit/collector, siem/exporter",
		"star namespace":            "*/collector",
		"star name":                 "audit/*",
		"question mark":             "audit/collect?r",
		"bracket":                   "audit/[c]ollector",
		"closing bracket":           "audit/collector]",
		"missing name":              "audit/",
		"missing namespace":         "/collector",
		"no slash":                  "collector",
		"two slashes":               "audit/collector/extra",
		"full username":             "system:serviceaccount:audit:collector",
		"all ServiceAccounts group": "system:serviceaccounts",
		"namespace group":           "system:serviceaccounts:audit",
		"authenticated group":       "system:authenticated",
		"colon in name":             "audit/collector:v1",
		"upper-case namespace":      "Audit/collector",
		"invalid name":              "audit/collector_1",
		"dotted namespace":          "audit.example/collector",
		"duplicate":                 "audit/collector,siem/exporter,audit/collector",
		"watched namespace":         "orka-system/collector",
		"reserved namespace":        "orka-runtimes/collector",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parsed, err := ParseNamespaceIsolationObservers(raw, "orka-system", " orka-runtimes ")
			require.Error(t, err, "%q must fail startup", raw)
			require.Zero(t, parsed.Len(), "a malformed list must not be partly used")
			require.Contains(t, err.Error(), "--"+NamespaceIsolationObserversFlag)
		})
	}
}

func TestNamespaceIsolationObserversMatchOnlyListedTokenReviewServiceAccounts(t *testing.T) {
	t.Parallel()
	observers, err := ParseNamespaceIsolationObservers(testObserverList)
	require.NoError(t, err)
	serviceAccount := func(username string) *UserInfo {
		return &UserInfo{Username: username, Namespace: parseServiceAccountNamespace(username), AuthType: AuthTypeTokenReview,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:audit", "system:authenticated"}}
	}
	require.True(t, observers.lists(serviceAccount(testObserverUsername)))
	require.False(t, NamespaceIsolationObservers{}.lists(serviceAccount(testObserverUsername)), "an empty list makes no observer")

	for name, ui := range map[string]*UserInfo{
		"nil identity":            nil,
		"unlisted ServiceAccount": serviceAccount(testBystanderUsername),
		"trailing space":          serviceAccount(testObserverUsername + " "),
		"upper case":              serviceAccount(strings.ToUpper(testObserverUsername)),
		"OIDC caller with the same name": {Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeOIDC,
			Issuer: "https://issuer.example", Subject: testObserverUsername},
		"context-token caller with the same name": {Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeContextToken,
			Subject: testObserverUsername, ContextToken: &ContextToken{Subject: testObserverUsername}},
		"TokenReview identity carrying a context token": {Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeTokenReview,
			ContextToken: &ContextToken{Subject: testObserverUsername}},
		"GitHub sign-in session with the same name": {Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeGitHubSession},
		"TokenReview user with the observer's group": {Username: "alice", AuthType: AuthTypeTokenReview,
			Groups: []string{"system:serviceaccounts:audit", testObserverUsername}},
	} {
		require.False(t, observers.lists(ui), name)
		identity := observers.observerIdentity(ui)
		require.False(t, namespaceIsolationObserver(identity), name)
		require.Same(t, ui, identity, "%s: a non-observer identity is passed through unchanged", name)
	}

	cached := serviceAccount(testObserverUsername)
	identity := observers.observerIdentity(cached)
	require.True(t, namespaceIsolationObserver(identity))
	require.NotSame(t, cached, identity, "the observer mark goes on a per-request copy")
	require.False(t, namespaceIsolationObserver(cached), "the shared cached identity is never marked")
	require.True(t, ahpPerson(identity), "an observer is held to AHP privacy like a person")
	require.False(t, ahpPerson(cached), "an unmarked ServiceAccount identity keeps today's AHP exemption")
}

func TestObserverReadEligibility(t *testing.T) {
	t.Parallel()
	const group = "core.orka.ai"
	read := func(verb, resource string) apiRoutePolicy {
		return apiRoutePolicy{permissions: []apiResourcePermission{{group, resource, verb, "id"}}}
	}
	for name, test := range map[string]struct {
		route    string
		policy   apiRoutePolicy
		eligible bool
	}{
		"get":                    {"GET /x/:id", read("get", "tasks"), true},
		"list":                   {"GET /x", read("list", "tasks"), true},
		"watch":                  {"GET /x", read("watch", "tasks"), true},
		"POST":                   {"POST /x", read("get", "tasks"), false},
		"PUT":                    {"PUT /x", read("get", "tasks"), false},
		"DELETE":                 {"DELETE /x", read("get", "tasks"), false},
		"lower-case get method":  {"get /x", read("get", "tasks"), false},
		"create verb":            {"GET /x", read("create", "tasks"), false},
		"update verb":            {"GET /x", read("update", "tasks"), false},
		"patch verb":             {"GET /x", read("patch", "tasks"), false},
		"delete verb":            {"GET /x", read("delete", "tasks"), false},
		"custom verb":            {"GET /x", read("review", "memoryproposals"), false},
		"second write verb":      {"GET /x", coreAPIPolicy("get", "tasks", "id", apiResourcePermission{group, "tasks", "create", ""}), false},
		"identity only":          {"GET /x", apiRoutePolicy{identityOnly: true}, false},
		"no permissions":         {"GET /x", apiRoutePolicy{}, false},
		"cluster scoped":         {"GET /x", read("list", "tasks").inNamespace(apiClusterScoped), false},
		"usage team namespaces":  {"GET /x", read("list", "tasks").inNamespace(apiUsageTeamNamespaces), false},
		"exec subresource":       {"GET /x", read("get", operatoraccess.ExecResource), false},
		"files subresource":      {"GET /x", read(operatoraccess.FilesReadVerb, operatoraccess.FilesResource), false},
		"files after a task get": {"GET /x", coreAPIPolicy("get", "tasks", "id", apiResourcePermission{group, operatoraccess.FilesResource, "get", "id"}), false},
	} {
		require.Equal(t, test.eligible, test.policy.observerReadEligible(test.route), name)
	}
}

func TestObserverReadMarksFollowTheRules(t *testing.T) {
	t.Parallel()
	var marked []string
	for route, policy := range externalAPIPolicies {
		for _, permission := range policy.permissions {
			if slices.Contains(operatorWorkspaceAccessResources, permission.resource) {
				require.False(t, policy.observerRead, "%s names an operator workspace access subresource and must not be observer-readable", route)
			}
		}
		if !policy.observerRead {
			continue
		}
		marked = append(marked, route)
		require.True(t, strings.HasPrefix(route, http.MethodGet+" "), "%s is observer-readable but is not a GET route", route)
		require.False(t, policy.identityOnly, "%s is observer-readable but identity only", route)
		require.NotEmpty(t, policy.permissions, "%s is observer-readable without permissions", route)
		require.NotEqual(t, apiClusterScoped, policy.namespace, "%s is observer-readable but cluster-scoped", route)
		require.NotEqual(t, apiUsageTeamNamespaces, policy.namespace, "%s is observer-readable but resolves several namespaces", route)
		for _, permission := range policy.permissions {
			require.Contains(t, []string{"get", "list", "watch"}, permission.verb, "%s is observer-readable with verb %q", route, permission.verb)
		}
		require.True(t, policy.observerReadEligible(route), route)
	}
	require.ElementsMatch(t, firstObserverReadRoutes, marked, "a change to the observer-readable set is an authorization change (ADR 0084)")
	for _, route := range []string{"GET /api/v1/tasks/:id/children", "GET /api/v1/tasks/:id/files", "GET /api/v1/tasks/:id/exec", "POST /mcp"} {
		require.False(t, externalAPIPolicies[route].observerRead, "%s must stay unmarked", route)
	}
}

func TestObserverReadMarksMatchTheAuthorizationInventory(t *testing.T) {
	t.Parallel()
	var inventory, policies []string
	for _, tc := range externalAuthorizationCases(t) {
		if tc.observerRead {
			inventory = append(inventory, tc.route)
		}
	}
	for route, policy := range externalAPIPolicies {
		if policy.observerRead {
			policies = append(policies, route)
		}
	}
	require.ElementsMatch(t, inventory, policies,
		"externalAuthorizationInventory must mark exactly the observer-readable policies with \" | observer\"")
}

func TestObserverReadMarksMatchTheAuthorizationDoc(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(apiAuthorizationDocPath)
	require.NoError(t, err)
	var documented, policies []string
	for _, row := range apiAuthorizationDocRoutes(string(raw)) {
		for clause := range strings.SplitSeq(row.additional, ";") {
			if strings.TrimSpace(clause) == "Observer read" {
				documented = append(documented, row.route)
			}
		}
	}
	for route, policy := range externalAPIPolicies {
		if policy.observerRead {
			policies = append(policies, route)
		}
	}
	require.ElementsMatch(t, documented, policies,
		"the route table in %s must name `Observer read` on exactly the observer-readable routes", apiAuthorizationDocPath)
}

func newObserverFixture(t *testing.T, username, observers string) *externalAuthorizationFixture {
	t.Helper()
	f := newExternalAuthorizationFixture(t)
	f.user = authenticationv1.UserInfo{
		Username: username, UID: username + "-uid",
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:audit", "system:authenticated"},
		Extra:  map[string]authenticationv1.ExtraValue{"example.com/claims": {"a", "b"}},
	}
	list, err := ParseNamespaceIsolationObservers(observers, f.config.WatchNamespace)
	require.NoError(t, err)
	f.config.NamespaceIsolationObservers = list
	f.server = NewServer(f.kube, nil, f.config)
	require.NoError(t, f.kube.Create(t.Context(), &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: testAHPTurnTaskName, Namespace: "default",
			Labels: map[string]string{labels.LabelAHPTurn: labels.LabelAHPTurnValue}},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer},
	}))
	f.allowReviews(true)
	f.kubeCalls = 0
	return f
}

func (f *externalAuthorizationFixture) allowReviews(allowed bool) {
	f.review = func(review *authorizationv1.SubjectAccessReview) error {
		review.Status.Allowed = allowed
		return nil
	}
}

func (f *externalAuthorizationFixture) resetCalls() {
	f.reviews = nil
	f.kubeCalls = 0
	f.clientset.ClearActions()
}

func observerRoutePath(route string) (string, string) {
	method, path, _ := strings.Cut(route, " ")
	for _, parameter := range []string{":approvalID", ":filename", ":sessionId", ":sliceID", ":name", ":id"} {
		path = strings.ReplaceAll(path, parameter, "protected")
	}
	return method, path
}

func TestNamespaceIsolationObserverReadsMarkedRoutesAsRBACGrants(t *testing.T) {
	t.Parallel()
	f := newObserverFixture(t, testObserverUsername, testObserverList)
	appendTestTaskEvent(t, f.store, "protected", events.ExecutionEventTypeTaskSucceeded)
	for _, route := range firstObserverReadRoutes {
		f.resetCalls()
		method, path := observerRoutePath(route)
		status, body := f.request(t, method, path, "")
		require.NotEqual(t, http.StatusForbidden, status, "%s: %s", route, body)
		require.Less(t, status, http.StatusInternalServerError, "%s: %s", route, body)
		require.NotContains(t, body, "restricted to", route)
		require.NotEmpty(t, f.reviews, "%s must be authorized by SubjectAccessReview", route)
		for _, review := range f.reviews {
			f.requireIdentity(t, review)
			require.Equal(t, "default", review.ResourceAttributes.Namespace, route)
			require.Equal(t, "core.orka.ai", review.ResourceAttributes.Group, route)
			require.Equal(t, "tasks", review.ResourceAttributes.Resource, route)
			require.Contains(t, []string{"get", "list"}, review.ResourceAttributes.Verb, route)
		}
	}

	f.resetCalls()
	status, body := f.request(t, http.MethodGet, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, `"name":"protected"`)

	status, body = f.request(t, http.MethodGet, "/api/v1/tasks/protected?namespace=default", "")
	require.Equal(t, http.StatusOK, status, body)

	f.resetCalls()
	status, body = f.request(t, http.MethodGet, "/api/v1/tasks/protected?namespace=other", "")
	require.Equal(t, http.StatusForbidden, status, body)
	require.Empty(t, f.reviews, "an unwatched namespace is refused before any review")

	f.resetCalls()
	status, body = f.request(t, http.MethodGet, "/api/v1/tasks/protected?namespace=audit", "")
	require.Equal(t, http.StatusForbidden, status, body)
	require.Empty(t, f.reviews, "the observer's own namespace is not the watched namespace")
}

func TestNamespaceIsolationObserverStaysIsolatedOnUnmarkedRoutes(t *testing.T) {
	t.Parallel()
	f := newObserverFixture(t, testObserverUsername, testObserverList)
	checked := 0
	for _, tc := range externalAuthorizationCases(t) {
		policy := externalAPIPolicies[tc.route]
		if policy.observerRead || policy.identityOnly || policy.namespace == apiClusterScoped {
			continue
		}
		t.Run(tc.route, func(t *testing.T) {
			f.resetCalls()
			before := f.changes(t)
			method, path := observerRoutePath(tc.route)
			status, body := f.request(t, method, path, `{"name":"created","metadata":{"name":"created"},"content":"new content","message":"hello","model":"protected/fixture","messages":[{"role":"user","content":"hello"}]}`)
			require.Equal(t, http.StatusForbidden, status, body)
			require.NotContains(t, body, "protected-content")
			require.Empty(t, f.reviews, "isolation, not RBAC, refuses an observer on an unmarked route")
			require.Zero(t, f.kubeCalls, "a refused observer request touched a Kubernetes resource")
			require.Equal(t, before, f.changes(t), "a refused observer request changed a record")
			require.Zero(t, f.externalCalls.Load())
		})
		checked++
	}
	require.Greater(t, checked, 100)
}

func TestNamespaceIsolationObserverDeniedWhenNotListed(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ username, observers string }{
		"empty list":                      {testObserverUsername, ""},
		"another ServiceAccount listed":   {testObserverUsername, "audit/other"},
		"unlisted in the same namespace":  {testBystanderUsername, testObserverList},
		"same name in another namespace":  {"system:serviceaccount:siem:collector", testObserverList},
		"listed name in another position": {"system:serviceaccount:collector:audit", testObserverList},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newObserverFixture(t, test.username, test.observers)
			for _, route := range firstObserverReadRoutes {
				f.resetCalls()
				method, path := observerRoutePath(route)
				status, body := f.request(t, method, path, "")
				require.Equal(t, http.StatusForbidden, status, "%s: %s", route, body)
				require.Contains(t, body, "restricted to", route)
				require.Empty(t, f.reviews, route)
				require.Zero(t, f.kubeCalls, route)
			}
		})
	}
}

func TestNamespaceIsolationObserverDeniedWhenReviewFails(t *testing.T) {
	t.Parallel()
	for name, review := range map[string]func(*authorizationv1.SubjectAccessReview) error{
		"denied": func(r *authorizationv1.SubjectAccessReview) error { r.Status.Allowed = false; return nil },
		"explicit denial": func(r *authorizationv1.SubjectAccessReview) error {
			r.Status.Allowed, r.Status.Denied = true, true
			return nil
		},
		"evaluation error": func(r *authorizationv1.SubjectAccessReview) error {
			r.Status.Allowed, r.Status.EvaluationError = true, "failed"
			return nil
		},
		"review error": func(*authorizationv1.SubjectAccessReview) error { return fmt.Errorf("authorization unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newObserverFixture(t, testObserverUsername, testObserverList)
			f.review = review
			for _, route := range firstObserverReadRoutes {
				f.resetCalls()
				method, path := observerRoutePath(route)
				status, body := f.request(t, method, path, "")
				require.Equal(t, http.StatusForbidden, status, "%s: %s", route, body)
				require.NotContains(t, body, "restricted to", "%s: RBAC, not isolation, refuses a listed observer", route)
				require.Len(t, f.reviews, 1, route)
				f.requireIdentity(t, f.reviews[0])
				require.Zero(t, f.kubeCalls, "%s ran its handler after a failed review", route)
			}
		})
	}
}

func TestNamespaceIsolationObserverIsHeldToAHPPrivacy(t *testing.T) {
	t.Parallel()
	f := newObserverFixture(t, testObserverUsername, testObserverList)
	for _, route := range firstObserverReadRoutes {
		if !strings.Contains(route, ":id") {
			continue
		}
		method, path := observerRoutePath(route)
		path = strings.Replace(path, "/tasks/protected", "/tasks/"+testAHPTurnTaskName, 1)
		status, body := f.request(t, method, path, "")
		require.Equal(t, http.StatusNotFound, status, "%s: %s", route, body)
	}
	status, body := f.request(t, http.MethodGet, "/api/v1/tasks", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, `"name":"protected"`)
	require.NotContains(t, body, testAHPTurnTaskName)

	insider := newObserverFixture(t, "system:serviceaccount:default:viewer", testObserverList)
	insider.sequence = 1000
	status, body = insider.request(t, http.MethodGet, "/api/v1/tasks/"+testAHPTurnTaskName, "")
	require.Equal(t, http.StatusOK, status, "a ServiceAccount in the watched namespace keeps its exemption: %s", body)
}

func TestNamespaceIsolationObserverMarkStaysOffTheCachedIdentity(t *testing.T) {
	t.Parallel()
	f := newObserverFixture(t, testObserverUsername, testObserverList)
	status, body := f.request(t, http.MethodGet, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusOK, status, body)
	entry, ok := tokenCache.Load(getTokenHash(fmt.Sprintf("fixture-%s-%d", t.Name(), f.sequence)))
	require.True(t, ok, "the TokenReview result is cached")
	cached := entry.(*tokenCacheEntry).userInfo
	require.Equal(t, testObserverUsername, cached.Username)
	require.False(t, namespaceIsolationObserver(cached), "the shared cached identity is never marked")
}

func TestNamespaceIsolationObserverRelaxationNeedsRouteAuthorization(t *testing.T) {
	t.Parallel()
	observers, err := ParseNamespaceIsolationObservers(testObserverList)
	require.NoError(t, err)
	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		review.Status.Allowed = true
		return true, review, nil
	})
	h := NewHandlers(HandlersConfig{WatchNamespace: "orka-system", EnforceNamespaceIsolation: true,
		NamespaceIsolationObservers: observers, KubeClient: clientset})
	tokenReview := &UserInfo{Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeTokenReview}
	for name, test := range map[string]struct {
		identity *UserInfo
		route    string
		status   int
	}{
		"observer on a marked route": {observers.observerIdentity(tokenReview), "GET /api/v1/tasks/:id", http.StatusOK},
		"observer on an unmarked route": {observers.observerIdentity(tokenReview), "GET /api/v1/tasks/:id/children",
			http.StatusForbidden},
		"observer without route authorization":         {observers.observerIdentity(tokenReview), "", http.StatusForbidden},
		"listed identity without the per-request mark": {tokenReview, "GET /api/v1/tasks/:id", http.StatusForbidden},
		"context-token caller with the observer's name": {observers.observerIdentity(&UserInfo{
			Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeContextToken,
			Subject: testObserverUsername, ContextToken: &ContextToken{Subject: testObserverUsername},
		}), "GET /api/v1/tasks/:id", http.StatusForbidden},
		"OIDC caller with the observer's name": {observers.observerIdentity(&UserInfo{
			Username: testObserverUsername, Namespace: "audit", AuthType: AuthTypeOIDC,
			Issuer: "https://issuer.example", Subject: testObserverUsername,
		}), "GET /api/v1/tasks/:id", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			handlers := []any{func(c fiber.Ctx) error {
				_, err := h.resolveNamespace(c, "")
				if err != nil {
					return err
				}
				_, err = h.resolveNamespace(c, "orka-system")
				if err != nil {
					return err
				}
				return c.SendStatus(http.StatusOK)
			}}
			if test.route != "" {
				handlers = append([]any{h.authorizeExternalRoute(test.route)}, handlers...)
			}
			app.Get("/check", func(c fiber.Ctx) error {
				c.Locals(UserInfoContextKey, test.identity)
				return c.Next()
			}, handlers...)
			response, err := app.Test(httptest.NewRequest(http.MethodGet, "/check", nil))
			require.NoError(t, err)
			defer response.Body.Close() //nolint:errcheck
			require.Equal(t, test.status, response.StatusCode)
		})
	}
}

type observerAuditLine struct {
	Message            string `json:"msg"`
	Username           string `json:"username"`
	IdentityNamespace  string `json:"identityNamespace"`
	RequestedNamespace string `json:"requestedNamespace"`
	Method             string `json:"method"`
	Route              string `json:"route"`
	RouteAuthorized    *bool  `json:"routeAuthorized"`
	Status             int    `json:"status"`
}

func observerAuditLines(t *testing.T, logs *bytes.Buffer) ([]observerAuditLine, []string) {
	t.Helper()
	var lines []observerAuditLine
	var raw []string
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var decoded observerAuditLine
		if json.Unmarshal([]byte(line), &decoded) != nil || decoded.Message != namespaceIsolationObserverAuditMessage {
			continue
		}
		lines = append(lines, decoded)
		raw = append(raw, line)
	}
	logs.Reset()
	return lines, raw
}

func TestNamespaceIsolationObserverAuditLog(t *testing.T) {
	var logs bytes.Buffer
	previousLog := log
	log = zap.New(zap.WriteTo(&logs))
	t.Cleanup(func() { log = previousLog })

	f := newObserverFixture(t, testObserverUsername, testObserverList)
	authorized, denied := true, false
	expect := func(route string, status int, routeAuthorized *bool) observerAuditLine {
		method, path, _ := strings.Cut(route, " ")
		return observerAuditLine{Message: namespaceIsolationObserverAuditMessage, Username: testObserverUsername,
			IdentityNamespace: "audit", RequestedNamespace: "default", Method: method, Route: path,
			RouteAuthorized: routeAuthorized, Status: status}
	}

	status, body := f.request(t, http.MethodGet, "/api/v1/tasks/protected?namespace=default&secret-query=placeholder", "")
	require.Equal(t, http.StatusOK, status, body)
	lines, raw := observerAuditLines(t, &logs)
	require.Equal(t, []observerAuditLine{expect("GET /api/v1/tasks/:id", http.StatusOK, &authorized)}, lines)
	require.NotContains(t, raw[0], "fixture-", "the audit line carries no token")
	require.NotContains(t, raw[0], "secret-query", "the audit line carries no query string")

	status, body = f.request(t, http.MethodGet, "/api/v1/tasks/"+testAHPTurnTaskName, "")
	require.Equal(t, http.StatusNotFound, status, body)
	lines, _ = observerAuditLines(t, &logs)
	require.Equal(t, []observerAuditLine{expect("GET /api/v1/tasks/:id", http.StatusNotFound, &authorized)}, lines,
		"a later handler refusal is recorded with its own status")

	status, body = f.request(t, http.MethodGet, "/api/v1/tasks", "")
	require.Equal(t, http.StatusOK, status, body)
	lines, _ = observerAuditLines(t, &logs)
	require.Equal(t, []observerAuditLine{expect("GET /api/v1/tasks", http.StatusOK, &authorized)}, lines)

	status, _ = f.request(t, http.MethodHead, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusOK, status)
	lines, _ = observerAuditLines(t, &logs)
	headLine := expect("GET /api/v1/tasks/:id", http.StatusOK, &authorized)
	headLine.Method = http.MethodHead
	require.Equal(t, []observerAuditLine{headLine}, lines, "a HEAD read is audited with its own method")

	f.allowReviews(false)
	status, body = f.request(t, http.MethodGet, "/api/v1/tasks/protected/events", "")
	require.Equal(t, http.StatusForbidden, status, body)
	lines, _ = observerAuditLines(t, &logs)
	require.Equal(t, []observerAuditLine{expect("GET /api/v1/tasks/:id/events", http.StatusForbidden, &denied)}, lines,
		"a refused attempt is counted")

	f.allowReviews(true)
	for _, path := range []string{"/api/v1/tasks/protected/children", "/api/v1/sessions", "/api/v1/tasks/protected?namespace=other"} {
		status, body = f.request(t, http.MethodGet, path, "")
		require.Equal(t, http.StatusForbidden, status, body)
		lines, _ = observerAuditLines(t, &logs)
		require.Empty(t, lines, "%s was not relaxed and keeps today's denial log", path)
	}
	status, body = f.request(t, http.MethodDelete, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusForbidden, status, body)
	lines, _ = observerAuditLines(t, &logs)
	require.Empty(t, lines)

	insider := newObserverFixture(t, "system:serviceaccount:default:viewer", testObserverList)
	insider.sequence = 1000
	status, body = insider.request(t, http.MethodGet, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusOK, status, body)
	lines, _ = observerAuditLines(t, &logs)
	require.Empty(t, lines, "a caller in the watched namespace is not relaxed")
}

func TestNamespaceIsolationObserverStreamIsAuditedWhenItOpens(t *testing.T) {
	var logs bytes.Buffer
	previousLog := log
	log = zap.New(zap.WriteTo(&logs))
	t.Cleanup(func() { log = previousLog })

	f := newObserverFixture(t, testObserverUsername, testObserverList)
	appendTestTaskEvent(t, f.store, "protected", events.ExecutionEventTypeTaskSucceeded)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/protected/stream", nil)
	request.Header.Set("Authorization", "Bearer fixture-"+t.Name())
	response, err := f.server.app.Test(request, fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer response.Body.Close() //nolint:errcheck
	_, _ = io.Copy(io.Discard, response.Body)
	require.Equal(t, http.StatusOK, response.StatusCode)
	lines, _ := observerAuditLines(t, &logs)
	authorized := true
	require.Equal(t, []observerAuditLine{{Message: namespaceIsolationObserverAuditMessage, Username: testObserverUsername,
		IdentityNamespace: "audit", RequestedNamespace: "default", Method: http.MethodGet, Route: "/api/v1/tasks/:id/stream",
		RouteAuthorized: &authorized, Status: http.StatusOK}}, lines)
}

func replacingTaskEventHandlers(t *testing.T, eventStore store.ExecutionEventStore, name string, replaceAfter int32) *fiber.App {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	original := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: "uid-original"}}
	var gets atomic.Int32
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(original).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if task, ok := obj.(*corev1alpha1.Task); ok && gets.Add(1) > replaceAfter {
				task.UID = "uid-replacement"
			}
			return nil
		},
	}).Build()
	h := NewHandlers(HandlersConfig{Client: kube, ExecutionEventStore: eventStore})
	configureShortTaskEventStream(h)
	app := fiber.New()
	app.Get("/api/v1/tasks/:id/stream", h.StreamTaskEvents)
	return app
}

func appendStreamTestEvent(t *testing.T, eventStore store.ExecutionEventStore, name, summary string) {
	t.Helper()
	_, err := eventStore.AppendExecutionEvent(context.Background(), &store.ExecutionEvent{
		Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: name, TaskName: name,
		Type: events.ExecutionEventTypeToolCallCompleted, Severity: events.ExecutionEventSeverityInfo, Summary: summary,
	})
	require.NoError(t, err)
}

func TestStreamTaskEventsDropsEventsListedAcrossAReplacement(t *testing.T) {
	t.Parallel()
	eventStore := newExecutionEventClientForTest(t)
	app := replacingTaskEventHandlers(t, eventStore, "replaced-during-read", 1)
	appendStreamTestEvent(t, eventStore, "replaced-during-read", "replacement-only summary")
	body := doStreamRequestAllowUnexpectedEOF(t, app, "/api/v1/tasks/replaced-during-read/stream?namespace=default")
	require.NotContains(t, body, "replacement-only summary", "events listed while the Task was replaced must not be written")
	require.Contains(t, body, "event: stream_complete")
	require.Contains(t, body, "TaskDeleted")
}

func TestStreamTaskEventsEndsWhenTheAuthorizedTaskIsReplaced(t *testing.T) {
	t.Parallel()
	eventStore := newExecutionEventClientForTest(t)
	app := replacingTaskEventHandlers(t, eventStore, "replaced-later", 2)
	appendStreamTestEvent(t, eventStore, "replaced-later", "original summary")
	body := doStreamRequestAllowUnexpectedEOF(t, app, "/api/v1/tasks/replaced-later/stream?namespace=default")
	require.Contains(t, body, "original summary", "events read while the authorized Task was current are streamed")
	require.Contains(t, body, "event: stream_complete")
	require.Contains(t, body, "TaskDeleted", "the stream ends once its Task is replaced")
}

func TestStreamTaskEventsKeepsStreamingTheAuthorizedTask(t *testing.T) {
	t.Parallel()
	eventStore := newExecutionEventClientForTest(t)
	app := replacingTaskEventHandlers(t, eventStore, "kept", 1<<30)
	appendStreamTestEvent(t, eventStore, "kept", "original summary")
	appendTestTaskEvent(t, eventStore, "kept", events.ExecutionEventTypeTaskSucceeded)
	body := doStreamRequestAllowUnexpectedEOF(t, app, "/api/v1/tasks/kept/stream?namespace=default")
	require.Contains(t, body, "original summary", "a Task that keeps its UID streams its events")
	require.Contains(t, body, "event: stream_complete")
	require.NotContains(t, body, "TaskDeleted")
}

func TestNamespaceIsolationObserverAuditLogIgnoresTheDiagnosticLevel(t *testing.T) {
	var diagnostic, audit bytes.Buffer
	previousLog := log
	log = zap.New(zap.WriteTo(&diagnostic), zap.Level(zapcore.ErrorLevel))
	t.Cleanup(func() { log = previousLog })

	f := newObserverFixture(t, testObserverUsername, testObserverList)
	f.config.NamespaceIsolationObserverAuditLog = zap.New(zap.WriteTo(&audit))
	f.server = NewServer(f.kube, nil, f.config)
	f.sequence = 2000
	status, body := f.request(t, http.MethodGet, "/api/v1/tasks/protected", "")
	require.Equal(t, http.StatusOK, status, body)
	lines, _ := observerAuditLines(t, &audit)
	require.Len(t, lines, 1, "the audit line goes to the always-on audit logger")
	require.Equal(t, testObserverUsername, lines[0].Username)
	require.NotContains(t, diagnostic.String(), namespaceIsolationObserverAuditMessage)
}

func TestNamespaceIsolationObserverMCPToolsReplayTheirRESTRoutes(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t)
	f.user = authenticationv1.UserInfo{
		Username: testObserverUsername, UID: testObserverUsername + "-uid",
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:audit", "system:authenticated"},
		Extra:  map[string]authenticationv1.ExtraValue{"example.com/claims": {"a", "b"}},
	}
	observers, err := ParseNamespaceIsolationObservers(testObserverList, f.config.WatchNamespace)
	require.NoError(t, err)
	f.config.NamespaceIsolationObservers = observers
	f.server = NewServer(f.kube, nil, f.config)
	f.allowAll()

	read := f.mcpTool(t, mcpToolGetTask, map[string]any{"name": "protected"})
	require.False(t, read.IsError, read.Content)
	require.Contains(t, read.Content[0].Text, "protected")
	require.NotEmpty(t, f.reviews, "the replayed read is authorized by RBAC")
	for _, review := range f.reviews {
		f.requireIdentity(t, review)
		require.Equal(t, "default", review.ResourceAttributes.Namespace)
	}

	listed := f.mcpTool(t, mcpToolListTasks, map[string]any{})
	require.False(t, listed.IsError, listed.Content)
	require.Contains(t, listed.Content[0].Text, "protected")

	f.reviews = nil
	f.kubeCalls = 0
	before := f.changes(t)
	cancelled := f.mcpTool(t, mcpToolCancelTask, map[string]any{"name": "protected"})
	require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, cancelled))
	require.Contains(t, cancelled.Content[0].Text, "restricted to", "isolation, not RBAC, refuses the replayed write")
	require.Empty(t, f.reviews)
	require.Equal(t, before, f.changes(t))

	created := f.mcpTool(t, mcpToolCreateTask, map[string]any{"agent": "protected", "prompt": "placeholder", "taskType": "agent", "name": "created"})
	require.Equal(t, float64(http.StatusForbidden), mcpErrorStatus(t, created))
	require.Empty(t, f.reviews)
}

func TestTaskEvidenceReadsConfirmTheAuthorizedTaskUID(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	const name = "evidence"
	authorized := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: "uid-original"},
		Status:     corev1alpha1.TaskStatus{Phase: "Succeeded", ResultRef: &corev1alpha1.ResultReference{Available: true}},
	}
	live := authorized.DeepCopy()
	live.UID = "uid-replacement"
	storage := newExecutionEventClientForTest(t)
	require.NoError(t, storage.SaveResult(t.Context(), "default", name, []byte("replacement-only evidence")))
	require.NoError(t, storage.SavePlan(t.Context(), "default", name, &store.PlanState{Summary: "replacement-only evidence"}))
	appendStreamTestEvent(t, storage, name, "replacement-only evidence")
	require.NoError(t, storage.SaveArtifact(t.Context(), store.SaveArtifactRequest{
		Owner:    store.ArtifactOwner{Namespace: "default", TaskName: name, TaskUID: "uid-replacement"},
		Filename: "evidence.txt", ContentType: "text/plain", Data: []byte("replacement-only evidence"),
	}))

	for _, test := range []struct {
		name   string
		reader *corev1alpha1.Task
		status int
	}{
		{"replaced", live, http.StatusNotFound},
		{"current", authorized, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := NewHandlers(HandlersConfig{
				Client:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(authorized.DeepCopy()).Build(),
				APIReader:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.reader.DeepCopy()).Build(),
				ResultStore: storage, PlanStore: storage, ExecutionEventStore: storage, ArtifactStore: storage,
			})
			app := fiber.New()
			app.Get("/api/v1/tasks/:id", h.GetTask)
			app.Get("/api/v1/tasks/:id/logs", h.GetTaskLogs)
			app.Get("/api/v1/tasks/:id/events", h.ListTaskEvents)
			app.Get("/api/v1/tasks/:id/trace", h.GetTaskTrace)
			app.Get("/api/v1/tasks/:id/result", h.GetTaskResult)
			app.Get("/api/v1/tasks/:id/plan", h.GetTaskPlan)
			app.Get("/api/v1/tasks/:id/approvals", h.ListTaskApprovals)
			app.Get("/api/v1/tasks/:id/artifacts", h.ListTaskArtifacts)
			app.Get("/api/v1/tasks/:id/artifacts/:filename", h.DownloadTaskArtifact)
			for _, suffix := range []string{"", "/logs", "/events", "/trace", "/result", "/plan", "/approvals",
				"/artifacts", "/artifacts/evidence.txt"} {
				response, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+name+suffix+"?namespace=default", nil))
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, test.status, response.StatusCode, "%s: %s", suffix, body)
				if test.status == http.StatusNotFound {
					require.NotContains(t, string(body), "replacement-only evidence", suffix)
				}
			}
		})
	}
}

func TestTaskLoadAppliesAHPPrivacyToTheLoadedTask(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	turn := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "turn", UID: "uid-turn",
		Labels: map[string]string{labels.LabelAHPTurn: labels.LabelAHPTurnValue}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(turn).Build()
	h := NewHandlers(HandlersConfig{Client: kube, APIReader: kube})
	observers, err := ParseNamespaceIsolationObservers(testObserverList)
	require.NoError(t, err)
	for name, test := range map[string]struct {
		identity *UserInfo
		status   int
	}{
		"listed observer": {observers.observerIdentity(&UserInfo{Username: testObserverUsername, Namespace: "audit",
			AuthType: AuthTypeTokenReview}), http.StatusNotFound},
		"person": {&UserInfo{Username: "alice", Namespace: "default", AuthType: AuthTypeOIDC,
			Issuer: "https://issuer.example", Subject: "alice"}, http.StatusNotFound},
		"ServiceAccount in the watched namespace": {&UserInfo{Username: "system:serviceaccount:default:viewer",
			Namespace: "default", AuthType: AuthTypeTokenReview}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/load", func(c fiber.Ctx) error {
				c.Locals(UserInfoContextKey, test.identity)
				if _, err := h.taskAccess().loadReadable(c, "getTask", "default", "turn"); err != nil {
					return err
				}
				return c.SendStatus(http.StatusOK)
			})
			response, err := app.Test(httptest.NewRequest(http.MethodGet, "/load", nil))
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, test.status, response.StatusCode,
				"the Task a handler loads is checked for AHP privacy, not only the earlier lookup")
		})
	}
}
