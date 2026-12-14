package api

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	githubWebhookSecretFileEnv      = "ORKA_GITHUB_WEBHOOK_SECRET_FILE"
	githubWebhookSecretPollInterval = 10 * time.Second
	githubWebhookSecretOverlap      = 2 * time.Minute
)

var githubWebhookSecretReloadFailed = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "orka_github_webhook_secret_reload_failed",
	Help: "Whether the last read of the configured GitHub webhook secret file failed or was empty (1 if failed, 0 otherwise).",
})

func init() {
	metrics.Registry.MustRegister(githubWebhookSecretReloadFailed)
}

type githubWebhookSecretSource struct {
	path string
	now  func() time.Time

	mu              sync.RWMutex
	current         string
	previous        string
	previousExpires time.Time
	degraded        bool
}

func (source *githubWebhookSecretSource) reload() {
	contents, err := os.ReadFile(source.path)
	next := strings.TrimSpace(string(contents))

	source.mu.Lock()
	defer source.mu.Unlock()

	if err != nil || next == "" {
		if !source.degraded {
			log.Info("GitHub webhook secret reload degraded: file unavailable or empty")
		}
		source.degraded = true
		githubWebhookSecretReloadFailed.Set(1)
		return
	}

	if source.degraded {
		log.Info("GitHub webhook secret reload recovered")
	}
	source.degraded = false
	githubWebhookSecretReloadFailed.Set(0)
	if next == source.current {
		return
	}
	if source.current != "" {
		source.previous = source.current
		source.previousExpires = source.now().Add(githubWebhookSecretOverlap)
		log.Info("GitHub webhook secret rotated")
	}
	source.current = next
}

func (source *githubWebhookSecretSource) poll(ctx context.Context) {
	ticker := time.NewTicker(githubWebhookSecretPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			source.reload()
		}
	}
}

func (source *githubWebhookSecretSource) keys() (current, previous string) {
	source.mu.RLock()
	defer source.mu.RUnlock()
	if source.previous != "" && source.now().Before(source.previousExpires) {
		return source.current, source.previous
	}
	return source.current, ""
}

func (h *Handlers) githubWebhookKeys() (current, previous string) {
	if h.githubWebhookSecret != nil {
		return h.githubWebhookSecret.keys()
	}
	return strings.TrimSpace(os.Getenv(githubWebhookSecretEnv)), ""
}
