/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"slices"
	"testing"
)

func TestCoordinatorProxyToolsIncludePRCIWorkflowTools(t *testing.T) {
	t.Parallel()
	for _, toolName := range []string{"create_agent", "create_pr_monitor", "create_pull_request", "check_pull_request_ci"} {
		if !slices.Contains(coordinatorProxyTools, toolName) {
			t.Fatalf("coordinatorProxyTools missing %q", toolName)
		}
	}
}
