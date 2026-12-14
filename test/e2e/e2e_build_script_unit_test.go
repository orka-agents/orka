//go:build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestE2EBuildScriptPlansEveryImageTheSuiteBuilds(t *testing.T) {
	for _, suite := range []string{"standard", "gateway"} {
		t.Run(suite, func(t *testing.T) {
			t.Setenv("E2E_IMAGE_SUITE", suite)
			t.Setenv(gatewayE2EEnvVar, "false")
			if suite == "gateway" {
				t.Setenv(gatewayE2EEnvVar, "true")
			}
			checkBuildPlan(t)
		})
	}
}

func checkBuildPlan(t *testing.T) {
	t.Helper()
	script := filepath.Join("..", "..", "scripts", "e2e-build-images.sh")
	output, err := exec.Command("bash", script, "plan").Output()
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var planned []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		group, command, ok := strings.Cut(line, "\t")
		if !ok || group == "" || command == "" {
			t.Fatalf("malformed plan line %q", line)
		}
		planned = append(planned, command)
	}
	var built []string
	for _, build := range e2eImageBuilds() {
		built = append(built, strings.Join(build.args, " "))
	}
	slices.Sort(planned)
	slices.Sort(built)
	if !slices.Equal(planned, built) {
		t.Fatalf("scripts/e2e-build-images.sh plans %v, but the suite builds %v", planned, built)
	}
}
