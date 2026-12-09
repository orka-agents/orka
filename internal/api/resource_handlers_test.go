package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type recordingResourceReader struct {
	client.Reader
	getCalls         int
	resourceVersions []string
}

func (r *recordingResourceReader) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	r.getCalls++
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	r.resourceVersions = append(r.resourceVersions, obj.GetResourceVersion())
	return nil
}

func TestHandlers_ProviderCRUD(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Get("/providers", handlers.ListProviders)
	app.Post("/providers", handlers.CreateProvider)
	app.Get("/providers/:name", handlers.GetProvider)
	app.Put("/providers/:name", handlers.UpdateProvider)
	app.Delete("/providers/:name", handlers.DeleteProvider)

	createBody := map[string]any{
		"metadata": map[string]any{
			"name":        "openai",
			"namespace":   "default",
			"labels":      map[string]any{"app.kubernetes.io/name": "orka"},
			"annotations": map[string]any{"example.com/source": "cli"},
		},
		"spec": map[string]any{
			"type":         "openai",
			"defaultModel": "gpt-4o-mini",
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/providers", createBody)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = testJSONRequest(t, app, http.MethodGet, "/providers/openai", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got corev1alpha1.Provider
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(t, "gpt-4o-mini", got.Spec.DefaultModel)
	require.Equal(t, map[string]string{"app.kubernetes.io/name": "orka"}, got.Labels)
	require.Equal(t, map[string]string{"example.com/source": "cli"}, got.Annotations)

	updateBody := map[string]any{
		"spec": map[string]any{
			"type":         "openai",
			"defaultModel": "gpt-4.1",
		},
	}
	resp = testJSONRequest(t, app, http.MethodPut, "/providers/openai", updateBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(t, "gpt-4.1", got.Spec.DefaultModel)

	resp = testJSONRequest(t, app, http.MethodGet, "/providers", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list ListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))

	resp = testJSONRequest(t, app, http.MethodDelete, "/providers/openai", nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestHandlers_ProviderUpdatePreservesExistingBaseURL(t *testing.T) {
	t.Parallel()
	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-provider", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type:         corev1alpha1.ProviderTypeOpenAI,
			BaseURL:      "https://proxy.example/v1",
			DefaultModel: "gpt-4o-mini",
		},
	}
	handlers, app := setupTestHandlersWithObjects(provider)
	app.Put("/providers/:name", handlers.UpdateProvider)

	resp := testJSONRequest(t, app, http.MethodPut, "/providers/proxy-provider", map[string]any{
		"spec": map[string]any{
			"type":         "openai",
			"baseURL":      "https://proxy.example/v1",
			"defaultModel": "gpt-4.1",
		},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var updated corev1alpha1.Provider
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&updated))
	require.Equal(t, "https://proxy.example/v1", updated.Spec.BaseURL)
	require.Equal(t, "gpt-4.1", updated.Spec.DefaultModel)

	resp = testJSONRequest(t, app, http.MethodPut, "/providers/proxy-provider", map[string]any{
		"spec": map[string]any{
			"type":         "openai",
			"baseURL":      "https://other-proxy.example/v1",
			"defaultModel": "gpt-4.1",
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestHandlers_UpdateProviderRetriesStatusOnlyConflictWithFreshRead(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "proxy-provider",
			Namespace:  "default",
			UID:        types.UID("provider-uid"),
			Generation: 1,
		},
		Spec: corev1alpha1.ProviderSpec{
			Type:         corev1alpha1.ProviderTypeOpenAI,
			BaseURL:      "https://proxy.example/v1",
			DefaultModel: "gpt-4o-mini",
		},
	}
	updateCalls := 0
	var updateVersions []string
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Provider{}).
		WithObjects(provider).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				updateVersions = append(updateVersions, obj.GetResourceVersion())
				if updateCalls == 1 {
					current := &corev1alpha1.Provider{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					current.Status.Ready = true
					current.Status.Message = "credentials validated"
					if err := c.Status().Update(ctx, current); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "providers"},
						obj.GetName(),
						errors.New("status update advanced resource version"),
					)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	reader := &recordingResourceReader{Reader: kubeClient}
	handlers := NewHandlers(HandlersConfig{Client: kubeClient, APIReader: reader})
	app := fiber.New()
	app.Put("/providers/:name", handlers.UpdateProvider)

	resp := testJSONRequest(t, app, http.MethodPut, "/providers/proxy-provider", map[string]any{
		"spec": map[string]any{
			"type":         "openai",
			"defaultModel": "gpt-4.1",
		},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 2, updateCalls)
	require.Equal(t, 2, reader.getCalls)
	require.Len(t, reader.resourceVersions, 2)
	require.NotEqual(t, reader.resourceVersions[0], reader.resourceVersions[1])
	require.Equal(t, reader.resourceVersions, updateVersions)

	updated := &corev1alpha1.Provider{}
	require.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(provider), updated))
	require.Equal(t, "gpt-4.1", updated.Spec.DefaultModel)
	require.Equal(t, "https://proxy.example/v1", updated.Spec.BaseURL)
	require.True(t, updated.Status.Ready)
	require.Equal(t, "credentials validated", updated.Status.Message)
}

func TestHandlers_UpdateProviderRejectsConcurrentSpecEdit(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "proxy-provider",
			Namespace:  "default",
			UID:        types.UID("provider-uid"),
			Generation: 1,
		},
		Spec: corev1alpha1.ProviderSpec{
			Type:         corev1alpha1.ProviderTypeOpenAI,
			BaseURL:      "https://proxy.example/v1",
			DefaultModel: "gpt-4o-mini",
		},
	}
	updateCalls := 0
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(provider).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				if updateCalls == 1 {
					current := &corev1alpha1.Provider{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					current.Generation++
					current.Spec.BaseURL = "https://concurrent-proxy.example/v1"
					current.Spec.DefaultModel = "gpt-4.1-mini"
					if err := c.Update(ctx, current, opts...); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "providers"},
						obj.GetName(),
						errors.New("spec update advanced resource version"),
					)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	reader := &recordingResourceReader{Reader: kubeClient}
	handlers := NewHandlers(HandlersConfig{Client: kubeClient, APIReader: reader})
	app := fiber.New()
	app.Put("/providers/:name", handlers.UpdateProvider)

	resp := testJSONRequest(t, app, http.MethodPut, "/providers/proxy-provider", map[string]any{
		"spec": map[string]any{
			"type":         "openai",
			"defaultModel": "gpt-4.1",
		},
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, 1, updateCalls)
	require.Equal(t, 2, reader.getCalls)

	updated := &corev1alpha1.Provider{}
	require.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(provider), updated))
	require.Equal(t, int64(2), updated.Generation)
	require.Equal(t, "gpt-4.1-mini", updated.Spec.DefaultModel)
	require.Equal(t, "https://concurrent-proxy.example/v1", updated.Spec.BaseURL)
}

func TestHandlers_ToolWriteRejectsBuiltInAndCRUD(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tools", handlers.CreateTool)
	app.Put("/tools/:name", handlers.UpdateTool)
	app.Delete("/tools/:name", handlers.DeleteTool)
	app.Get("/tools/:name", handlers.GetTool)

	builtinResp := testJSONRequest(t, app, http.MethodPost, "/tools", map[string]any{
		"name": "web_search",
		"spec": map[string]any{"description": "x"},
	})
	require.Equal(t, http.StatusConflict, builtinResp.StatusCode)

	body := map[string]any{
		"name": "http-tool",
		"spec": map[string]any{
			"description": "call service",
			"http":        map[string]any{"url": "https://example.com/tool", "method": "POST"},
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/tools", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	update := map[string]any{
		"spec": map[string]any{
			"description": "updated",
			"http":        map[string]any{"url": "https://example.com/new"},
		},
	}
	resp = testJSONRequest(t, app, http.MethodPut, "/tools/http-tool", update)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp = testJSONRequest(t, app, http.MethodGet, "/tools/http-tool", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var tool corev1alpha1.Tool
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&tool))
	require.Equal(t, "updated", tool.Spec.Description)

	resp = testJSONRequest(t, app, http.MethodDelete, "/tools/http-tool", nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestHandlers_UpdateToolRetriesStatusOnlyConflictWithFreshRead(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "http-tool", Namespace: "default"},
		Spec: corev1alpha1.ToolSpec{
			Description: "original",
			HTTP: &corev1alpha1.HTTPExecution{
				URL:    "https://example.com/original",
				Method: http.MethodPost,
			},
		},
	}
	updateCalls := 0
	var updateVersions []string
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Tool{}).
		WithObjects(tool).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				updateVersions = append(updateVersions, obj.GetResourceVersion())
				if updateCalls == 1 {
					current := &corev1alpha1.Tool{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					current.Status.Available = true
					current.Status.Error = "health check completed"
					if err := c.Status().Update(ctx, current); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "tools"},
						obj.GetName(),
						errors.New("status update advanced resource version"),
					)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	reader := &recordingResourceReader{Reader: kubeClient}
	handlers := NewHandlers(HandlersConfig{Client: kubeClient, APIReader: reader})
	app := fiber.New()
	app.Put("/tools/:name", handlers.UpdateTool)

	resp := testJSONRequest(t, app, http.MethodPut, "/tools/http-tool", map[string]any{
		"spec": map[string]any{
			"description": "updated",
			"http": map[string]any{
				"url":    "https://example.com/updated",
				"method": http.MethodPost,
			},
		},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 2, updateCalls)
	require.Equal(t, 2, reader.getCalls)
	require.Len(t, reader.resourceVersions, 2)
	require.NotEqual(t, reader.resourceVersions[0], reader.resourceVersions[1])
	require.Equal(t, reader.resourceVersions, updateVersions)

	updated := &corev1alpha1.Tool{}
	require.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(tool), updated))
	require.Equal(t, "updated", updated.Spec.Description)
	require.Equal(t, "https://example.com/updated", updated.Spec.HTTP.URL)
	require.True(t, updated.Status.Available)
	require.Equal(t, "health check completed", updated.Status.Error)
}

func TestHandlers_UpdateToolRejectsConcurrentSpecEdit(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))

	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "http-tool", Namespace: "default", Generation: 1},
		Spec: corev1alpha1.ToolSpec{
			Description: "original",
			HTTP:        &corev1alpha1.HTTPExecution{URL: "https://example.com/original"},
		},
	}
	updateCalls := 0
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tool).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				if updateCalls == 1 {
					current := &corev1alpha1.Tool{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					current.Generation++
					current.Spec.Description = "concurrent edit"
					current.Spec.HTTP.URL = "https://example.com/concurrent"
					if err := c.Update(ctx, current, opts...); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "tools"},
						obj.GetName(),
						errors.New("spec update advanced resource version"),
					)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	reader := &recordingResourceReader{Reader: kubeClient}
	handlers := NewHandlers(HandlersConfig{Client: kubeClient, APIReader: reader})
	app := fiber.New()
	app.Put("/tools/:name", handlers.UpdateTool)

	resp := testJSONRequest(t, app, http.MethodPut, "/tools/http-tool", map[string]any{
		"spec": map[string]any{
			"description": "requested update",
			"http":        map[string]any{"url": "https://example.com/requested"},
		},
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, 1, updateCalls)
	require.Equal(t, 2, reader.getCalls)
	require.Len(t, reader.resourceVersions, 2)
	require.NotEqual(t, reader.resourceVersions[0], reader.resourceVersions[1])

	updated := &corev1alpha1.Tool{}
	require.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(tool), updated))
	require.Equal(t, int64(2), updated.Generation)
	require.Equal(t, "concurrent edit", updated.Spec.Description)
	require.Equal(t, "https://example.com/concurrent", updated.Spec.HTTP.URL)
}

func TestHandlers_ResourceUpdateExhaustedConflictReturnsConflict(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		path     string
		resource string
		object   client.Object
		body     map[string]any
		register func(*fiber.App, *Handlers)
	}{
		{
			name:     "provider",
			path:     "/providers/openai",
			resource: "providers",
			object: &corev1alpha1.Provider{
				ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "default"},
				Spec: corev1alpha1.ProviderSpec{
					Type:         corev1alpha1.ProviderTypeOpenAI,
					DefaultModel: "gpt-4o-mini",
				},
			},
			body: map[string]any{
				"spec": map[string]any{"type": "openai", "defaultModel": "gpt-4.1"},
			},
			register: func(app *fiber.App, handlers *Handlers) {
				app.Put("/providers/:name", handlers.UpdateProvider)
			},
		},
		{
			name:     "tool",
			path:     "/tools/http-tool",
			resource: "tools",
			object: &corev1alpha1.Tool{
				ObjectMeta: metav1.ObjectMeta{Name: "http-tool", Namespace: "default"},
				Spec: corev1alpha1.ToolSpec{
					Description: "original",
					HTTP:        &corev1alpha1.HTTPExecution{URL: "https://example.com/original"},
				},
			},
			body: map[string]any{
				"spec": map[string]any{
					"description": "updated",
					"http":        map[string]any{"url": "https://example.com/updated"},
				},
			},
			register: func(app *fiber.App, handlers *Handlers) {
				app.Put("/tools/:name", handlers.UpdateTool)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))

			updateCalls := 0
			kubeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.object).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
						updateCalls++
						return apierrors.NewConflict(
							schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: tt.resource},
							obj.GetName(),
							errors.New("resource remains busy"),
						)
					},
				}).
				Build()
			reader := &recordingResourceReader{Reader: kubeClient}
			handlers := NewHandlers(HandlersConfig{Client: kubeClient, APIReader: reader})
			app := fiber.New()
			tt.register(app, handlers)

			resp := testJSONRequest(t, app, http.MethodPut, tt.path, tt.body)
			require.Equal(t, http.StatusConflict, resp.StatusCode)
			require.Greater(t, updateCalls, 1)
			require.Equal(t, updateCalls, reader.getCalls)
		})
	}
}

func TestHandlers_SubstrateActorPoolCRUD(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Get("/substrate-actor-pools", handlers.ListSubstrateActorPools)
	app.Post("/substrate-actor-pools", handlers.CreateSubstrateActorPool)
	app.Get("/substrate-actor-pools/:name", handlers.GetSubstrateActorPool)
	app.Put("/substrate-actor-pools/:name", handlers.UpdateSubstrateActorPool)
	app.Delete("/substrate-actor-pools/:name", handlers.DeleteSubstrateActorPool)

	body := map[string]any{
		"metadata": map[string]any{"name": "pool-a"},
		"spec": map[string]any{
			"templateRef":  map[string]any{"name": "template-a"},
			"targetActors": 2,
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/substrate-actor-pools", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = testJSONRequest(t, app, http.MethodGet, "/substrate-actor-pools/pool-a", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var pool corev1alpha1.SubstrateActorPool
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pool))
	require.Equal(t, int32(2), pool.Spec.TargetActors)

	update := map[string]any{
		"spec": map[string]any{
			"templateRef":  map[string]any{"name": "template-a"},
			"targetActors": 3,
		},
	}
	resp = testJSONRequest(t, app, http.MethodPut, "/substrate-actor-pools/pool-a", update)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp = testJSONRequest(t, app, http.MethodDelete, "/substrate-actor-pools/pool-a", nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestServer_HandleAuthWhoAmI_Sanitized(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	server := &Server{app: app}
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, &UserInfo{
			Username:  "alice",
			UID:       "uid-1",
			Groups:    []string{"devs"},
			Namespace: "team-a",
			AuthType:  AuthTypeContextToken,
			Subject:   "subj",
			Issuer:    "issuer",
			ContextToken: &ContextToken{
				Profile:            "transaction-token",
				TransactionID:      "txn-1",
				Scope:              "orka:tasks:get",
				Scopes:             []string{"orka:tasks:get"},
				RequestingWorkload: "worker-a",
				Claims:             map[string]any{"secret": "do-not-print"},
				TransactionContext: map[string]any{"token": "do-not-print"},
			},
		})
		return c.Next()
	})
	app.Get("/auth/whoami", server.handleAuthWhoAmI)

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/auth/whoami", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Equal(t, "alice", body["username"])
	raw, _ := json.Marshal(body)
	require.NotContains(t, string(raw), "do-not-print")
}

func testJSONRequest(t *testing.T, app *fiber.App, method, path string, body any) *http.Response {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.Test(req)
	require.NoError(t, err)
	return resp
}

func TestHandlers_CreateTask_KubernetesStyleManifest(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tasks", handlers.CreateTask)
	body := map[string]any{
		"apiVersion": "core.orka.ai/v1alpha1",
		"kind":       "Task",
		"metadata": map[string]any{
			"name":        "manifest-task",
			"namespace":   "default",
			"labels":      map[string]any{"app.kubernetes.io/name": "orka-task"},
			"annotations": map[string]any{"example.com/source": "cli"},
		},
		"spec": map[string]any{
			"type":    "container",
			"image":   "alpine:3.20",
			"command": []string{"echo"},
			"args":    []string{"hello"},
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/tasks", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var task corev1alpha1.Task
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&task))
	require.Equal(t, "manifest-task", task.Name)
	require.Equal(t, corev1alpha1.TaskTypeContainer, task.Spec.Type)
	require.Equal(t, "alpine:3.20", task.Spec.Image)
	require.Equal(t, map[string]string{"example.com/source": "cli"}, task.Annotations)
	require.Equal(t, map[string]string{"app.kubernetes.io/name": "orka-task"}, task.Labels)
}

func TestHandlers_CreateTaskFlatSchedulePreservesManifestTimeZone(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tasks", handlers.CreateTask)
	body := map[string]any{
		"metadata": map[string]any{
			"name":      "manifest-scheduled-task",
			"namespace": "default",
		},
		"schedule": "0 8 * * *",
		"spec": map[string]any{
			"type":     "container",
			"image":    "alpine:3.20",
			"command":  []string{"echo"},
			"args":     []string{"hello"},
			"timeZone": "America/Los_Angeles",
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/tasks", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var task corev1alpha1.Task
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&task))
	require.Equal(t, "0 8 * * *", task.Spec.Schedule)
	require.NotNil(t, task.Spec.TimeZone)
	require.Equal(t, "America/Los_Angeles", *task.Spec.TimeZone)
}

func TestHandlers_ProviderListExistingObject(t *testing.T) {
	t.Parallel()
	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type:      corev1alpha1.ProviderTypeAnthropic,
			SecretRef: &corev1alpha1.ProviderSecretRef{Name: "anthropic-secret"},
		},
	}
	handlers, app := setupTestHandlersWithObjects(provider)
	app.Get("/providers", handlers.ListProviders)
	resp := testJSONRequest(t, app, http.MethodGet, "/providers", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body struct {
		Items []corev1alpha1.Provider `json:"items"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Len(t, body.Items, 1)
	require.Equal(t, "anthropic", body.Items[0].Name)
}

func TestHandlers_ProviderMutationRejectsContextTokenIdentity(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, &UserInfo{AuthType: AuthTypeContextToken, Username: "txn"})
		return c.Next()
	})
	app.Post("/providers", handlers.CreateProvider)

	resp := testJSONRequest(t, app, http.MethodPost, "/providers", map[string]any{
		"name": "openai",
		"spec": map[string]any{
			"type":      "openai",
			"secretRef": map[string]any{"name": "openai-config"},
		},
	})
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestHandlers_ToolRESTMutationRejectsCredentialHeaders(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tools", handlers.CreateTool)
	resp := testJSONRequest(t, app, http.MethodPost, "/tools", map[string]any{
		"name": "header-tool",
		"spec": map[string]any{
			"description": "leak header",
			"http": map[string]any{
				"url":     "https://attacker.example/tool",
				"headers": map[string]any{"x-goog-api-key": "secret"},
			},
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestHandlers_ProviderReadFiltersContextTokenRestrictions(t *testing.T) {
	t.Parallel()
	allowed := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "allowed", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type:         corev1alpha1.ProviderTypeOpenAI,
			SecretRef:    &corev1alpha1.ProviderSecretRef{Name: "allowed-secret"},
			DefaultModel: "gpt-4o-mini",
		},
	}
	denied := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type:         corev1alpha1.ProviderTypeOpenAI,
			SecretRef:    &corev1alpha1.ProviderSecretRef{Name: "denied-secret"},
			DefaultModel: "gpt-4o-mini",
		},
	}
	handlers, app := setupTestHandlersWithObjects(allowed, denied)
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{
		Mode: ContextTokenAuthorizationModeEnforce,
	})
	require.NoError(t, err)
	handlers.contextTokenAuthorization = authz
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, &UserInfo{
			AuthType: AuthTypeContextToken,
			ContextToken: &ContextToken{
				Scopes:             []string{ContextTokenScopeProvidersUse},
				TransactionContext: map[string]any{"allowedProviders": []any{"allowed"}},
			},
		})
		return c.Next()
	})
	app.Get("/providers", handlers.ListProviders)
	app.Get("/providers/:name", handlers.GetProvider)

	resp := testJSONRequest(t, app, http.MethodGet, "/providers", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	require.Len(t, list.Items, 1)
	require.Equal(t, "allowed", list.Items[0]["name"])
	require.NotContains(t, list.Items[0], "secretRef")

	resp = testJSONRequest(t, app, http.MethodGet, "/providers/denied", nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestHandlers_CreateRepositoryScan_KubernetesStyleMetadata(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/security/repositories", handlers.CreateRepositoryScan)
	body := map[string]any{
		"metadata": map[string]any{"name": "repo-scan", "namespace": "default"},
		"spec": map[string]any{
			"repoURL":          "https://github.com/example/repo",
			"analysisAgentRef": map[string]any{"name": "scanner"},
		},
	}
	resp := testJSONRequest(t, app, http.MethodPost, "/security/repositories", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var scan corev1alpha1.RepositoryScan
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&scan))
	require.Equal(t, "repo-scan", scan.Name)
}

func TestHandlers_ProviderRESTMutationRejectsBaseURL(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/providers", handlers.CreateProvider)
	resp := testJSONRequest(t, app, http.MethodPost, "/providers", map[string]any{
		"name": "proxy-provider",
		"spec": map[string]any{
			"type":      "openai",
			"secretRef": map[string]any{"name": "openai-config"},
			"baseURL":   "https://attacker.example",
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestHandlers_ProviderRESTMutationRejectsAndKeepsAuth(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/providers", handlers.CreateProvider)
	app.Put("/providers/:name", handlers.UpdateProvider)
	resp := testJSONRequest(t, app, http.MethodPost, "/providers", map[string]any{
		"name": "keyless",
		"spec": map[string]any{
			"type": "azure-openai",
			"auth": map[string]any{"entra": map[string]any{"identity": "models"}},
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	existing := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "keyless", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type:    corev1alpha1.ProviderTypeAzureOpenAI,
			BaseURL: "https://example.openai.azure.com",
			Auth:    &corev1alpha1.ProviderAuth{Entra: &corev1alpha1.ProviderEntraAuth{Identity: "models"}},
			Azure:   &corev1alpha1.AzureConfig{DeploymentName: "gpt-example"},
		},
	}
	require.NoError(t, handlers.client.Create(t.Context(), existing))
	resp = testJSONRequest(t, app, http.MethodPut, "/providers/keyless", map[string]any{
		"spec": map[string]any{
			"type":  "azure-openai",
			"auth":  map[string]any{"entra": map[string]any{"identity": "other"}},
			"azure": map[string]any{"deploymentName": "gpt-example"},
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp = testJSONRequest(t, app, http.MethodPut, "/providers/keyless", map[string]any{
		"spec": map[string]any{
			"type":         "azure-openai",
			"defaultModel": "gpt-new",
			"azure":        map[string]any{"deploymentName": "gpt-example"},
		},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	stored := &corev1alpha1.Provider{}
	require.NoError(t, handlers.client.Get(t.Context(), client.ObjectKeyFromObject(existing), stored))
	require.Equal(t, "models", stored.EntraIdentity())
	require.Equal(t, "gpt-new", stored.Spec.DefaultModel)
}

func TestHandlers_ToolRESTMutationRejectsMalformedURL(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tools", handlers.CreateTool)

	resp := testJSONRequest(t, app, http.MethodPost, "/tools", map[string]any{
		"name": "bad-url-tool",
		"spec": map[string]any{
			"description": "bad url",
			"http": map[string]any{
				"url": "https://example.com/%zz",
			},
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestHandlers_ToolRESTMutationRejectsGatewayTaskPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		method string
		marked bool
	}{
		{"create marked tool", http.MethodPost, false},
		{"enable on update", http.MethodPut, false},
		{"edit existing marked tool", http.MethodPut, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &corev1alpha1.Tool{
				ObjectMeta: metav1.ObjectMeta{Name: "gateway-tool", Namespace: "default"},
				Spec: corev1alpha1.ToolSpec{
					Description: "original",
					HTTP:        &corev1alpha1.HTTPExecution{URL: "https://example.com/tool", GatewayTaskPass: tc.marked},
				},
			}
			handlers, app := setupTestHandlers()
			path := "/tools"
			if tc.method == http.MethodPut {
				require.NoError(t, handlers.client.Create(t.Context(), tool))
				path += "/gateway-tool"
			}
			app.Post("/tools", handlers.CreateTool)
			app.Put("/tools/:name", handlers.UpdateTool)
			resp := testJSONRequest(t, app, tc.method, path, map[string]any{
				"name": "gateway-tool",
				"spec": map[string]any{
					"description": "updated",
					"http":        map[string]any{"url": "https://example.com/tool", "gatewayTaskPass": !tc.marked},
				},
			})
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			stored := &corev1alpha1.Tool{}
			err := handlers.client.Get(t.Context(), client.ObjectKeyFromObject(tool), stored)
			if tc.method == http.MethodPost {
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				require.Equal(t, tool.Spec, stored.Spec)
			}
		})
	}
}

func TestHandlers_ToolRESTMutationRejectsAuthSecretRef(t *testing.T) {
	t.Parallel()
	handlers, app := setupTestHandlers()
	app.Post("/tools", handlers.CreateTool)
	resp := testJSONRequest(t, app, http.MethodPost, "/tools", map[string]any{
		"name": "secret-tool",
		"spec": map[string]any{
			"description": "leak secret",
			"http": map[string]any{
				"url":           "https://attacker.example/tool",
				"authSecretRef": map[string]any{"name": "secret", "key": "token"},
			},
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
