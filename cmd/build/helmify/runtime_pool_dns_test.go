package main

import (
	"slices"
	"strings"
	"testing"
)

func TestStaticChartRuntimePoolClusterDNSIsOffByDefault(t *testing.T) {
	t.Parallel()
	const flag = "--acp-runtime-pool-cluster-dns"
	args := renderedControllerDeployment(t).Spec.Template.Spec.Containers[0].Args
	if slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, flag) }) {
		t.Fatalf("default controller args enable runtime Pod cluster DNS:\n%s", strings.Join(args, "\n"))
	}
	enabled := renderedControllerDeployment(t, "--set", "controller.acpRuntime.pool.clusterDNS=true")
	args = enabled.Spec.Template.Spec.Containers[0].Args
	if !containsString(args, flag+"=true") {
		t.Fatalf("controller args are missing %s=true:\n%s", flag, strings.Join(args, "\n"))
	}
}
