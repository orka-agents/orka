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

	"github.com/orka-agents/orka/internal/cli/client"
)

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   cliStatusKey,
		Short: "Show system overview (health, tasks, agents)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			apiClient := newClientFromCmd(cmd)
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()
			runStatus(ctx, apiClient, cmd.OutOrStdout(), cmd.ErrOrStderr())
			return nil
		},
	}
}

func runStatus(ctx context.Context, apiClient *client.Client, stdout, stderr io.Writer) {
	_, _ = fmt.Fprintln(stdout, "Orka Status")
	_, _ = fmt.Fprintln(stdout, "─────────────")

	if _, err := apiClient.AuthWhoAmI(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "  API:     ✗ %s. Skipping task and agent queries.\n", statusAPIError(err))
		return
	}
	_, _ = fmt.Fprintln(stdout, "  API:     ✓ Reachable")
	_, _ = fmt.Fprintln(stdout)

	tasks, err := apiClient.ListTasks(ctx, client.ListTasksOptions{Limit: 100})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "  Tasks:   ✗ Error (%v)\n", err)
	} else {
		printStatusTasks(stdout, tasks)
	}
	_, _ = fmt.Fprintln(stdout)

	agents, err := apiClient.ListAgents(ctx, client.ListOptions{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "  Agents:  ✗ Error (%v)\n", err)
	} else {
		_, _ = fmt.Fprintf(stdout, "  Agents:    %d\n", len(agents))
	}
	_, _ = fmt.Fprintln(stdout)

	healthy, healthErr := apiClient.HealthCheck(ctx)
	_, _ = fmt.Fprintf(stdout, "  Health:  %s\n", statusProbeResult(healthy, healthErr, "✓ Healthy", "✗ Unhealthy"))
	ready, readyErr := apiClient.ReadyCheck(ctx)
	_, _ = fmt.Fprintf(stdout, "  Ready:   %s\n", statusProbeResult(ready, readyErr, "✓ Ready", "✗ Not Ready"))
}

func statusAPIError(err error) string {
	var responseErr *client.HTTPResponseError
	if !errors.As(err, &responseErr) {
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
		var responseErr *client.HTTPResponseError
		if errors.As(err, &responseErr) {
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

func printStatusTasks(stdout io.Writer, tasks []client.TaskSummary) {
	counts := map[string]int{}
	for _, task := range tasks {
		counts[task.Phase]++
	}
	_, _ = fmt.Fprintln(stdout, "  Tasks:")
	_, _ = fmt.Fprintf(stdout, "    Pending:    %d\n", counts["Pending"])
	_, _ = fmt.Fprintf(stdout, "    Running:    %d\n", counts["Running"])
	_, _ = fmt.Fprintf(stdout, "    Succeeded:  %d\n", counts["Succeeded"])
	_, _ = fmt.Fprintf(stdout, "    Failed:     %d\n", counts["Failed"])
	if counts["Scheduled"] > 0 {
		_, _ = fmt.Fprintf(stdout, "    Scheduled:  %d\n", counts["Scheduled"])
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
