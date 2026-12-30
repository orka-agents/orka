/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/cli/client"
)

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   cliStatusKey,
		Short: "Show system overview (health, tasks, agents)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			apiClient := newClientFromCmd(cmd)
			runStatus(cmd.Context(), apiClient, cmd.OutOrStdout(), cmd.ErrOrStderr())
			return nil
		},
	}
}

const (
	statusAPITimeout   = 10 * time.Second
	statusProbeTimeout = 5 * time.Second
)

func runStatus(ctx context.Context, apiClient *client.Client, stdout, stderr io.Writer) {
	runStatusWithTimeouts(ctx, apiClient, stdout, stderr, statusAPITimeout, statusProbeTimeout)
}

func runStatusWithTimeouts(ctx context.Context, apiClient *client.Client, stdout, stderr io.Writer, apiTimeout, probeTimeout time.Duration) {
	_, _ = fmt.Fprintln(stdout, "Orka Status")
	_, _ = fmt.Fprintln(stdout, "─────────────")

	apiCtx, cancelAPI := context.WithTimeout(ctx, apiTimeout)
	defer cancelAPI()
	runStatusAPI(apiCtx, apiClient, stdout, stderr)

	healthCtx, cancelHealth := context.WithTimeout(ctx, probeTimeout)
	defer cancelHealth()
	healthy, healthErr := apiClient.HealthCheck(healthCtx)
	_, _ = fmt.Fprintf(stdout, "  Health:  %s\n", statusProbeResult(healthy, healthErr, "✓ Healthy", "✗ Unhealthy"))
	readyCtx, cancelReady := context.WithTimeout(ctx, probeTimeout)
	defer cancelReady()
	ready, readyErr := apiClient.ReadyCheck(readyCtx)
	_, _ = fmt.Fprintf(stdout, "  Ready:   %s\n", statusProbeResult(ready, readyErr, "✓ Ready", "✗ Not Ready"))
}

func runStatusAPI(ctx context.Context, apiClient *client.Client, stdout, stderr io.Writer) {
	if _, err := apiClient.AuthWhoAmI(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "  API:     ✗ %s. Skipping task and agent queries.\n", statusAPIError(err))
		_, _ = fmt.Fprintln(stdout)
		return
	}
	_, _ = fmt.Fprintln(stdout, "  API:     ✓ Reachable")
	_, _ = fmt.Fprintln(stdout)

	tasks, err := apiClient.ListTasksPage(ctx, client.ListTasksOptions{Namespace: apiClient.Namespace, Limit: 100})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "  Tasks:   ✗ Error (%v)\n", err)
	} else {
		var counts map[string]int
		if tasks.Continue != "" {
			if counts, err = apiClient.CountTasks(ctx); err != nil {
				_, _ = fmt.Fprintf(stderr, "  Tasks:   counting only the first %d (%v)\n", len(tasks.Items), err)
			}
		}
		printStatusTasks(stdout, tasks.Items, counts)
	}
	_, _ = fmt.Fprintln(stdout)

	agents, err := apiClient.ListAgents(ctx, apiClient.Namespace)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "  Agents:  ✗ Error (%v)\n", err)
	} else {
		_, _ = fmt.Fprintf(stdout, "  Agents:    %d\n", len(agents))
	}
	_, _ = fmt.Fprintln(stdout)
}

func statusAPIError(err error) string {
	responseErr, ok := errors.AsType[*client.HTTPResponseError](err)
	if !ok {
		return "Could not complete the API identity check"
	}
	switch responseErr.StatusCode {
	case http.StatusUnauthorized:
		return "Authentication failed (HTTP 401); run 'orka auth login' or 'orka login'"
	case http.StatusForbidden:
		return "Authorization failed (HTTP 403)"
	default:
		return fmt.Sprintf("Identity check rejected (HTTP %d)", responseErr.StatusCode)
	}
}

func statusProbeResult(ok bool, err error, success, failure string) string {
	if err != nil {
		if responseErr, isHTTP := errors.AsType[*client.HTTPResponseError](err); isHTTP {
			if responseErr.StatusCode == http.StatusNotFound {
				return "not exposed"
			}
			return fmt.Sprintf("✗ Probe failed (HTTP %d)", responseErr.StatusCode)
		}
		return "✗ Probe failed"
	}
	if ok {
		return success
	}
	return failure
}

func printStatusTasks(stdout io.Writer, tasks []client.TaskSummary, counts map[string]int) {
	if counts == nil {
		counts = map[string]int{}
		for _, task := range tasks {
			counts[task.Phase]++
		}
	}
	_, _ = fmt.Fprintln(stdout, "  Tasks:")
	_, _ = fmt.Fprintf(stdout, "    Pending:    %d\n", counts["Pending"])
	_, _ = fmt.Fprintf(stdout, "    Running:    %d\n", counts["Running"])
	_, _ = fmt.Fprintf(stdout, "    Succeeded:  %d\n", counts["Succeeded"])
	_, _ = fmt.Fprintf(stdout, "    Failed:     %d\n", counts["Failed"])
	for _, phase := range []corev1alpha1.TaskPhase{corev1alpha1.TaskPhaseFinalizing, corev1alpha1.TaskPhaseCancelled, corev1alpha1.TaskPhaseScheduled} {
		if count := counts[string(phase)]; count > 0 {
			_, _ = fmt.Fprintf(stdout, "    %-11s %d\n", phase+":", count)
		}
	}

	var printedHeader bool
	for _, task := range tasks {
		if task.Iteration > 0 {
			if !printedHeader {
				_, _ = fmt.Fprintln(stdout, "\n  Autonomous Tasks:")
				printedHeader = true
			}
			_, _ = fmt.Fprintf(stdout, "    %s: iteration %d (%s)\n", task.Name, task.Iteration, task.Phase)
		}
	}
}
