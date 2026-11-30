package main

import (
	"strings"
	"testing"
)

func TestStaticChartRendersRuntimeSchedulingFlags(t *testing.T) {
	t.Run("off by default", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t, "--show-only", "templates/deployment.yaml")
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		for _, flag := range []string{
			"--acp-runtime-node-selector", "--acp-runtime-tolerations", "--acp-runtime-class-name",
		} {
			if strings.Contains(output, flag) {
				t.Fatalf("default render unexpectedly sets %s:\n%s", flag, output)
			}
		}
	})

	t.Run("rejects an empty node selector value", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set-string", "controller.acpRuntime.nodeSelector.pool=",
			"--show-only", "templates/deployment.yaml",
		)
		if err == nil || !strings.Contains(output, `controller.acpRuntime.nodeSelector["pool"] must have a non-empty value`) {
			t.Fatalf("helm render error = %v, want empty-value rejection:\n%s", err, output)
		}
	})

	t.Run("rejects a non-linux OS node selector", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set-string", "controller.acpRuntime.nodeSelector.kubernetes\\.io/os=windows",
			"--show-only", "templates/deployment.yaml",
		)
		if err == nil || !strings.Contains(output, "conflicts with the Linux-only runtime Pods") {
			t.Fatalf("helm render error = %v, want OS conflict rejection:\n%s", err, output)
		}
	})

	t.Run("renders node selector, tolerations and runtime class", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set-string", "controller.acpRuntime.nodeSelector.orka\\.example\\.com/pool=agent-runtimes",
			"--set-string", "controller.acpRuntime.nodeSelector.kubernetes\\.io/arch=amd64",
			"--set", "controller.acpRuntime.tolerations[0].key=orka.example.com/pool",
			"--set", "controller.acpRuntime.tolerations[0].operator=Equal",
			"--set", "controller.acpRuntime.tolerations[0].value=agent-runtimes",
			"--set", "controller.acpRuntime.tolerations[0].effect=NoSchedule",
			"--set", "controller.acpRuntime.runtimeClassName=kata",
			"--show-only", "templates/deployment.yaml",
		)
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		for _, want := range []string{
			`"--acp-runtime-node-selector=kubernetes.io/arch=amd64,orka.example.com/pool=agent-runtimes"`,
			`"--acp-runtime-tolerations=[{\"effect\":\"NoSchedule\",\"key\":\"orka.example.com/pool\",` +
				`\"operator\":\"Equal\",\"value\":\"agent-runtimes\"}]"`,
			`"--acp-runtime-class-name=kata"`,
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("render is missing %s:\n%s", want, output)
			}
		}
	})
}
