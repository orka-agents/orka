package main

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	storageTokenVolume    = "storage-adapter-tokens"
	storageTokenDirectory = "/var/run/secrets/orka.ai/storage"
)

const storageTokenValues = `
storage:
  bindings:
    state: postgres
    artifacts: blobs
  adapters:
    postgres:
      serviceRef: {name: storage-adapter, port: 8443}
      tls:
        caSecretRef: {name: storage-adapter-ca, key: ca.crt}
      clientAuth:
        serviceAccountToken: {}
    blobs:
      serviceRef: {name: storage-blobs, port: 9443}
      clientAuth:
        serviceAccountToken:
          audience: https://blobs.storage.example
          expirationSeconds: 7200
`

func storageTokenVolumeOf(rendered renderedStorage) *corev1.Volume {
	for i := range rendered.deployment.Spec.Template.Spec.Volumes {
		if rendered.deployment.Spec.Template.Spec.Volumes[i].Name == storageTokenVolume {
			return &rendered.deployment.Spec.Template.Spec.Volumes[i]
		}
	}
	return nil
}

func storageTokenFiles(t *testing.T, rendered renderedStorage) map[string]corev1.ServiceAccountTokenProjection {
	t.Helper()
	volume := storageTokenVolumeOf(rendered)
	if volume == nil {
		t.Fatalf("controller Deployment has no %s volume", storageTokenVolume)
	}
	if volume.Projected == nil || len(volume.Projected.Sources) == 0 {
		t.Fatalf("%s volume = %+v, want projected sources", storageTokenVolume, volume)
	}
	mounts := make([]corev1.VolumeMount, 0, 1)
	for _, mount := range rendered.controller(t).VolumeMounts {
		if mount.Name == storageTokenVolume {
			mounts = append(mounts, mount)
		}
	}
	if len(mounts) != 1 || mounts[0].MountPath != storageTokenDirectory || !mounts[0].ReadOnly || mounts[0].SubPath != "" {
		t.Fatalf("%s mounts = %+v, want one read-only mount at %s", storageTokenVolume, mounts, storageTokenDirectory)
	}
	files := map[string]corev1.ServiceAccountTokenProjection{}
	for _, source := range volume.Projected.Sources {
		token := source.ServiceAccountToken
		if token == nil || source.Secret != nil || source.ConfigMap != nil || source.DownwardAPI != nil {
			t.Fatalf("%s source = %+v, want only ServiceAccount tokens", storageTokenVolume, source)
		}
		if token.Audience == "" || token.ExpirationSeconds == nil {
			t.Fatalf("token source %+v leaves the audience or lifetime to the API server", token)
		}
		files[storageTokenDirectory+"/"+token.Path] = *token
	}
	return files
}

func requireNoStorageTokenVolume(t *testing.T, rendered renderedStorage) {
	t.Helper()
	if volume := storageTokenVolumeOf(rendered); volume != nil {
		t.Fatalf("controller Deployment has a %s volume: %+v", storageTokenVolume, volume)
	}
	for _, mount := range rendered.controller(t).VolumeMounts {
		if mount.Name == storageTokenVolume || strings.HasPrefix(mount.MountPath, storageTokenDirectory) {
			t.Fatalf("controller mounts %+v", mount)
		}
	}
	for _, volume := range rendered.deployment.Spec.Template.Spec.Volumes {
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if token := source.ServiceAccountToken; token != nil && strings.HasPrefix(token.Audience, "orka.ai/storage") {
				t.Fatalf("volume %s projects a storage token: %+v", volume.Name, token)
			}
		}
	}
}

func TestStaticChartProjectsStorageServiceAccountTokens(t *testing.T) {
	rendered := renderStorage(t, storageTokenValues)
	files := storageTokenFiles(t, rendered)
	want := map[string]struct {
		audience   string
		expiration int64
	}{
		storageTokenDirectory + "/postgres/token": {audience: "orka.ai/storage/postgres", expiration: 3600},
		storageTokenDirectory + "/blobs/token":    {audience: "https://blobs.storage.example", expiration: 7200},
	}
	if len(files) != len(want) {
		t.Fatalf("projected token files = %+v, want %v", files, want)
	}
	for path, expected := range want {
		token, ok := files[path]
		if !ok || token.Audience != expected.audience || *token.ExpirationSeconds != expected.expiration {
			t.Fatalf("token at %s = %+v, want audience %q and %d seconds", path, token, expected.audience, expected.expiration)
		}
	}

	cfg, err := loadRenderedStorage(t, rendered)
	if err != nil {
		t.Fatalf("controller rejects the rendered configuration: %v\n%s", err, rendered.configMap.Data["storage.yaml"])
	}
	for _, contract := range storageconfig.Contracts {
		adapter := cfg.Bindings[contract].Source.Adapter
		if adapter == nil || adapter.ClientAuth == nil || adapter.ClientAuth.ServiceAccountToken == nil ||
			adapter.ClientAuth.BearerTokenSecretRef != nil {
			t.Fatalf("%s binding = %+v, want a ServiceAccount token adapter", contract, cfg.Bindings[contract])
		}
		auth := adapter.ClientAuth.ServiceAccountToken
		token, ok := files[auth.TokenPath]
		if !ok || token.Audience != auth.Audience || *token.ExpirationSeconds != auth.ExpirationSeconds {
			t.Fatalf("%s reads %+v, but the Deployment projects %+v there", contract, auth, token)
		}
	}
	if got := cfg.Bindings[storagev1.StateContract].Source.Adapter.TLS; got == nil || got.CASecretRef == nil {
		t.Fatalf("state adapter lost its TLS settings: %+v", got)
	}
	_, err = cfg.RequireEmbeddedSQLite()
	var configErr *storageconfig.Error
	if !errors.As(err, &configErr) || configErr.Reason != storageconfig.ReasonAdapterTransportUnavailable {
		t.Fatalf("RequireEmbeddedSQLite error = %v, want AdapterTransportUnavailable", err)
	}
}

func TestStaticChartProjectsTokensOnlyForServiceAccountTokenAdapters(t *testing.T) {
	mixed := `
storage:
  bindings: {state: postgres, artifacts: blobs}
  adapters:
    postgres:
      serviceRef: {name: storage-adapter, port: 8443}
      clientAuth: {serviceAccountToken: {}}
    blobs:
      url: https://blobs.example.com
      clientAuth: {bearerTokenSecretRef: {name: blobs-client, key: token}}
`
	rendered := renderStorage(t, mixed)
	files := storageTokenFiles(t, rendered)
	if len(files) != 1 || files[storageTokenDirectory+"/postgres/token"].Audience != "orka.ai/storage/postgres" {
		t.Fatalf("projected token files = %+v, want only postgres", files)
	}
	cfg, err := loadRenderedStorage(t, rendered)
	if err != nil {
		t.Fatalf("controller rejects the rendered configuration: %v", err)
	}
	blobs := cfg.Bindings[storagev1.ArtifactsContract].Source.Adapter
	if blobs == nil || blobs.ClientAuth.ServiceAccountToken != nil || blobs.ClientAuth.BearerTokenSecretRef == nil {
		t.Fatalf("artifacts adapter = %+v, want a bearer token only", blobs)
	}

	for name, values := range map[string]string{
		"chart defaults":        "",
		"sqlite only":           "storage: {bindings: {state: sqlite, artifacts: sqlite}, adapters: {}}\n",
		"bearer token adapters": storageAdapterValues,
		"bearer token url adapter": "storage:\n  bindings: {state: blobs, artifacts: sqlite}\n  adapters:\n" +
			"    blobs:\n      url: \"https://blobs.example.com\"\n" +
			"      clientAuth: {bearerTokenSecretRef: {name: blobs-client, key: token}}\n",
	} {
		t.Run(name, func(t *testing.T) {
			requireNoStorageTokenVolume(t, renderStorage(t, values))
		})
	}
}

func TestStaticChartStorageServiceAccountTokenDefaults(t *testing.T) {
	values := func(token string) string {
		return "storage:\n  bindings: {state: postgres, artifacts: sqlite}\n  adapters:\n    postgres:\n" +
			"      serviceRef: {name: storage-adapter, port: 8443}\n" +
			"      clientAuth: {serviceAccountToken: " + token + "}\n"
	}
	for _, tc := range []struct {
		name       string
		token      string
		args       []string
		audience   string
		expiration int64
	}{
		{name: "empty map", token: "{}", audience: "orka.ai/storage/postgres", expiration: 3600},
		{name: "empty audience and zero lifetime", token: `{audience: "", expirationSeconds: 0}`,
			audience: "orka.ai/storage/postgres", expiration: 3600},
		{name: "null settings", token: "{audience: null, expirationSeconds: null}",
			audience: "orka.ai/storage/postgres", expiration: 3600},
		{name: "shortest lifetime", token: "{expirationSeconds: 600}", audience: "orka.ai/storage/postgres", expiration: 600},
		{name: "longest lifetime", token: "{expirationSeconds: 4294967296}",
			audience: "orka.ai/storage/postgres", expiration: storageconfig.MaxServiceAccountTokenExpirationSeconds},
		{
			name: "settings from --set", token: "{}",
			args: []string{
				"--set", "storage.adapters.postgres.clientAuth.serviceAccountToken.expirationSeconds=900",
				"--set-string", "storage.adapters.postgres.clientAuth.serviceAccountToken.audience=api://storage-adapter",
			},
			audience: "api://storage-adapter", expiration: 900,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--values", writeStorageValues(t, values(tc.token))}, tc.args...)
			rendered := parseRenderedStorage(t, requireHelmRender(t, args...))
			files := storageTokenFiles(t, rendered)
			token, ok := files[storageTokenDirectory+"/postgres/token"]
			if len(files) != 1 || !ok || token.Audience != tc.audience || *token.ExpirationSeconds != tc.expiration {
				t.Fatalf("projected token files = %+v, want audience %q and %d seconds", files, tc.audience, tc.expiration)
			}
			cfg, err := loadRenderedStorage(t, rendered)
			if err != nil {
				t.Fatalf("controller rejects the rendered configuration: %v", err)
			}
			auth := cfg.Bindings[storagev1.StateContract].Source.Adapter.ClientAuth.ServiceAccountToken
			if auth == nil || auth.Audience != tc.audience || auth.ExpirationSeconds != tc.expiration ||
				auth.TokenPath != storageTokenDirectory+"/postgres/token" {
				t.Fatalf("controller reads %+v", auth)
			}
		})
	}
}

func TestStaticChartStorageChecksumFollowsTokenAudience(t *testing.T) {
	checksum := func(values string) string {
		return renderStorage(t, values).deployment.Spec.Template.Annotations["orka.ai/storage-config-checksum"]
	}
	base := checksum(storageTokenValues)
	changed := checksum(strings.Replace(storageTokenValues, "https://blobs.storage.example", "https://blobs.example", 1))
	if base == "" || base == changed {
		t.Fatalf("checksum %q did not change with the token audience (got %q)", base, changed)
	}
}

func TestStaticChartRejectsInvalidStorageClientAuth(t *testing.T) {
	values := func(adapter string) string {
		return "storage:\n  bindings: {state: pg, artifacts: sqlite}\n  adapters:\n    pg:\n" + adapter
	}
	const service = "      serviceRef: {name: pg, port: 8443}\n"
	withToken := func(settings string) string {
		return values(service + "      clientAuth: {serviceAccountToken: " + settings + "}\n")
	}
	const prefix = "storage.adapters.pg.clientAuth"
	const tokenPrefix = prefix + ".serviceAccountToken"
	const badAudience = tokenPrefix + ".audience must be"
	const badLifetime = tokenPrefix + ".expirationSeconds must be an integer from 600 to 4294967296"
	for _, tc := range []struct {
		name   string
		values string
		want   string
	}{
		{
			name: "both modes",
			values: values(service + "      clientAuth:\n        serviceAccountToken: {}\n" +
				"        bearerTokenSecretRef: {name: pg-client, key: token}\n"),
			want: prefix + " sets both bearerTokenSecretRef and serviceAccountToken; set exactly one",
		},
		{name: "no client auth", values: values(service), want: prefix + " must set serviceAccountToken"},
		{
			name:   "empty client auth",
			values: values(service + "      clientAuth: {}\n"),
			want:   prefix + " must set serviceAccountToken",
		},
		{
			name:   "client auth not a map",
			values: values(service + "      clientAuth: token\n"),
			want:   prefix + " must be a map",
		},
		{
			name:   "token with url",
			values: values("      url: https://pg.example.com\n      clientAuth: {serviceAccountToken: {}}\n"),
			want:   tokenPrefix + " requires serviceRef",
		},
		{name: "token not a map", values: withToken("true"), want: tokenPrefix + " must be a map"},
		{name: "token path", values: withToken("{tokenPath: /tmp/t}"), want: tokenPrefix + ".tokenPath is set by the chart"},
		{name: "unknown token setting", values: withToken("{audiences: [a]}"), want: tokenPrefix + ".audiences is not"},
		{name: "audience with a space", values: withToken(`{audience: "orka storage"}`), want: badAudience},
		{name: "audience with a leading dash", values: withToken("{audience: -orka}"), want: badAudience},
		{
			name:   "audience too long",
			values: withToken("{audience: a" + strings.Repeat("b", 253) + "}"),
			want:   badAudience + " at most 253 characters",
		},
		{name: "audience not a string", values: withToken("{audience: 1}"), want: badAudience + " a string"},
		{name: "lifetime too short", values: withToken("{expirationSeconds: 599}"), want: badLifetime},
		{name: "lifetime too long", values: withToken("{expirationSeconds: 4294967297}"), want: badLifetime},
		{name: "negative lifetime", values: withToken("{expirationSeconds: -3600}"), want: badLifetime},
		{name: "fractional lifetime", values: withToken("{expirationSeconds: 3600.5}"), want: badLifetime},
		{name: "lifetime as a string", values: withToken(`{expirationSeconds: "3600"}`), want: badLifetime},
		{
			name: "adapter name not a DNS label",
			values: "storage:\n  bindings: {state: Pg, artifacts: sqlite}\n  adapters:\n    Pg:\n" +
				service + "      clientAuth: {serviceAccountToken: {}}\n",
			want: "storage.adapters.Pg must be a lowercase DNS label",
		},
		{
			name: "shared audience",
			values: "storage:\n  bindings: {state: a, artifacts: b}\n  adapters:\n" +
				"    a:\n      serviceRef: {name: a, port: 8443}\n" +
				"      clientAuth: {serviceAccountToken: {audience: orka.ai/storage/b}}\n" +
				"    b:\n      serviceRef: {name: b, port: 8443}\n      clientAuth: {serviceAccountToken: {}}\n",
			want: `storage.adapters.b.clientAuth.serviceAccountToken.audience "orka.ai/storage/b" ` +
				"is also the audience of storage.adapters.a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := helmTemplateStaticChart(t, "--values", writeStorageValues(t, tc.values))
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("helm template error = %v, want %q:\n%s", err, tc.want, output)
			}
		})
	}
}

func TestStaticChartReportsStorageBindingErrorsFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values string
		want   string
	}{
		{
			name:   "unbound adapter without authentication",
			values: "storage: {adapters: {pg: {url: \"https://pg.example.com\"}}}\n",
			want:   "storage.adapters.pg is not bound to any contract",
		},
		{
			name:   "unbound token adapter with url",
			values: "storage: {adapters: {pg: {url: \"https://pg.example.com\", clientAuth: {serviceAccountToken: {}}}}}\n",
			want:   "storage.adapters.pg is not bound to any contract",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := helmTemplateStaticChart(t, "--values", writeStorageValues(t, tc.values))
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("helm template error = %v, want %q:\n%s", err, tc.want, output)
			}
		})
	}
}
