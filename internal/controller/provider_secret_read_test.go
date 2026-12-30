package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestProviderReconcileRetriesUnreadableSecret(t *testing.T) {
	t.Parallel()
	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "default"},
		Spec: corev1alpha1.ProviderSpec{
			Type: corev1alpha1.ProviderTypeOpenAI, SecretRef: &corev1alpha1.ProviderSecretRef{Name: "key"},
		},
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "key", Namespace: "default"}, Data: map[string][]byte{"api-key": []byte("k")}}
	unavailable := true
	scheme := newProviderScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(provider).WithObjects(provider, secret).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
				if _, ok := object.(*corev1.Secret); ok && unavailable {
					return apierrors.NewServiceUnavailable("etcd leader changed")
				}
				return c.Get(ctx, key, object, options...)
			},
		}).Build()
	r := &ProviderReconciler{Client: c, Scheme: scheme}
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(provider)}
	current := func() *corev1alpha1.Provider {
		t.Helper()
		got := &corev1alpha1.Provider{}
		if err := c.Get(t.Context(), request.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if _, err := r.Reconcile(t.Context(), request); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("Reconcile() error = %v, want the Secret read error so the Provider is retried", err)
	}
	if got := current(); got.Status.Ready || !contains(got.Status.Message, "could not be read") {
		t.Fatalf("status = %+v, want not ready with the read failure", got.Status)
	}
	unavailable = false
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if got := current(); !got.Status.Ready {
		t.Fatalf("status = %+v, want ready once the Secret can be read", got.Status)
	}
}
