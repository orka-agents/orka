package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

const (
	webhookTestFirstKey  = "<first-key>"
	webhookTestSecondKey = "<second-key>"
	webhookTestThirdKey  = "<third-key>"
	webhookTestEnvKey    = "<env-key>"
)

func TestGitHubWebhookSecretRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	now := time.Unix(100, 0)
	source := &githubWebhookSecretSource{path: path, now: func() time.Time { return now }}
	writeGitHubWebhookTestKey(t, path, webhookTestFirstKey)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestFirstKey, "")

	writeGitHubWebhookTestKey(t, path, webhookTestSecondKey)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestSecondKey, webhookTestFirstKey)

	now = now.Add(time.Second)
	writeGitHubWebhookTestKey(t, path, webhookTestThirdKey)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestThirdKey, webhookTestSecondKey)

	now = now.Add(githubWebhookSecretOverlap - time.Nanosecond)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestThirdKey, webhookTestSecondKey)
	now = now.Add(time.Nanosecond)
	requireGitHubWebhookKeys(t, source, webhookTestThirdKey, "")
}

func TestGitHubWebhookSecretReloadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	now := time.Unix(100, 0)
	source := &githubWebhookSecretSource{path: path, now: func() time.Time { return now }}
	t.Cleanup(func() { githubWebhookSecretReloadFailed.Set(0) })

	source.reload()
	requireGitHubWebhookKeys(t, source, "", "")
	requireGitHubWebhookReloadState(t, 1)
	require.NoError(t, os.Mkdir(path, 0700))
	source.reload()
	requireGitHubWebhookKeys(t, source, "", "")
	requireGitHubWebhookReloadState(t, 1)
	require.NoError(t, os.Remove(path))

	writeGitHubWebhookTestKey(t, path, webhookTestFirstKey)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestFirstKey, "")
	requireGitHubWebhookReloadState(t, 0)
	writeGitHubWebhookTestKey(t, path, webhookTestSecondKey)
	source.reload()

	now = now.Add(githubWebhookSecretOverlap / 2)
	writeGitHubWebhookTestKey(t, path, " \n\t")
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestSecondKey, webhookTestFirstKey)
	requireGitHubWebhookReloadState(t, 1)
	require.NoError(t, os.Remove(path))
	now = now.Add(githubWebhookSecretOverlap / 2)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestSecondKey, "")
	requireGitHubWebhookReloadState(t, 1)

	writeGitHubWebhookTestKey(t, path, webhookTestSecondKey)
	source.reload()
	requireGitHubWebhookKeys(t, source, webhookTestSecondKey, "")
	requireGitHubWebhookReloadState(t, 0)
}

func TestGitHubWebhookSignatureDuringRotation(t *testing.T) {
	t.Setenv(githubWebhookSecretEnv, " "+webhookTestEnvKey+" ")
	t.Setenv(githubWebhookSecretFileEnv, "")
	require.NoError(t, os.Unsetenv(githubWebhookSecretFileEnv))
	envServer := NewServer(nil, nil, ServerConfig{})
	requireGitHubWebhookPingStatus(t, envServer, webhookTestEnvKey, http.StatusAccepted)
	requireGitHubWebhookPingStatus(t, envServer, webhookTestFirstKey, http.StatusUnauthorized)

	path := filepath.Join(t.TempDir(), "secret")
	t.Setenv(githubWebhookSecretFileEnv, path)
	server := NewServer(nil, nil, ServerConfig{})
	source := server.handlers.githubWebhookSecret
	require.NotNil(t, source)
	now := time.Unix(100, 0)
	source.now = func() time.Time { return now }
	t.Cleanup(func() { githubWebhookSecretReloadFailed.Set(0) })
	source.reload()
	requireGitHubWebhookPingStatus(t, server, webhookTestEnvKey, http.StatusServiceUnavailable)

	writeGitHubWebhookTestKey(t, path, webhookTestFirstKey)
	source.reload()
	writeGitHubWebhookTestKey(t, path, webhookTestSecondKey)
	source.reload()
	requireGitHubWebhookPingStatus(t, server, webhookTestFirstKey, http.StatusAccepted)
	requireGitHubWebhookPingStatus(t, server, webhookTestSecondKey, http.StatusAccepted)
	requireGitHubWebhookPingStatus(t, server, webhookTestEnvKey, http.StatusUnauthorized)

	now = now.Add(githubWebhookSecretOverlap)
	requireGitHubWebhookPingStatus(t, server, webhookTestFirstKey, http.StatusUnauthorized)
	requireGitHubWebhookPingStatus(t, server, webhookTestSecondKey, http.StatusAccepted)
}

func writeGitHubWebhookTestKey(t *testing.T, path, key string) {
	t.Helper()
	replacement := path + ".next"
	require.NoError(t, os.WriteFile(replacement, []byte(key), 0600))
	require.NoError(t, os.Rename(replacement, path))
}

func requireGitHubWebhookKeys(t *testing.T, source *githubWebhookSecretSource, wantCurrent, wantPrevious string) {
	t.Helper()
	current, previous := source.keys()
	require.Equal(t, wantCurrent, current)
	require.Equal(t, wantPrevious, previous)
}

func requireGitHubWebhookReloadState(t *testing.T, want float64) {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, githubWebhookSecretReloadFailed.Write(&metric))
	require.Equal(t, want, metric.GetGauge().GetValue())
}

func requireGitHubWebhookPingStatus(t *testing.T, server *Server, key string, want int) {
	t.Helper()
	response := performSignedGitHubWebhook(t, server, githubEventPing, "rotation-ping", key, []byte(`{}`))
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, want, response.StatusCode)
}
