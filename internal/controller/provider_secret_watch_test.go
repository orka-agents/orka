package controller

import (
	"context"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestProviderRequestsForSecret(t *testing.T) {
	t.Parallel()
	provider := func(namespace, name, secret string) *corev1alpha1.Provider {
		object := &corev1alpha1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
		if secret != "" {
			object.Spec.SecretRef = &corev1alpha1.ProviderSecretRef{Name: secret}
		}
		return object
	}
	r := &ProviderReconciler{Client: fake.NewClientBuilder().WithScheme(newProviderScheme()).WithObjects(
		provider("team", "first", "shared"), provider("team", "second", "shared"), provider("team", "other", "different"),
		provider("team", "keyless", ""), provider("elsewhere", "first", "shared"),
	).Build()}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shared"}}
	requests := r.requestsForSecret(context.Background(), secret)
	got := make([]string, 0, len(requests))
	for _, request := range requests {
		got = append(got, request.String())
	}
	slices.Sort(got)
	if want := []string{"team/first", "team/second"}; !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

var _ = Describe("Provider Secret changes", func() {
	It("rechecks the Provider when its Secret is created, corrected and deleted", func() {
		ctx := context.Background()
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "provider-secret-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: scheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace.Name: {}}},
			Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&ProviderReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr)).To(Succeed())
		managerCtx, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(managerCtx) }()
		DeferCleanup(func() {
			stop()
			Eventually(stopped, "30s").Should(Receive(BeNil()))
		})

		provider := &corev1alpha1.Provider{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "provider"},
			Spec: corev1alpha1.ProviderSpec{
				Type: corev1alpha1.ProviderTypeOpenAI, SecretRef: &corev1alpha1.ProviderSecretRef{Name: "credentials"},
			},
		}
		Expect(k8sClient.Create(ctx, provider)).To(Succeed())
		status := func(g Gomega) corev1alpha1.ProviderStatus {
			current := &corev1alpha1.Provider{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), current)).To(Succeed())
			return current.Status
		}
		expectStatus := func(ready bool, message string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				current := status(g)
				g.Expect(current.Message).To(ContainSubstring(message))
				g.Expect(current.Ready).To(Equal(ready))
			}, "10s", "50ms").Should(Succeed())
		}
		expectStatus(false, "referenced secret not found")

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "credentials"},
			StringData: map[string]string{"wrong-key": "value"},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		expectStatus(false, "key 'api-key' not found in secret")

		secret.StringData = map[string]string{"api-key": "value"}
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		expectStatus(true, "Provider configuration is valid")

		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		expectStatus(false, "referenced secret not found")
	})
})
