package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storetest "github.com/orka-agents/orka/internal/store/storetest"
)

func TestHandlers_CreateTaskKubernetesRBACFailsClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		kubeClient *kubefake.Clientset
	}{
		{name: "missing clientset"},
		{name: "subject access review error", kubeClient: denyingSubjectAccessReviewClient(t, errors.New("sar unavailable"), nil)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			handlers := NewHandlers(HandlersConfig{Client: fakeClient, KubeClient: tt.kubeClient})
			app := fiber.New()
			app.Use(tokenReviewUserMiddleware(limitedTokenReviewUser("default")))
			app.Post("/tasks", handlers.CreateTask)

			resp := testJSONRequest(t, app, http.MethodPost, "/tasks", map[string]any{
				"name":  "fail-closed-task",
				"type":  "container",
				"image": "alpine:3.20",
			})
			require.Equal(t, http.StatusForbidden, resp.StatusCode)

			created := &corev1alpha1.Task{}
			err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "fail-closed-task", Namespace: "default"}, created)
			require.True(t, apierrors.IsNotFound(err), "failed authorization must not create a task")
		})
	}
}

func TestHandlers_CreateTaskWorkspaceClassUseChecksContextTokenCaller(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	reviewObserved := false
	kubeClient := denyingSubjectAccessReviewClient(t, nil, func(review *authorizationv1.SubjectAccessReview) {
		reviewObserved = true
		require.Equal(t, "https://issuer.orka.test#kontxt-user", review.Spec.User)
		require.Equal(t, []string{"https://issuer.orka.test#workspace-users"}, review.Spec.Groups)
		require.NotNil(t, review.Spec.ResourceAttributes)
		require.Equal(t, "default", review.Spec.ResourceAttributes.Namespace)
		require.Equal(t, "use", review.Spec.ResourceAttributes.Verb)
		require.Equal(t, workspacev1alpha1.GroupVersion.Group, review.Spec.ResourceAttributes.Group)
		require.Equal(t, workspacev1alpha1.GroupVersion.Version, review.Spec.ResourceAttributes.Version)
		require.Equal(t, "executionworkspaceclasses", review.Spec.ResourceAttributes.Resource)
		require.Equal(t, "coding-v1", review.Spec.ResourceAttributes.Name)
	})
	handlers := NewHandlers(HandlersConfig{Client: fakeClient, KubeClient: kubeClient})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, &UserInfo{
			Username: "kontxt-user",
			Issuer:   "https://issuer.orka.test",
			Subject:  "kontxt-user",
			Groups:   []string{"workspace-users"},
			AuthType: AuthTypeContextToken,
			ContextToken: &ContextToken{
				Issuer:  "https://issuer.orka.test",
				Subject: "kontxt-user",
			},
		})
		return c.Next()
	})
	app.Post("/tasks", handlers.CreateTask)

	resp := testJSONRequest(t, app, http.MethodPost, "/tasks", map[string]any{
		"name": "class-task",
		"spec": map[string]any{
			"type":  "agent",
			"image": "alpine:3.20",
			"execution": map[string]any{
				"workspace": map[string]any{
					"classRef": map[string]any{"name": "coding-v1"},
				},
			},
		},
	})
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.True(t, reviewObserved, "workspace class authorization must submit a SubjectAccessReview")

	created := &corev1alpha1.Task{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "class-task", Namespace: "default"}, created)
	require.True(t, apierrors.IsNotFound(err), "denied workspace class use must not create a task")
}

func TestHandlers_ToolWorkspaceClassUseChecksProxyCallerOnCreateAndUpdate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		method   string
		path     string
		objects  []runtime.Object
		response int
	}{
		{name: "create", method: http.MethodPost, path: "/tools", response: http.StatusForbidden},
		{
			name:   "update",
			method: http.MethodPut,
			path:   "/tools/workspace-tool",
			objects: []runtime.Object{&corev1alpha1.Tool{
				ObjectMeta: metav1.ObjectMeta{Name: "workspace-tool", Namespace: "default"},
				Spec: corev1alpha1.ToolSpec{
					Description: "existing",
					HTTP:        &corev1alpha1.HTTPExecution{URL: "https://example.test/tool"},
				},
			}},
			response: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tt.objects...).Build()
			reviewObserved := false
			kubeClient := denyingSubjectAccessReviewClient(t, nil, func(review *authorizationv1.SubjectAccessReview) {
				reviewObserved = true
				require.Equal(t, "https://idp.orka.test#oidc-user", review.Spec.User)
				require.NotNil(t, review.Spec.ResourceAttributes)
				require.Equal(t, "default", review.Spec.ResourceAttributes.Namespace)
				require.Equal(t, "use", review.Spec.ResourceAttributes.Verb)
				require.Equal(t, workspacev1alpha1.GroupVersion.Group, review.Spec.ResourceAttributes.Group)
				require.Equal(t, "executionworkspaceclasses", review.Spec.ResourceAttributes.Resource)
				require.Equal(t, "service-v1", review.Spec.ResourceAttributes.Name)
			})
			handlers := NewHandlers(HandlersConfig{Client: fakeClient, KubeClient: kubeClient})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(UserInfoContextKey, &UserInfo{
					Username: "oidc-user",
					Issuer:   "https://idp.orka.test",
					Subject:  "oidc-user",
					AuthType: AuthTypeOIDC,
				})
				return c.Next()
			})
			app.Post("/tools", handlers.CreateTool)
			app.Put("/tools/:name", handlers.UpdateTool)

			resp := testJSONRequest(t, app, tt.method, tt.path, map[string]any{
				"name": "workspace-tool",
				"spec": map[string]any{
					"description": "workspace service",
					"mcp": map[string]any{
						"workspace": map[string]any{
							"classRef": map[string]any{"name": "service-v1"},
							"port":     8080,
						},
					},
				},
			})
			require.Equal(t, tt.response, resp.StatusCode)
			require.True(t, reviewObserved, "tool workspace class authorization must submit a SubjectAccessReview")
		})
	}
}

func TestForkTaskRequiresKubernetesRBACForTokenReviewUser(t *testing.T) {
	t.Parallel()
	eventStore := storetest.NewFakeExecutionEventStore()
	appendTestTaskEvent(t, eventStore, "source-task", events.ExecutionEventTypeTaskStarted)
	source := testTask("default", "source-task")
	source.Spec.Type = corev1alpha1.TaskTypeAgent
	h, app := setupTaskEventHandlers(t, eventStore, source)
	h.clientset = denyingSubjectAccessReviewClient(t, nil, func(review *authorizationv1.SubjectAccessReview) {
		require.Equal(t, "system:serviceaccount:default:limited", review.Spec.User)
		require.NotNil(t, review.Spec.ResourceAttributes)
		require.Equal(t, "default", review.Spec.ResourceAttributes.Namespace)
		require.Equal(t, "create", review.Spec.ResourceAttributes.Verb)
		require.Equal(t, corev1alpha1.GroupVersion.Group, review.Spec.ResourceAttributes.Group)
		require.Equal(t, "tasks", review.Spec.ResourceAttributes.Resource)
	})
	app.Use(tokenReviewUserMiddleware(limitedTokenReviewUser("default")))
	app.Post("/api/v1/tasks/:id/fork", h.ForkTask)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/source-task/fork?namespace=default", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, h.client.List(context.Background(), tasks, client.InNamespace("default")))
	require.Len(t, tasks.Items, 1, "denied fork should leave only the source task")
	require.Equal(t, "source-task", tasks.Items[0].Name)
}

func TestAuthorizeAndStampToolTaskCreateRequiresKubernetesRBACForTokenReviewUser(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "tool-task", Namespace: "default"},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
	}

	err := authorizeAndStampToolTaskCreate(
		context.Background(),
		fakeClient,
		denyingSubjectAccessReviewClient(t, nil, nil),
		nil,
		ContextTokenAuthorizationConfig{},
		"chatToolCreateTask",
		limitedTokenReviewUser("default"),
		task,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not authorized to create tasks")
}

func TestCreateManualSecurityScanRequiresKubernetesRBACForTaskCreate(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan-1", Namespace: "demo"},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL:          securityTestRepoURL,
			Branch:           "main",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	analysisAgent := securityRuntimeTestAgent(scan.Spec.AnalysisAgentRef.Name)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryScan{}).
		WithRuntimeObjects(scan, analysisAgent).
		Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	securityStore := testStorageClient(sqlite.NewStore(db, ":memory:"))
	handlers := NewHandlers(HandlersConfig{
		Client:        fakeClient,
		SecurityStore: securityStore,
		KubeClient:    denyingSubjectAccessReviewClient(t, nil, nil),
	})
	app := fiber.New()
	app.Use(tokenReviewUserMiddleware(limitedTokenReviewUser("demo")))
	app.Post("/security/repositories/:name/scans", handlers.CreateManualSecurityScan)

	req := httptest.NewRequest(http.MethodPost, "/security/repositories/scan-1/scans?namespace=demo", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, fakeClient.List(context.Background(), tasks, client.InNamespace("demo")))
	require.Empty(t, tasks.Items, "denied security scan should not create a task")

	runs, _, err := securityStore.ListScanRuns(context.Background(), "demo", "scan-1", 10, "")
	require.NoError(t, err)
	require.Empty(t, runs, "denied security scan should not create a scan run")
}

func denyingSubjectAccessReviewClient(t *testing.T, reviewErr error, assertReview func(*authorizationv1.SubjectAccessReview)) *kubefake.Clientset {
	t.Helper()
	kubeClient := kubefake.NewSimpleClientset()
	kubeClient.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction := action.(k8stesting.CreateAction)
		review := createAction.GetObject().(*authorizationv1.SubjectAccessReview)
		if assertReview != nil {
			assertReview(review)
		}
		if reviewErr != nil {
			return true, nil, reviewErr
		}
		review.Status.Allowed = false
		return true, review, nil
	})
	return kubeClient
}

func limitedTokenReviewUser(namespace string) *UserInfo {
	return &UserInfo{
		Username:  "system:serviceaccount:" + namespace + ":limited",
		Groups:    []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace},
		Namespace: namespace,
		AuthType:  AuthTypeTokenReview,
	}
}

func tokenReviewUserMiddleware(userInfo *UserInfo) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, userInfo)
		return c.Next()
	}
}

func TestHandlers_CreateTaskRejectsClasslessWorkspace(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	handlers := NewHandlers(HandlersConfig{Client: fakeClient})
	app := fiber.New()
	app.Post("/tasks", handlers.CreateTask)
	for _, workspace := range []map[string]any{
		{}, {"classRef": nil}, {"classRef": map[string]any{}}, {"classRef": map[string]any{"name": ""}},
		{"enabled": true, "provider": "substrate", "templateRef": map[string]any{"name": "infra"}},
	} {
		resp := testJSONRequest(t, app, http.MethodPost, "/tasks", map[string]any{"name": "class-required", "spec": map[string]any{"type": "agent", "execution": map[string]any{"workspace": workspace}}})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}
	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, fakeClient.List(t.Context(), tasks))
	require.Empty(t, tasks.Items)
}

func TestAuthorizeTaskMemoryConsolidationReviewsTheCanonicalIdentity(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "consolidate", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI,
			AI: &corev1alpha1.AISpec{MemoryConsolidation: &corev1alpha1.MemoryConsolidationSpec{}}}}
	review := func(userInfo *UserInfo) []authorizationv1.SubjectAccessReviewSpec {
		t.Helper()
		var specs []authorizationv1.SubjectAccessReviewSpec
		clientset := kubefake.NewSimpleClientset()
		clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			specs = append(specs, sar.Spec)
			sar.Status.Allowed = true
			return true, sar, nil
		})
		require.NoError(t, authorizeTaskMemoryConsolidation(context.Background(), clientset, userInfo, task))
		return specs
	}

	for _, authType := range []string{AuthTypeOIDC, AuthTypeContextToken} {
		specs := review(&UserInfo{AuthType: authType, Username: "cluster-admin", Issuer: "https://issuer.example",
			Subject: "subject-1", Groups: []string{"system:masters"}})
		require.Len(t, specs, 4)
		for _, spec := range specs {
			require.Equal(t, "https://issuer.example#subject-1", spec.User, "%s: never the chosen display name", authType)
			require.Equal(t, []string{"https://issuer.example#system:masters"}, spec.Groups, "%s: groups carry the issuer", authType)
		}
	}
	specs := review(&UserInfo{AuthType: AuthTypeTokenReview, Username: "system:serviceaccount:default:curator", UID: "uid",
		Groups: []string{"system:serviceaccounts"}})
	require.Equal(t, "system:serviceaccount:default:curator", specs[0].User, "a TokenReview user is as Kubernetes authenticated it")
	require.Equal(t, []string{"system:serviceaccounts"}, specs[0].Groups)

	clientset := kubefake.NewSimpleClientset()
	require.Error(t, authorizeTaskMemoryConsolidation(context.Background(), clientset,
		&UserInfo{AuthType: AuthTypeOIDC, Username: "cluster-admin"}, task), "an OIDC caller without issuer and subject is refused")
}

func TestHandlers_RepositoryScanSandboxWorkspaceClassUseAuthorization(t *testing.T) {
	const (
		scanNS    = "demo"
		scanName  = "sandbox-scan"
		className = "gvisor-sandbox"
		pocImage  = "ghcr.io/orka-agents/test@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	payload := map[string]any{
		"name":      scanName,
		"namespace": scanNS,
		"spec": map[string]any{
			"repoURL":          "https://github.com/orka-agents/example",
			"branch":           "main",
			"analysisAgentRef": map[string]any{"name": "codex-sec"},
			"pocExecution": map[string]any{
				"image":                    pocImage,
				"sandboxWorkspaceClassRef": map[string]any{"name": className},
			},
		},
	}

	cases := []struct {
		name         string
		method       string
		path         string
		withExisting bool
		allowed      bool
		reviewErr    error
		wantStatus   int
	}{
		{name: "create allowed", method: http.MethodPost, path: "/security/scans", allowed: true, wantStatus: http.StatusCreated},
		{name: "create denied", method: http.MethodPost, path: "/security/scans", allowed: false, wantStatus: http.StatusForbidden},
		{name: "create review error", method: http.MethodPost, path: "/security/scans", reviewErr: errors.New("sar unavailable"), wantStatus: http.StatusForbidden},
		{name: "update allowed", method: http.MethodPut, path: "/security/scans/" + scanName + "?namespace=" + scanNS, withExisting: true, allowed: true, wantStatus: http.StatusOK},
		{name: "update denied", method: http.MethodPut, path: "/security/scans/" + scanName + "?namespace=" + scanNS, withExisting: true, allowed: false, wantStatus: http.StatusForbidden},
		{name: "update review error", method: http.MethodPut, path: "/security/scans/" + scanName + "?namespace=" + scanNS, withExisting: true, reviewErr: errors.New("sar unavailable"), wantStatus: http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sarObserved *authorizationv1.SubjectAccessReviewSpec
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				&corev1alpha1.Agent{
					ObjectMeta: metav1.ObjectMeta{Name: "codex-sec", Namespace: scanNS},
					Spec: corev1alpha1.AgentSpec{
						Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
					},
				},
			)
			if tc.withExisting {
				builder = builder.WithObjects(&corev1alpha1.RepositoryScan{
					ObjectMeta: metav1.ObjectMeta{Name: scanName, Namespace: scanNS},
					Spec: corev1alpha1.RepositoryScanSpec{
						RepoURL:          "https://github.com/orka-agents/example",
						Branch:           "main",
						AnalysisAgentRef: corev1alpha1.AgentReference{Name: "codex-sec"},
					},
				})
			}
			fakeClient := builder.Build()
			kubeClient := kubefake.NewSimpleClientset()
			kubeClient.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				sarObserved = sar.Spec.DeepCopy()
				if tc.reviewErr != nil {
					return true, nil, tc.reviewErr
				}
				sar.Status.Allowed = tc.allowed
				return true, sar, nil
			})
			handlers := NewHandlers(HandlersConfig{Client: fakeClient, KubeClient: kubeClient})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(UserInfoContextKey, &UserInfo{
					Username: "kontxt-user",
					Issuer:   "https://issuer.orka.test",
					Subject:  "kontxt-user",
					Groups:   []string{"security-team"},
					AuthType: AuthTypeContextToken,
					ContextToken: &ContextToken{
						Issuer:  "https://issuer.orka.test",
						Subject: "kontxt-user",
					},
				})
				return c.Next()
			})
			app.Post("/security/scans", handlers.CreateRepositoryScan)
			app.Put("/security/scans/:name", handlers.UpdateRepositoryScan)

			resp := testJSONRequest(t, app, tc.method, tc.path, payload)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.NoError(t, resp.Body.Close())

			require.NotNil(t, sarObserved)
			require.Equal(t, "https://issuer.orka.test#kontxt-user", sarObserved.User)
			require.Equal(t, []string{"https://issuer.orka.test#security-team"}, sarObserved.Groups)
			require.NotNil(t, sarObserved.ResourceAttributes)
			require.Equal(t, scanNS, sarObserved.ResourceAttributes.Namespace)
			require.Equal(t, "use", sarObserved.ResourceAttributes.Verb)
			require.Equal(t, workspacev1alpha1.GroupVersion.Group, sarObserved.ResourceAttributes.Group)
			require.Equal(t, "executionworkspaceclasses", sarObserved.ResourceAttributes.Resource)
			require.Equal(t, className, sarObserved.ResourceAttributes.Name)

			stored := &corev1alpha1.RepositoryScan{}
			err := fakeClient.Get(context.Background(), types.NamespacedName{Name: scanName, Namespace: scanNS}, stored)
			if tc.allowed && tc.reviewErr == nil {
				require.NoError(t, err)
				require.NotNil(t, stored.Spec.PoCExecution)
				require.NotNil(t, stored.Spec.PoCExecution.SandboxWorkspaceClassRef)
				require.Equal(t, className, stored.Spec.PoCExecution.SandboxWorkspaceClassRef.Name)
			} else if !tc.withExisting {
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				require.Nil(t, stored.Spec.PoCExecution)
			}
		})
	}

	t.Run("oidc issuer-qualified grant and collision resistance", func(t *testing.T) {
		scan := &corev1alpha1.RepositoryScan{
			ObjectMeta: metav1.ObjectMeta{Name: scanName, Namespace: scanNS},
			Spec: corev1alpha1.RepositoryScanSpec{
				PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
					Image:                    pocImage,
					SandboxWorkspaceClassRef: &corev1alpha1.WorkspaceClassReference{Name: className},
				},
			},
		}
		var observed *authorizationv1.SubjectAccessReviewSpec
		kubeClient := kubefake.NewSimpleClientset()
		kubeClient.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			observed = sar.Spec.DeepCopy()
			sar.Status.Allowed = sar.Spec.User == "https://idp.example.com#sub-123" &&
				len(sar.Spec.Groups) == 1 && sar.Spec.Groups[0] == "https://idp.example.com#system:masters"
			return true, sar, nil
		})

		err := authorizeRepositoryScanSandboxWorkspaceClassUse(context.Background(), kubeClient, &UserInfo{
			AuthType: AuthTypeOIDC,
			Username: "cluster-admin",
			Issuer:   "https://idp.example.com",
			Subject:  "sub-123",
			Groups:   []string{"system:masters"},
		}, scan)
		require.NoError(t, err)
		require.NotNil(t, observed)
		require.Equal(t, "https://idp.example.com#sub-123", observed.User)
		require.Equal(t, []string{"https://idp.example.com#system:masters"}, observed.Groups)

		observed = nil
		err = authorizeRepositoryScanSandboxWorkspaceClassUse(context.Background(), kubeClient, &UserInfo{
			AuthType: AuthTypeOIDC,
			Username: "cluster-admin",
			Groups:   []string{"system:masters"},
		}, scan)
		require.Error(t, err)
		require.Nil(t, observed)
	})

	t.Run("manual scan denies caller without sandbox workspace class use", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, corev1alpha1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "codex-sec", Namespace: scanNS},
				Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex}},
			},
			&corev1alpha1.RepositoryScan{
				ObjectMeta: metav1.ObjectMeta{Name: scanName, Namespace: scanNS},
				Spec: corev1alpha1.RepositoryScanSpec{
					RepoURL:          "https://github.com/orka-agents/example",
					Branch:           "main",
					AnalysisAgentRef: corev1alpha1.AgentReference{Name: "codex-sec"},
					PoCExecution: &corev1alpha1.RepositoryScanPoCExecutionSpec{
						Image:                    pocImage,
						SandboxWorkspaceClassRef: &corev1alpha1.WorkspaceClassReference{Name: className},
					},
				},
			},
		).Build()
		classChecked := false
		kubeClient := kubefake.NewSimpleClientset()
		kubeClient.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			if sar.Spec.ResourceAttributes != nil && sar.Spec.ResourceAttributes.Resource == "executionworkspaceclasses" {
				classChecked = true
				sar.Status.Allowed = false
				return true, sar, nil
			}
			sar.Status.Allowed = true
			return true, sar, nil
		})
		handlers := NewHandlers(HandlersConfig{Client: fakeClient, KubeClient: kubeClient})
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Locals(UserInfoContextKey, &UserInfo{
				Username: "kontxt-user",
				Issuer:   "https://issuer.orka.test",
				Subject:  "kontxt-user",
				AuthType: AuthTypeContextToken,
				ContextToken: &ContextToken{
					Issuer:  "https://issuer.orka.test",
					Subject: "kontxt-user",
				},
			})
			return c.Next()
		})
		app.Post("/security/repositories/:name/scans", handlers.CreateManualSecurityScan)

		resp := testJSONRequest(t, app, http.MethodPost, "/security/repositories/"+scanName+"/scans?namespace="+scanNS, nil)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
		require.True(t, classChecked, "manual scan must check executionworkspaceclasses use")
	})
}
