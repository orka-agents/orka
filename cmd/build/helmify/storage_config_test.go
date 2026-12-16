package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const storageAdapterValues = `
storage:
  bindings:
    state: postgres
    artifacts: sqlite
  adapters:
    postgres:
      serviceRef: {name: orka-storage-postgres, port: 8443}
      tls:
        serverName: orka-storage-postgres.orka-test.svc
        caSecretRef: {name: orka-storage-postgres-ca, key: ca.crt}
      clientAuth:
        bearerTokenSecretRef: {name: orka-storage-postgres-client, key: token}
`

type renderedStorage struct {
	deployment appsv1.Deployment
	configMap  *corev1.ConfigMap
}

func (r renderedStorage) controller(t *testing.T) corev1.Container {
	t.Helper()
	if len(r.deployment.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("controller Deployment has %d containers", len(r.deployment.Spec.Template.Spec.Containers))
	}
	return r.deployment.Spec.Template.Spec.Containers[0]
}

func writeStorageValues(t *testing.T, values string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "storage-values.yaml")
	if err := os.WriteFile(path, []byte(values), 0o600); err != nil {
		t.Fatalf("write values: %v", err)
	}
	return path
}

func renderStorage(t *testing.T, values string) renderedStorage {
	t.Helper()
	args := []string{}
	if values != "" {
		args = append(args, "--values", writeStorageValues(t, values))
	}
	return parseRenderedStorage(t, requireHelmRender(t, args...))
}

func parseRenderedStorage(t *testing.T, output string) renderedStorage {
	t.Helper()
	var rendered renderedStorage
	for document := range strings.SplitSeq(output, "\n---\n") {
		var meta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(document), &meta); err != nil {
			continue
		}
		switch {
		case meta.Kind == "Deployment" && meta.Metadata.Name == "test-orka-controller":
			if err := yaml.Unmarshal([]byte(document), &rendered.deployment); err != nil {
				t.Fatalf("decode controller Deployment: %v", err)
			}
		case meta.Kind == "ConfigMap" && meta.Metadata.Name == "test-orka-storage":
			rendered.configMap = &corev1.ConfigMap{}
			if err := yaml.Unmarshal([]byte(document), rendered.configMap); err != nil {
				t.Fatalf("decode storage ConfigMap: %v", err)
			}
		}
	}
	if rendered.deployment.Name == "" {
		t.Fatalf("render has no controller Deployment:\n%s", output)
	}
	return rendered
}

func loadRenderedStorage(t *testing.T, rendered renderedStorage) (*storageconfig.Config, error) {
	t.Helper()
	controller := rendered.controller(t)
	args := []string{}
	for _, arg := range controller.Args {
		if strings.HasPrefix(arg, "--store-") || strings.HasPrefix(arg, "--storage-") {
			args = append(args, arg)
		}
	}
	for i, arg := range args {
		if path, ok := strings.CutPrefix(arg, "--storage-config="); ok {
			if rendered.configMap == nil {
				t.Fatalf("controller reads %s but no storage ConfigMap was rendered", path)
			}
			local := filepath.Join(t.TempDir(), "storage.yaml")
			if err := os.WriteFile(local, []byte(rendered.configMap.Data["storage.yaml"]), 0o600); err != nil {
				t.Fatalf("write rendered configuration: %v", err)
			}
			args[i] = "--storage-config=" + local
		}
	}
	var flags storageconfig.Flags
	fs := flag.NewFlagSet("controller", flag.ContinueOnError)
	flags.AddFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse rendered storage flags %v: %v", args, err)
	}
	return flags.Load()
}

func TestStaticChartDefaultStorageKeepsSQLiteFlags(t *testing.T) {
	t.Parallel()
	for name, values := range map[string]string{
		"chart defaults":                 "",
		"storage block absent":           "storage: null\n",
		"explicit sqlite bindings":       "storage: {bindings: {state: sqlite, artifacts: sqlite}, adapters: {}}\n",
		"bindings absent from the block": "storage: {adapters: {}}\n",
	} {
		t.Run(name, func(t *testing.T) {
			rendered := renderStorage(t, values)
			if rendered.configMap != nil {
				t.Fatalf("default storage rendered a storage ConfigMap: %+v", rendered.configMap)
			}
			controller := rendered.controller(t)
			if !slices.Contains(controller.Args, "--store-backend=sqlite") ||
				!slices.Contains(controller.Args, "--store-path=/data/orka.db") ||
				!slices.Contains(controller.Args, "--store-sqlite-synchronous=normal") {
				t.Fatalf("controller args %v lack the default SQLite flags", controller.Args)
			}
			for _, arg := range controller.Args {
				if strings.HasPrefix(arg, "--storage-config") {
					t.Fatalf("default storage passes %s", arg)
				}
			}
			for _, volume := range rendered.deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "storage-config" {
					t.Fatal("default storage mounts a storage configuration volume")
				}
			}
			if _, ok := rendered.deployment.Spec.Template.Annotations["orka.ai/storage-config-checksum"]; ok {
				t.Fatal("default storage sets a storage configuration checksum")
			}
			cfg, err := loadRenderedStorage(t, rendered)
			if err != nil {
				t.Fatalf("controller rejects the default flags: %v", err)
			}
			if cfg.Source != storageconfig.SourceFlags {
				t.Fatalf("source = %s, want Flags", cfg.Source)
			}
			if plan, err := cfg.Plan(); err != nil || plan.SQLitePath != "/data/orka.db" {
				t.Fatalf("Plan = %+v, %v", plan, err)
			}
			if cfg.AllowPartialWire {
				t.Fatal("default storage allows a partial wire")
			}
		})
	}
}

func TestStaticChartRendersStorageConfiguration(t *testing.T) {
	t.Parallel()
	rendered := renderStorage(t, storageAdapterValues)
	if rendered.configMap == nil {
		t.Fatal("adapter binding rendered no storage ConfigMap")
	}
	controller := rendered.controller(t)
	if slices.Contains(controller.Args, "--store-backend=sqlite") {
		t.Fatalf("controller args %v combine --store-backend with --storage-config", controller.Args)
	}
	if !slices.Contains(controller.Args, "--storage-config=/etc/orka/storage/storage.yaml") ||
		!slices.Contains(controller.Args, "--store-path=/data/orka.db") {
		t.Fatalf("controller args %v lack --storage-config or the SQLite path for artifacts", controller.Args)
	}
	mounted := false
	for _, mount := range controller.VolumeMounts {
		if mount.Name == "storage-config" {
			mounted = mount.MountPath == "/etc/orka/storage" && mount.ReadOnly
		}
	}
	if !mounted {
		t.Fatalf("storage configuration is not mounted read-only at /etc/orka/storage: %+v", controller.VolumeMounts)
	}
	var volume *corev1.Volume
	for i := range rendered.deployment.Spec.Template.Spec.Volumes {
		if rendered.deployment.Spec.Template.Spec.Volumes[i].Name == "storage-config" {
			volume = &rendered.deployment.Spec.Template.Spec.Volumes[i]
		}
	}
	if volume == nil || volume.ConfigMap == nil || volume.ConfigMap.Name != "test-orka-storage" ||
		len(volume.ConfigMap.Items) != 1 || volume.ConfigMap.Items[0].Key != "storage.yaml" {
		t.Fatalf("storage configuration volume = %+v", volume)
	}
	data := rendered.configMap.Data["storage.yaml"]
	sum := sha256.Sum256([]byte(strings.TrimSuffix(data, "\n")))
	checksum := rendered.deployment.Spec.Template.Annotations["orka.ai/storage-config-checksum"]
	if checksum != hex.EncodeToString(sum[:]) {
		t.Fatalf("checksum annotation = %q, want the SHA-256 of the rendered file", checksum)
	}
	if len(rendered.configMap.Data) != 1 || len(rendered.configMap.BinaryData) != 0 {
		t.Fatalf("storage ConfigMap holds %v, want only storage.yaml", rendered.configMap.Data)
	}
}

func TestStaticChartStorageConfigurationLoadsInTheController(t *testing.T) {
	t.Parallel()
	rendered := renderStorage(t, storageAdapterValues)
	cfg, err := loadRenderedStorage(t, rendered)
	data := ""
	if rendered.configMap != nil {
		data = rendered.configMap.Data["storage.yaml"]
	}
	if err != nil {
		t.Fatalf("controller rejects the rendered configuration: %v\n%s", err, data)
	}
	if cfg.Source != storageconfig.SourceFile {
		t.Fatalf("source = %s, want File", cfg.Source)
	}
	state := cfg.Bindings[storagev1.StateContract]
	adapter := state.Source.Adapter
	if state.Backend != "postgres" || adapter == nil || adapter.ServiceRef == nil || adapter.TLS == nil ||
		adapter.TLS.CASecretRef == nil || adapter.ClientAuth == nil || adapter.ClientAuth.BearerTokenSecretRef == nil {
		t.Fatalf("state binding = %+v", state)
	}
	if *adapter.ServiceRef != (storageconfig.ServiceRef{Name: "orka-storage-postgres", Port: 8443}) ||
		adapter.TLS.ServerName != "orka-storage-postgres.orka-test.svc" ||
		*adapter.TLS.CASecretRef != (storageconfig.SecretKeyRef{Name: "orka-storage-postgres-ca", Key: "ca.crt"}) ||
		*adapter.ClientAuth.BearerTokenSecretRef != (storageconfig.SecretKeyRef{
			Name: "orka-storage-postgres-client", Key: "token",
		}) {
		t.Fatalf("state adapter = %+v", adapter)
	}
	artifacts := cfg.Bindings[storagev1.ArtifactsContract]
	if artifacts.Backend != storageconfig.EmbeddedSQLiteBackend || artifacts.Source.EmbeddedSQLite == nil ||
		artifacts.Source.EmbeddedSQLite.Path != "/data/orka.db" {
		t.Fatalf("artifacts binding = %+v", artifacts)
	}
	_, err = cfg.Plan()
	var configErr *storageconfig.Error
	if !errors.As(err, &configErr) || configErr.Reason != storageconfig.ReasonSplitBindingUnsupported ||
		configErr.Contract != storagev1.ArtifactsContract {
		t.Fatalf("Plan error = %v, want SplitBindingUnsupported for artifacts.v1", err)
	}
}

func TestStaticChartStorageAdaptersOnlyOmitSQLitePath(t *testing.T) {
	t.Parallel()
	values := strings.Replace(storageAdapterValues, "artifacts: sqlite", "artifacts: postgres", 1)
	rendered := renderStorage(t, values)
	for _, arg := range rendered.controller(t).Args {
		if strings.HasPrefix(arg, "--store-") {
			t.Fatalf("adapter-only storage passes %s", arg)
		}
	}
	cfg, err := loadRenderedStorage(t, rendered)
	if err != nil {
		t.Fatalf("controller rejects the rendered configuration: %v", err)
	}
	for _, contract := range storageconfig.Contracts {
		if cfg.Bindings[contract].Backend != "postgres" {
			t.Fatalf("%s binding = %+v, want postgres", contract, cfg.Bindings[contract])
		}
	}
	if plan, err := cfg.Plan(); err != nil || plan.Adapter == nil || plan.Adapter.Name != "postgres" {
		t.Fatalf("Plan = %+v, %v; want the postgres adapter", plan, err)
	}
	if cfg.AllowPartialWire {
		t.Fatal("the chart allows a partial wire by default")
	}
}

func TestStaticChartStorageAllowsAPartialWire(t *testing.T) {
	values := strings.Replace(storageAdapterValues, "artifacts: sqlite", "artifacts: postgres", 1) +
		"  experimental: {allowPartialWire: true}\n"
	rendered := renderStorage(t, values)
	if !slices.Contains(rendered.controller(t).Args, "--storage-allow-partial-wire") {
		t.Fatalf("controller args %v lack --storage-allow-partial-wire", rendered.controller(t).Args)
	}
	cfg, err := loadRenderedStorage(t, rendered)
	if err != nil {
		t.Fatalf("controller rejects the rendered flags: %v", err)
	}
	if !cfg.AllowPartialWire {
		t.Fatal("the controller does not read the rendered partial-wire flag")
	}
	sqliteOnly := renderStorage(t, "storage: {experimental: {allowPartialWire: true}}\n")
	for _, arg := range sqliteOnly.controller(t).Args {
		if strings.HasPrefix(arg, "--storage-") {
			t.Fatalf("SQLite-only storage passes %s", arg)
		}
	}
}

func TestStaticChartStorageChecksumFollowsConfiguration(t *testing.T) {
	t.Parallel()
	base := renderStorage(t, storageAdapterValues).deployment.Spec.Template.Annotations["orka.ai/storage-config-checksum"]
	changed := renderStorage(t, strings.Replace(storageAdapterValues, "port: 8443", "port: 9443", 1)).
		deployment.Spec.Template.Annotations["orka.ai/storage-config-checksum"]
	if base == "" || changed == "" || base == changed {
		t.Fatalf("checksum %q did not change to a new value after a port change (got %q)", base, changed)
	}
}

func TestStaticChartStoragePassesUnknownAdapterFieldsToTheController(t *testing.T) {
	t.Parallel()
	values := strings.Replace(storageAdapterValues, "serverName:", "serverNmae:", 1)
	rendered := renderStorage(t, values)
	_, err := loadRenderedStorage(t, rendered)
	var configErr *storageconfig.Error
	if !errors.As(err, &configErr) || configErr.Reason != storageconfig.ReasonInvalidConfiguration ||
		!strings.Contains(err.Error(), "serverNmae") {
		t.Fatalf("loader error = %v, want an InvalidConfiguration naming the misspelled field", err)
	}
}

func TestStaticChartRejectsInvalidStorageValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values string
		want   string
	}{
		{
			name:   "unknown adapter",
			values: "storage: {bindings: {state: postgres, artifacts: sqlite}}\n",
			want:   `storage.bindings.state names "postgres", which is not in storage.adapters`,
		},
		{
			name:   "empty binding",
			values: "storage: {bindings: {state: \"\", artifacts: sqlite}}\n",
			want:   "storage.bindings.state must be",
		},
		{
			name:   "non-string binding",
			values: "storage: {bindings: {state: sqlite, artifacts: 1}}\n",
			want:   "storage.bindings.artifacts must be",
		},
		{
			name:   "unused adapter",
			values: "storage: {adapters: {postgres: {url: \"https://pg.example.com\"}}}\n",
			want:   "storage.adapters.postgres is not bound to any contract",
		},
		{
			name: "reserved adapter name",
			values: "storage:\n  bindings: {state: sqlite, artifacts: sqlite}\n" +
				"  adapters: {sqlite: {url: \"https://pg.example.com\"}}\n",
			want: "storage.adapters.sqlite is reserved",
		},
		{
			name:   "misspelled contract without adapters",
			values: "storage: {bindings: {State: postgres}}\n",
			want:   "storage.bindings.State is not a storage contract",
		},
		{
			name:   "misspelled storage setting",
			values: "storage: {binding: {state: postgres}}\n",
			want:   "storage.binding is not a storage setting",
		},
		{
			name:   "misspelled experimental setting",
			values: "storage: {experimental: {allowPartialWires: true}}\n",
			want:   "storage.experimental.allowPartialWires is not a storage setting",
		},
		{
			name:   "partial wire not a boolean",
			values: "storage: {experimental: {allowPartialWire: \"yes\"}}\n",
			want:   "storage.experimental.allowPartialWire must be true or false",
		},
		{
			name:   "bindings not a map",
			values: "storage: {bindings: postgres}\n",
			want:   "storage.bindings must be a map",
		},
		{
			name:   "empty list as the storage block",
			values: "storage: []\n",
			want:   "storage must be a map",
		},
		{
			name:   "false as the bindings",
			values: "storage: {bindings: false}\n",
			want:   "storage.bindings must be a map",
		},
		{
			name:   "empty list as the adapters",
			values: "storage: {adapters: []}\n",
			want:   "storage.adapters must be a map",
		},
		{
			name:   "adapters as a list",
			values: "storage: {adapters: [postgres]}\n",
			want:   "storage.adapters must be a map",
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

const singleNodePrebindings = "store.persistence.volumeName=held-store,publisher.persistence.volumeName=held-publisher"

func TestSingleNodeDurableClaims(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"store", "publisher"} {
		for _, storageClass := range []string{"", "local-path"} {
			for _, prebound := range []bool{false, true} {
				settings := "singleNode.enabled=true," + role + ".persistence.storageClass=" + storageClass
				var target string
				if prebound {
					settings += "," + singleNodePrebindings
					target = "held-" + role
				}
				text := requireHelmRender(t, "--show-only", "templates/"+role+"-pvc.yaml", "--set", settings)
				var claim corev1.PersistentVolumeClaim
				require.NoError(t, yaml.Unmarshal([]byte(text), &claim))
				require.Equal(t, target, claim.Spec.VolumeName, "%s binding", role)
				require.Equal(t, target, claim.Annotations["storage.orka.ai/prebound-volume"], "%s recorded binding", role)
				if prebound || storageClass != "" {
					require.NotNil(t, claim.Spec.StorageClassName, "%s storage class", role)
					require.Equal(t, storageClass, *claim.Spec.StorageClassName, "%s storage class", role)
				} else {
					require.Nil(t, claim.Spec.StorageClassName, "%s storage class", role)
				}
				require.Equal(t, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, claim.Spec.AccessModes)
			}
		}
	}
}

func TestSingleNodeRejectsInvalidPrebindings(t *testing.T) {
	t.Parallel()
	const enabled = "singleNode.enabled=true,"
	for _, invalid := range []struct{ settings, want string }{
		{singleNodePrebindings, "both persistence.volumeName"},
		{enabled + "store.persistence.volumeName=held-store", "both persistence.volumeName"},
		{enabled + singleNodePrebindings + ",publisher.persistence.volumeName=held-store", "distinct volumes"},
		{enabled + singleNodePrebindings + ",publisher.persistence.volumeName=bad_name", "invalid single-node"},
	} {
		output, err := helmTemplateStaticChart(t, "--set", invalid.settings)
		require.Error(t, err, "%s", invalid.settings)
		require.Contains(t, output, invalid.want)
	}
	for _, role := range []string{"store", "publisher"} {
		for _, value := range []string{"false", "0", "[]"} {
			key := role + ".persistence.volumeName"
			output, err := helmTemplateStaticChart(t, "--set", "singleNode.enabled=true", "--set-json", key+"="+value)
			require.Error(t, err, "%s=%s", key, value)
			require.Contains(t, output, key+" must be a string")
		}
	}
}

func TestSingleNodeClaimUpgrades(t *testing.T) {
	t.Parallel()
	for role, claim := range map[string]string{"store": "test-orka-store", "publisher": "test-orka-workspace-publisher"} {
		target := "held-" + role
		for _, tc := range []struct {
			name, volume, class, want              string
			missing, dynamic, recorded, emptyClass bool
			settings                               string
		}{
			{name: "missing", missing: true},
			{name: "unbound"},
			{
				name:     "assign class to pending claim without class",
				settings: role + ".persistence.storageClass=local-path",
			},
			{
				name: "keep class on pending claim", class: "local-path",
				settings: role + ".persistence.storageClass=local-path",
			},
			{
				name: "clear class on pending claim", class: "local-path",
				want: role + ".persistence.storageClass must match",
			},
			{name: "keep empty class on pending claim", emptyClass: true},
			{
				name: "replace empty class on pending claim", emptyClass: true,
				settings: role + ".persistence.storageClass=local-path",
				want:     role + ".persistence.storageClass must match",
			},
			{name: "unchanged classless binding", volume: target, emptyClass: true},
			{
				name: "unchanged default class", volume: target, class: "local-path",
				settings: role + ".persistence.storageClass=local-path",
			},
			{
				name: "retarget", volume: "other-volume",
				want: "cannot retarget existing persistent volume claim " + claim,
			},
			{
				name: "adopt with wrong class", volume: target, class: "local-path",
				want: role + ".persistence.storageClass must match",
			},
			{name: "keep dynamic", volume: target, class: "local-path", dynamic: true},
			{
				name: "remove recorded binding", volume: target, dynamic: true, recorded: true,
				want: "cannot remove the prebinding for persistent volume claim " + claim,
			},
		} {
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				claims := map[string]corev1.PersistentVolumeClaim{}
				if !tc.missing {
					live := corev1.PersistentVolumeClaim{}
					live.Spec.VolumeName = tc.volume
					if tc.class != "" || tc.emptyClass {
						live.Spec.StorageClassName = &tc.class
					}
					if tc.recorded {
						live.Annotations = map[string]string{"storage.orka.ai/prebound-volume": tc.volume}
					}
					claims[claim] = live
				}
				settings := "singleNode.enabled=true"
				if !tc.dynamic {
					settings += "," + singleNodePrebindings
				}
				if tc.settings != "" {
					settings += "," + tc.settings
				}
				output, err := helmTemplateStaticChartWithClaims(t, claims, settings)
				if tc.want == "" {
					require.NoError(t, err, "%s", output)
				} else {
					require.Error(t, err)
					require.Contains(t, output, tc.want)
				}
			})
		}
	}
}

func helmTemplateStaticChartWithClaims(
	t *testing.T,
	claims map[string]corev1.PersistentVolumeClaim,
	settings string,
) (string, error) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for static chart render tests")
	}
	chartDir := filepath.Join(t.TempDir(), "static")
	require.NoError(t, os.CopyFS(chartDir, os.DirFS("static")))
	forceStaticChartNamespaceMode(t, chartDir, "harness-v2")

	helpersPath := filepath.Join(chartDir, "templates", "_helpers.tpl")
	helpers, err := os.ReadFile(helpersPath)
	require.NoError(t, err)
	fixtures, err := json.Marshal(claims)
	require.NoError(t, err)
	const lookup = `{{- $existing := lookup "v1" "PersistentVolumeClaim" $.Release.Namespace $claim -}}`
	forced := `{{- $existing := get (fromJson ` + strconv.Quote(string(fixtures)) + `) $claim -}}`
	require.Contains(t, string(helpers), lookup)
	require.NoError(t, os.WriteFile(helpersPath, []byte(strings.Replace(string(helpers), lookup, forced, 1)), 0o600))

	defaults := staticChartDefaultArgs()
	args := make([]string, 0, 8+len(defaults))
	args = append(args, "template", "test", chartDir, "--namespace", "orka-test", "--is-upgrade")
	args = append(args, defaults...)
	args = append(args, "--set", settings)
	output, err := exec.Command(helm, args...).CombinedOutput()
	return string(output), err
}
