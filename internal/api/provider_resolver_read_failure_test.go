package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestProviderResolverDoesNotTreatAFailedReadAsAMissingProvider(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		failing string
		config  ChatConfig
		opts    ResolveOpts
	}{
		"configured provider from model string": {failing: "team", config: ChatConfig{Provider: "team"}, opts: ResolveOpts{ModelStr: "gpt-4o"}},
		"default provider from model string":    {failing: "default", opts: ResolveOpts{ModelStr: "gpt-4o"}},
		"named provider from model string":      {failing: "team", opts: ResolveOpts{ModelStr: "team/gpt-4o"}},
		"default provider for an agent":         {failing: "default", opts: ResolveOpts{AgentRef: "coder"}},
		"agent":                                 {failing: "coder", opts: ResolveOpts{AgentRef: "coder"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kubeClient := fake.NewClientBuilder().WithScheme(newScheme()).
				WithObjects(
					readyProvider(makeProvider("other", "default", corev1alpha1.ProviderTypeOpenAI, "other-key", "gpt-4o")),
					makeSecret("other-key", "default", "api-key", "test-value"),
					makeAgent("coder", nil, &corev1alpha1.ModelConfig{Name: "gpt-4o"}),
				).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key.Name == tt.failing {
							return context.DeadlineExceeded
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			tt.opts.Namespace = "default"
			_, _, info, err := NewProviderResolver(kubeClient, tt.config).ResolveWithInfo(t.Context(), tt.opts)
			require.ErrorIs(t, err, context.DeadlineExceeded, "resolved to %q", info.Name)
			require.ErrorContains(t, err, "failed to read")
			require.NotContains(t, err.Error(), "not found")
		})
	}
}
