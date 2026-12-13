package main

import (
	"strings"
	"testing"
)

func TestStaticChartRendersToolboxFlags(t *testing.T) {
	t.Parallel()
	t.Run("off by default", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t, "--show-only", "templates/deployment.yaml")
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		if strings.Contains(output, "--acp-toolbox") {
			t.Fatalf("default render unexpectedly enabled toolboxes:\n%s", output)
		}
	})

	t.Run("rejects an empty node selector value", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set", "controller.acpRuntime.toolboxes.enabled=true",
			"--set-string", "controller.acpRuntime.toolboxes.nodeSelector.zone=",
			"--show-only", "templates/deployment.yaml",
		)
		if err == nil || !strings.Contains(output, "nodeSelector[\"zone\"] must have a non-empty value") {
			t.Fatalf("helm render error = %v, want empty-value rejection:\n%s", err, output)
		}
	})

	t.Run("rejects a non-linux OS node selector", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set", "controller.acpRuntime.toolboxes.enabled=true",
			"--set-string", "controller.acpRuntime.toolboxes.nodeSelector.kubernetes\\.io/os=windows",
			"--show-only", "templates/deployment.yaml",
		)
		if err == nil || !strings.Contains(output, "conflicts with the Linux-only runtime Pods") {
			t.Fatalf("helm render error = %v, want OS conflict rejection:\n%s", err, output)
		}
	})

	t.Run("enabled with registries, pull secrets, node selector and mount method", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set", "controller.acpRuntime.toolboxes.enabled=true",
			"--set", "controller.acpRuntime.toolboxes.allowedRegistries[0]=registry.example.com/tools",
			"--set", "controller.acpRuntime.toolboxes.allowedRegistries[1]=ghcr.io/my-org",
			"--set", "controller.acpRuntime.toolboxes.imagePullSecrets[0]=toolbox-pull",
			"--set-string", "controller.acpRuntime.toolboxes.nodeSelector.kubernetes\\.io/arch=amd64",
			"--set", "controller.acpRuntime.toolboxes.mountMethod=imageVolume",
			"--show-only", "templates/deployment.yaml",
		)
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		for _, want := range []string{
			"--acp-toolboxes-enabled=true",
			`"--acp-toolbox-allowed-registries=registry.example.com/tools,ghcr.io/my-org"`,
			`"--acp-toolbox-image-pull-secrets=toolbox-pull"`,
			`"--acp-toolbox-node-selector=kubernetes.io/arch=amd64"`,
			"--acp-toolbox-mount-method=imageVolume",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("render is missing %s:\n%s", want, output)
			}
		}
	})
}

func TestStaticChartRendersSkillFlag(t *testing.T) {
	t.Parallel()
	t.Run("off by default", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t, "--show-only", "templates/deployment.yaml")
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		if strings.Contains(output, "--acp-skills-enabled") {
			t.Fatalf("default render unexpectedly enabled skills:\n%s", output)
		}
	})

	t.Run("requires toolboxes", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set", "controller.acpRuntime.skills.enabled=true",
			"--show-only", "templates/deployment.yaml",
		)
		if err == nil || !strings.Contains(output, "skills.enabled requires controller.acpRuntime.toolboxes.enabled") {
			t.Fatalf("helm render error = %v, want toolbox requirement:\n%s", err, output)
		}
	})

	t.Run("enabled with toolboxes", func(t *testing.T) {
		output, err := helmTemplateStaticChart(t,
			"--set", "controller.acpRuntime.toolboxes.enabled=true",
			"--set", "controller.acpRuntime.toolboxes.allowedRegistries[0]=registry.example.com/skills",
			"--set", "controller.acpRuntime.skills.enabled=true",
			"--show-only", "templates/deployment.yaml",
		)
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		for _, want := range []string{"--acp-toolboxes-enabled=true", "--acp-skills-enabled=true"} {
			if !strings.Contains(output, want) {
				t.Fatalf("render is missing %s:\n%s", want, output)
			}
		}
	})
}
