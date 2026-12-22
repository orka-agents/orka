package remote_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func resolve(t *testing.T, config *storageconfig.Config) *storageconfig.Credentials {
	t.Helper()
	reader := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-system", Name: "pg"},
		Data:       map[string][]byte{"token": []byte("a-bearer-token-of-thirty-two-bytes!")},
	}).Build()
	resolved, err := config.Resolve(t.Context(), reader, "orka-system")
	require.NoError(t, err)
	return resolved.Credentials["pg"]
}

func boundTo(adapter *storageconfig.AdapterSource) (*storageconfig.Config, *storageconfig.AdapterPlan) {
	config := &storageconfig.Config{Bindings: map[string]storageconfig.Binding{}, AllowPartialWire: true}
	for _, contract := range storageconfig.Contracts {
		config.Bindings[contract] = storageconfig.Binding{
			Contract: contract, Backend: "pg", Source: storageconfig.Source{Adapter: adapter},
		}
	}
	return config, &storageconfig.AdapterPlan{Name: "pg", Source: adapter}
}

var bearerAuth = &storageconfig.ClientAuth{BearerTokenSecretRef: &storageconfig.SecretKeyRef{Name: "pg", Key: "token"}}

func TestNewOptionsTargetsTheConfiguredEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		source     *storageconfig.AdapterSource
		target     string
		serverName string
	}{
		{name: "service", source: &storageconfig.AdapterSource{
			ServiceRef: &storageconfig.ServiceRef{Name: "orka-storage", Port: 8443}, ClientAuth: bearerAuth,
		}, target: "dns:///orka-storage.orka-system.svc:8443", serverName: "orka-storage.orka-system.svc"},
		{name: "service with server name", source: &storageconfig.AdapterSource{
			ServiceRef: &storageconfig.ServiceRef{Name: "orka-storage", Port: 8443}, ClientAuth: bearerAuth,
			TLS: &storageconfig.TLSConfig{ServerName: "storage.example.com"},
		}, target: "dns:///orka-storage.orka-system.svc:8443", serverName: "storage.example.com"},
		{name: "url with port", source: &storageconfig.AdapterSource{URL: "https://storage.example.com:9443", ClientAuth: bearerAuth},
			target: "dns:///storage.example.com:9443", serverName: "storage.example.com"},
		{name: "url without port", source: &storageconfig.AdapterSource{URL: "https://storage.example.com/", ClientAuth: bearerAuth},
			target: "dns:///storage.example.com:443", serverName: "storage.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, plan := boundTo(tc.source)
			options, err := remote.NewOptions(config, plan, resolve(t, config), "orka-system")
			require.NoError(t, err)
			require.Equal(t, tc.target, options.Target)
			require.Equal(t, tc.serverName, options.ServerName)
			require.Equal(t, []string{storagev1.StateContract, storagev1.ArtifactsContract}, options.Contracts)
			require.True(t, options.AllowPartialWire)
			require.False(t, options.ClusterToken)
			token, err := options.Token.Token()
			require.NoError(t, err)
			require.Equal(t, "a-bearer-token-of-thirty-two-bytes!", string(token))
		})
	}
}

func TestNewOptionsRefusesAURLWithAPath(t *testing.T) {
	config, plan := boundTo(&storageconfig.AdapterSource{URL: "https://storage.example.com/orka", ClientAuth: bearerAuth})
	_, err := remote.NewOptions(config, plan, resolve(t, config), "orka-system")
	reason, _ := storageconfig.ReasonOf(err)
	require.Equal(t, storageconfig.ReasonInvalidConfiguration, reason)
	require.ErrorContains(t, err, "must not have a path")
}

func TestServiceAccountTokenIsSentOnlyToAClusterService(t *testing.T) {
	saAuth := &storageconfig.ClientAuth{ServiceAccountToken: &storageconfig.ServiceAccountTokenAuth{
		Audience: "orka.ai/storage/pg", ExpirationSeconds: 3600, TokenPath: "/var/run/secrets/orka.ai/storage/pg/token",
	}}
	config, plan := boundTo(&storageconfig.AdapterSource{ServiceRef: &storageconfig.ServiceRef{Name: "orka-storage", Port: 8443}, ClientAuth: saAuth})
	options, err := remote.NewOptions(config, plan, resolve(t, config), "orka-system")
	require.NoError(t, err)
	require.True(t, options.ClusterToken)
	require.Equal(t, remote.FileToken("/var/run/secrets/orka.ai/storage/pg/token"), options.Token)

	config, plan = boundTo(&storageconfig.AdapterSource{URL: "https://storage.example.com", ClientAuth: saAuth})
	_, err = remote.NewOptions(config, plan, resolve(t, config), "orka-system")
	require.ErrorContains(t, err, "never to a url")

	_, adapter := serveSQLite(t)
	direct := partial(adapter.Options())
	direct.Token, direct.ClusterToken = remote.FileToken(t.TempDir()+"/token"), true
	_, err = remote.Open(t.Context(), direct)
	reason, _ := storageconfig.ReasonOf(err)
	require.Equal(t, storageconfig.ReasonInvalidConfiguration, reason)
	require.ErrorContains(t, err, "in-cluster Service target")
}
