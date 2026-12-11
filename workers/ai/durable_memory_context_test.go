/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/workerenv"
)

func durableMemoryServer(t *testing.T, statuses ...int) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := int(calls.Add(1))
		if r.URL.Path != "/internal/v1/memories/test-ns" || r.Header.Get("Authorization") != "Bearer worker-token" {
			t.Errorf("request = %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		status := statuses[len(statuses)-1]
		if call <= len(statuses) {
			status = statuses[call-1]
		}
		if status != http.StatusOK {
			http.Error(w, "unavailable", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"mem-a","namespace":"test-ns","content":"Run make test before handoff."}]`))
	}))
	t.Cleanup(server.Close)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "test-ns")
	t.Setenv(workerenv.TaskName, "task-a")
	t.Setenv(workerenv.ServiceAccountToken, "worker-token")
	previous := durableMemoryRetryBackoff
	durableMemoryRetryBackoff = time.Millisecond
	t.Cleanup(func() { durableMemoryRetryBackoff = previous })
	return &calls
}

func TestLoadDurableMemoryContextRetriesWhileWorkerIdentityPublishes(t *testing.T) {
	calls := durableMemoryServer(t, http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK)
	got := loadDurableMemoryContext(context.Background())
	require.Contains(t, got, "Run make test before handoff.")
	require.Equal(t, int32(3), calls.Load())
}

func TestLoadDurableMemoryContextStopsRetryingUnavailableController(t *testing.T) {
	calls := durableMemoryServer(t, http.StatusServiceUnavailable)
	require.Empty(t, loadDurableMemoryContext(context.Background()))
	require.Equal(t, int32(durableMemoryUnavailableRetries+1), calls.Load())
}

func TestLoadDurableMemoryContextDoesNotRetryARefusal(t *testing.T) {
	calls := durableMemoryServer(t, http.StatusForbidden, http.StatusOK)
	require.Empty(t, loadDurableMemoryContext(context.Background()))
	require.Equal(t, int32(1), calls.Load())
}
