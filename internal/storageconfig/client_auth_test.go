package storageconfig

import (
	"context"
	"crypto/x509"
	"errors"
	"strconv"
	"strings"
	"testing"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const goldenServiceAccountTokenDigest = "sha256:332e8cfb87dc4c6ec77412c070166834e3158a831edcf45b61fed7edbc759302"

const testTokenPath = "/var/run/secrets/orka.ai/storage/postgres/token"

const serviceAccountTokenFile = `
bindings:
  state: postgres
  artifacts: postgres
adapters:
  postgres:
    serviceRef:
      name: storage-adapter
      port: 8443
    tls:
      serverName: storage-adapter.orka-system.svc
      caSecretRef:
        name: storage-adapter-ca
        key: ca.crt
    clientAuth:
      serviceAccountToken:
        tokenPath: /var/run/secrets/orka.ai/storage/postgres/token
`

func withTokenSettings(t *testing.T, settings ...string) string {
	t.Helper()
	const anchor = "      serviceAccountToken:\n"
	if !strings.Contains(serviceAccountTokenFile, anchor) {
		t.Fatalf("fixture has no %q", anchor)
	}
	block := anchor
	for _, setting := range settings {
		block += "        " + setting + "\n"
	}
	return strings.Replace(serviceAccountTokenFile, anchor, block, 1)
}

func requireTokenAuth(t *testing.T, cfg *Config, contract string) *ServiceAccountTokenAuth {
	t.Helper()
	adapter := cfg.Bindings[contract].Source.Adapter
	if adapter == nil || adapter.ClientAuth == nil || adapter.ClientAuth.ServiceAccountToken == nil {
		t.Fatalf("%s binding = %+v, want an adapter with a ServiceAccount token", contract, cfg.Bindings[contract])
	}
	if adapter.ClientAuth.BearerTokenSecretRef != nil {
		t.Fatalf("%s adapter also has a bearer token reference: %+v", contract, adapter.ClientAuth)
	}
	return adapter.ClientAuth.ServiceAccountToken
}

func TestLoadServiceAccountTokenWithServiceRef(t *testing.T) {
	cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, serviceAccountTokenFile))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Digest != goldenServiceAccountTokenDigest {
		t.Fatalf("digest = %s, want %s", cfg.Digest, goldenServiceAccountTokenDigest)
	}
	want := ServiceAccountTokenAuth{
		Audience:          "orka.ai/storage/postgres",
		ExpirationSeconds: 3600,
		TokenPath:         testTokenPath,
	}
	for _, contract := range Contracts {
		if got := requireTokenAuth(t, cfg, contract); *got != want {
			t.Fatalf("%s token = %+v, want the defaults %+v", contract, *got, want)
		}
	}
	if requireTokenAuth(t, cfg, storagev1.StateContract) == requireTokenAuth(t, cfg, storagev1.ArtifactsContract) {
		t.Fatal("bindings share one token value; each binding must own its copy")
	}
	plan, err := cfg.Plan()
	if err != nil || plan.Adapter == nil || plan.Adapter.Name != "postgres" ||
		plan.Adapter.Source.ClientAuth.ServiceAccountToken == nil || *plan.Adapter.Source.ClientAuth.ServiceAccountToken != want {
		t.Fatalf("Plan = %+v, %v; want the postgres adapter with its ServiceAccount token", plan, err)
	}
}

func TestLoadServiceAccountTokenDefaults(t *testing.T) {
	if got := DefaultServiceAccountTokenAudience("blobs"); got != "orka.ai/storage/blobs" {
		t.Fatalf("default audience = %q", got)
	}
	explicit := withTokenSettings(t, "audience: orka.ai/storage/postgres", "expirationSeconds: 3600")
	for name, content := range map[string]string{
		"spelled out":        explicit,
		"empty audience":     withTokenSettings(t, `audience: ""`),
		"zero expiration":    withTokenSettings(t, "expirationSeconds: 0"),
		"null optional keys": withTokenSettings(t, "audience: null", "expirationSeconds: null"),
	} {
		t.Run(name, func(t *testing.T) {
			if got := digestOf(t, content); got != goldenServiceAccountTokenDigest {
				t.Fatalf("digest = %s, want the defaults digest %s\n%s", got, goldenServiceAccountTokenDigest, content)
			}
		})
	}
	t.Run("audience follows the adapter name", func(t *testing.T) {
		renamed := strings.NewReplacer(": postgres\n", ": blobs\n", "  postgres:\n", "  blobs:\n").Replace(serviceAccountTokenFile)
		cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, renamed))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := requireTokenAuth(t, cfg, storagev1.StateContract).Audience; got != "orka.ai/storage/blobs" {
			t.Fatalf("audience = %q, want orka.ai/storage/blobs", got)
		}
	})
}

func TestLoadServiceAccountTokenExplicitSettings(t *testing.T) {
	maxAudience := "a" + strings.Repeat("b", MaxServiceAccountTokenAudienceLength-1)
	for _, tc := range []struct {
		name       string
		settings   []string
		audience   string
		expiration int64
	}{
		{name: "URL audience", settings: []string{"audience: https://storage.example.com/orka"},
			audience: "https://storage.example.com/orka", expiration: 3600},
		{name: "scheme audience", settings: []string{"audience: api://storage-adapter"}, audience: "api://storage-adapter", expiration: 3600},
		{name: "longest audience", settings: []string{"audience: " + maxAudience}, audience: maxAudience, expiration: 3600},
		{name: "shortest lifetime", settings: []string{"expirationSeconds: 600"}, audience: "orka.ai/storage/postgres", expiration: 600},
		{name: "longest lifetime", settings: []string{"expirationSeconds: 4294967296"},
			audience: "orka.ai/storage/postgres", expiration: MaxServiceAccountTokenExpirationSeconds},
		{name: "both", settings: []string{"audience: storage.example.com", "expirationSeconds: 7200"},
			audience: "storage.example.com", expiration: 7200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, withTokenSettings(t, tc.settings...)))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			want := ServiceAccountTokenAuth{Audience: tc.audience, ExpirationSeconds: tc.expiration, TokenPath: testTokenPath}
			for _, contract := range Contracts {
				if got := requireTokenAuth(t, cfg, contract); *got != want {
					t.Fatalf("%s token = %+v, want %+v", contract, *got, want)
				}
			}
		})
	}
}

func TestLoadRejectsInvalidClientAuth(t *testing.T) {
	const bound = "bindings: {state: pg, artifacts: pg}\nadapters:\n  pg:\n"
	const service = "    serviceRef: {name: pg, port: 8443}\n"
	const tokenPath = "tokenPath: /var/run/secrets/orka.ai/storage/pg/token"
	token := func(settings ...string) string {
		return "    clientAuth:\n      serviceAccountToken: {" + strings.Join(settings, ", ") + "}\n"
	}
	const bearer = "      bearerTokenSecretRef: {name: pg-client, key: token}\n"
	tooLongAudience := "a" + strings.Repeat("b", MaxServiceAccountTokenAudienceLength)
	for _, tc := range []struct {
		name    string
		content string
		want    string
		absent  string
	}{
		{name: "token with url", content: bound + "    url: https://pg.example.com\n" + token(tokenPath),
			want: "clientAuth.serviceAccountToken: Forbidden: requires serviceRef"},
		{name: "both modes", content: bound + service + token(tokenPath) + bearer,
			want: "adapters[pg].clientAuth: Forbidden: set exactly one of bearerTokenSecretRef or serviceAccountToken"},
		{name: "neither mode", content: bound + service + "    clientAuth: {bearerTokenSecretRef: null, serviceAccountToken: null}\n",
			want: "adapters[pg].clientAuth: Required value: exactly one of bearerTokenSecretRef or serviceAccountToken"},
		{name: "token with service and url", content: bound + service + "    url: https://pg.example.com\n" + token(tokenPath),
			want: "exactly one of serviceRef or url"},
		{name: "unknown token field", content: bound + service + token(tokenPath, "audiences: [a]"), want: "unknown field"},
		{name: "audience with a space", content: bound + service + token(tokenPath, `audience: "orka storage"`),
			want: "serviceAccountToken.audience: Invalid value"},
		{name: "audience with a leading dash", content: bound + service + token(tokenPath, "audience: -orka"),
			want: "serviceAccountToken.audience: Invalid value"},
		{name: "audience with a comma", content: bound + service + token(tokenPath, `audience: "a,b"`),
			want: "serviceAccountToken.audience: Invalid value"},
		{name: "audience with a newline", content: bound + service + token(tokenPath, `audience: "orka\nstorage"`),
			want: "serviceAccountToken.audience: Invalid value"},
		{name: "audience with non-ASCII", content: bound + service + token(tokenPath, "audience: orkä"),
			want: "serviceAccountToken.audience: Invalid value"},
		{name: "audience too long", content: bound + service + token(tokenPath, "audience: "+tooLongAudience),
			want: "serviceAccountToken.audience: Too long", absent: tooLongAudience},
		{name: "audience not a string", content: bound + service + token(tokenPath, "audience: [orka]"),
			want: "decode storage configuration"},
		{name: "lifetime too short", content: bound + service + token(tokenPath, "expirationSeconds: 599"),
			want: "serviceAccountToken.expirationSeconds: Invalid value: 599: must be between 600 and 4294967296"},
		{name: "lifetime too long", content: bound + service + token(tokenPath, "expirationSeconds: 4294967297"),
			want: "serviceAccountToken.expirationSeconds: Invalid value"},
		{name: "negative lifetime", content: bound + service + token(tokenPath, "expirationSeconds: -3600"),
			want: "serviceAccountToken.expirationSeconds: Invalid value"},
		{name: "fractional lifetime", content: bound + service + token(tokenPath, "expirationSeconds: 3600.5"),
			want: "decode storage configuration"},
		{name: "lifetime as a string", content: bound + service + token(tokenPath, `expirationSeconds: "3600"`),
			want: "decode storage configuration"},
		{name: "missing token path", content: bound + service + token(), want: "serviceAccountToken.tokenPath: Required value"},
		{name: "relative token path", content: bound + service + token("tokenPath: token"),
			want: "serviceAccountToken.tokenPath: Invalid value"},
		{name: "token path with dot-dot", content: bound + service + token("tokenPath: /var/run/../token"),
			want: "serviceAccountToken.tokenPath: Invalid value"},
		{name: "token path with a trailing slash", content: bound + service + token("tokenPath: /var/run/token/"),
			want: "serviceAccountToken.tokenPath: Invalid value"},
		{name: "root token path", content: bound + service + token("tokenPath: /"),
			want: "serviceAccountToken.tokenPath: Invalid value"},
		{name: "token path with a control character", content: bound + service + token(`tokenPath: "/var/run/to\tken"`),
			want: "serviceAccountToken.tokenPath: Invalid value"},
		{name: "token path too long", content: bound + service + token("tokenPath: /"+strings.Repeat("a", MaxServiceAccountTokenPathLength)),
			want: "serviceAccountToken.tokenPath: Too long"},
		{
			name: "shared explicit audience",
			content: "bindings: {state: a, artifacts: b}\nadapters:\n" +
				"  a:\n    serviceRef: {name: a, port: 8443}\n" +
				"    clientAuth: {serviceAccountToken: {audience: orka.ai/storage/shared, tokenPath: /t/a}}\n" +
				"  b:\n    serviceRef: {name: b, port: 8443}\n" +
				"    clientAuth: {serviceAccountToken: {audience: orka.ai/storage/shared, tokenPath: /t/b}}\n",
			want: `adapters[b].clientAuth.serviceAccountToken.audience: Invalid value: "orka.ai/storage/shared": is also the audience of adapter "a"`,
		},
		{
			name: "explicit audience equal to another adapter's default",
			content: "bindings: {state: a, artifacts: b}\nadapters:\n" +
				"  a:\n    serviceRef: {name: a, port: 8443}\n" +
				"    clientAuth: {serviceAccountToken: {audience: orka.ai/storage/b, tokenPath: /t/a}}\n" +
				"  b:\n    serviceRef: {name: b, port: 8443}\n" +
				"    clientAuth: {serviceAccountToken: {tokenPath: /t/b}}\n",
			want: `is also the audience of adapter "a"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadFlags(t, "--storage-config="+writeConfig(t, tc.content))
			requireReason(t, err, ReasonInvalidConfiguration)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			if tc.absent != "" && strings.Contains(err.Error(), tc.absent) {
				t.Fatalf("error %q echoes %q", err, tc.absent)
			}
		})
	}
}

func TestLoadAcceptsBearerTokenAndServiceAccountTokenAdapters(t *testing.T) {
	cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, `
bindings: {state: pg, artifacts: blobs}
adapters:
  pg:
    serviceRef: {name: pg, port: 8443}
    clientAuth: {serviceAccountToken: {tokenPath: /var/run/secrets/orka.ai/storage/pg/token}}
  blobs:
    url: https://blobs.example.com
    clientAuth: {bearerTokenSecretRef: {name: blobs-client, key: token}}
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := requireTokenAuth(t, cfg, storagev1.StateContract).Audience; got != "orka.ai/storage/pg" {
		t.Fatalf("state audience = %q", got)
	}
	blobs := cfg.Bindings[storagev1.ArtifactsContract].Source.Adapter
	if blobs == nil || blobs.ClientAuth == nil || blobs.ClientAuth.ServiceAccountToken != nil ||
		blobs.ClientAuth.BearerTokenSecretRef == nil {
		t.Fatalf("artifacts adapter = %+v, want a bearer token only", blobs)
	}
}

func TestDigestCoversServiceAccountTokenSettings(t *testing.T) {
	if goldenServiceAccountTokenDigest == goldenAdapterDigest {
		t.Fatal("switching from a bearer token to a ServiceAccount token kept the digest")
	}
	seen := map[string]string{goldenServiceAccountTokenDigest: "defaults"}
	for name, settings := range map[string][]string{
		"audience":       {"audience: orka.ai/storage/other"},
		"other audience": {"audience: https://storage.example.com"},
		"lifetime":       {"expirationSeconds: 7200"},
	} {
		got := digestOf(t, withTokenSettings(t, settings...))
		if previous, ok := seen[got]; ok {
			t.Fatalf("digest %s for %s equals %s", got, name, previous)
		}
		seen[got] = name
	}
	moved := strings.Replace(serviceAccountTokenFile, testTokenPath, "/var/run/secrets/storage/token", 1)
	if got := digestOf(t, moved); seen[got] != "" {
		t.Fatalf("moving the token file kept digest %s of %s", got, seen[got])
	}
	reordered := `
adapters:
  postgres:
    clientAuth:
      serviceAccountToken: {tokenPath: /var/run/secrets/orka.ai/storage/postgres/token, expirationSeconds: 3600, audience: orka.ai/storage/postgres}
    tls:
      caSecretRef: {key: ca.crt, name: storage-adapter-ca}
      serverName: storage-adapter.orka-system.svc
    serviceRef: {port: 8443, name: storage-adapter}
bindings: {artifacts: postgres, state: postgres}
`
	if got := digestOf(t, reordered); got != goldenServiceAccountTokenDigest {
		t.Fatalf("reordered digest = %s, want %s", got, goldenServiceAccountTokenDigest)
	}
}

func TestResolveServiceAccountTokenReadsNoTokenSecret(t *testing.T) {
	t.Run("with a CA bundle", func(t *testing.T) {
		cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, serviceAccountTokenFile))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		reader := newReader(secret(testNamespace, "storage-adapter-ca", map[string][]byte{"ca.crt": testCAPEM(t)}))
		resolved, err := cfg.Resolve(context.Background(), reader, testNamespace)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		credentials := resolved.Credentials["postgres"]
		if credentials == nil || credentials.BearerToken() != nil {
			t.Fatalf("credentials = %v, want no bearer token", credentials)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(credentials.CABundle()) {
			t.Fatal("CA bundle not resolved")
		}
		if reader.gets != 1 {
			t.Fatalf("Secret reads = %d, want 1 for the CA bundle only", reader.gets)
		}
	})
	t.Run("without a CA bundle", func(t *testing.T) {
		withoutTLS := strings.Replace(serviceAccountTokenFile, `    tls:
      serverName: storage-adapter.orka-system.svc
      caSecretRef:
        name: storage-adapter-ca
        key: ca.crt
`, "", 1)
		cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, withoutTLS))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		reader := &countingReader{err: errors.New("unexpected read")}
		resolved, err := cfg.Resolve(context.Background(), reader, testNamespace)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if credentials := resolved.Credentials["postgres"]; credentials == nil ||
			credentials.BearerToken() != nil || credentials.CABundle() != nil {
			t.Fatalf("credentials = %v, want an entry without Secret material", credentials)
		}
		if reader.gets != 0 {
			t.Fatalf("Secret reads = %d, want none", reader.gets)
		}
	})
	t.Run("missing CA Secret", func(t *testing.T) {
		cfg, err := loadFlags(t, "--storage-config="+writeConfig(t, serviceAccountTokenFile))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		_, err = cfg.Resolve(context.Background(), newReader(), testNamespace)
		if configErr := requireConfigError(t, err, ReasonSecretNotFound); configErr.Backend != "postgres" {
			t.Fatalf("error backend = %q, want postgres", configErr.Backend)
		}
	})
}

func TestResolveRejectsAmbiguousClientAuth(t *testing.T) {
	bearer := &SecretKeyRef{Name: "pg-client", Key: "token"}
	token := &ServiceAccountTokenAuth{Audience: "orka.ai/storage/pg", ExpirationSeconds: 3600, TokenPath: "/t"}
	for i, auth := range []*ClientAuth{nil, {}, {BearerTokenSecretRef: bearer, ServiceAccountToken: token}} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			adapter := &AdapterSource{ServiceRef: &ServiceRef{Name: "pg", Port: 8443}, ClientAuth: auth}
			cfg := &Config{Bindings: map[string]Binding{}}
			for _, contract := range Contracts {
				cfg.Bindings[contract] = Binding{Contract: contract, Backend: "pg", Source: Source{Adapter: adapter}}
			}
			reader := &countingReader{err: errors.New("unexpected read")}
			_, err := cfg.Resolve(context.Background(), reader, testNamespace)
			requireReason(t, err, ReasonInvalidConfiguration)
			if reader.gets != 0 {
				t.Fatalf("Secret reads = %d, want none", reader.gets)
			}
		})
	}
}
