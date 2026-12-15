package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/acp"
)

type runtimeDockerfileCase struct {
	provider       string
	dockerfile     string
	requiredPins   []string
	extraForbidden []string
	allowedSteps   []string
}

var universalForbiddenSubstrings = []string{
	"apt-get ", "apk add", "git clone", "npm install", "RUN npx ", "RUN curl ", "RUN wget ", "ADD http",
	"GITHUB_" + "TOKEN", "GH_" + "TOKEN", "SSH_AUTH_SOCK",
	"OPENAI_API_" + "KEY=", "OPENCODE_SERVER_" + "PASS" + "WORD=", "ARG API_" + "KEY", "ARG TO" + "KEN",
	":latest",
}

var (
	debianUpgradeStep = "RUN set -eu; \\\n" +
		"    apt-get update --error-on=any; \\\n" +
		"    DEBIAN_FRONTEND=noninteractive apt-get -y upgrade; \\\n" +
		"    apt-get clean; \\\n" +
		"    rm -rf /var/lib/apt/lists/*\n"
	claudeLockOverrideStep = "RUN set -eu; \\\n" +
		"    npm pkg set overrides.cross-spawn=7.1.2 overrides.body-parser=2.4.0 overrides.qs=6.17.2; \\\n" +
		"    npm install --package-lock-only --ignore-scripts --no-audit --no-fund " +
		"--registry=https://registry.npmjs.org/; \\\n" +
		"    printf '%s  %s\\n' '" + acp.ClaudeACPRuntimeLockSHA256 + "' package-lock.json | sha256sum -c -\n" +
		"RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund " +
		"--registry=https://registry.npmjs.org/\n"
	forbiddenFetchTools = []string{"curl ", "wget "}
	forbiddenMuslTriple = "unknown-linux-musl"
	forbiddenBareNpx    = "npx "
)

func runtimeDockerfileCases() []runtimeDockerfileCase {
	return []runtimeDockerfileCase{
		{
			provider:   "codex",
			dockerfile: "codex/Dockerfile",
			requiredPins: []string{
				acp.CodexACPVersion,
				acp.CodexACPSourceCommit,
				acp.CodexACPTarSHA256,
				acp.CodexACPOrkaPatchSHA256,
				acp.CodexACPOrkaDistSHA256,
				acp.CodexCLIVersion,
				acp.CodexCLISourceCommit,
				acp.CodexCLILinuxX64SHA256,
				acp.CodexCLILinuxARM64SHA256,
			},
			extraForbidden: forbiddenFetchTools,
			allowedSteps:   []string{debianUpgradeStep},
		},
		{
			provider:   "claude",
			dockerfile: "claude/Dockerfile",
			requiredPins: []string{
				acp.ClaudeACPVersion,
				acp.ClaudeACPSourceCommit,
				acp.ClaudeACPTarSHA256,
				acp.ClaudeAgentSDKVersion,
				acp.ClaudeCodeVersion,
				acp.ClaudeSDKLinuxX64SHA256,
				acp.ClaudeSDKLinuxARM64SHA256,
				acp.ClaudeACPRuntimeLockSHA256,
			},
			extraForbidden: append([]string{forbiddenMuslTriple}, forbiddenFetchTools...),
			allowedSteps:   []string{claudeLockOverrideStep, debianUpgradeStep},
		},
		{
			provider:   "copilot",
			dockerfile: "copilot/Dockerfile",
			requiredPins: []string{
				acp.CopilotCLIVersion,
				acp.CopilotCLISourceCommit,
				acp.CopilotCLILinuxX64SHA256,
				acp.CopilotCLILinuxARM64SHA256,
			},
			extraForbidden: []string{forbiddenMuslTriple},
			allowedSteps:   []string{debianUpgradeStep},
		},
		{
			provider:   "opencode",
			dockerfile: "opencode/Dockerfile",
			requiredPins: []string{
				acp.OpenCodeVersion,
				acp.OpenCodeSourceCommit,
				acp.OpenCodeSourceTarSHA256,
				acp.OpenCodeLinuxX64BaselineTarSHA256,
				acp.OpenCodeLinuxARM64TarSHA256,
				acp.OpenCodeLinuxX64BinarySHA256,
				acp.OpenCodeLinuxARM64BinarySHA256,
				acp.OpenCodeRipgrepVersion,
				acp.OpenCodeRipgrepDebianVersion,
				acp.OpenCodeRipgrepLinuxX64DebSHA256,
				acp.OpenCodeRipgrepLinuxARM64DebSHA256,
				acp.OpenCodeRipgrepLinuxX64BinarySHA256,
				acp.OpenCodeRipgrepLinuxARM64BinarySHA256,
				acp.OpenCodeRootInstructionSHA256,
				acp.OpenCodeImageNoticeSHA256,
			},
			extraForbidden: append([]string{forbiddenMuslTriple, forbiddenBareNpx}, forbiddenFetchTools...),
			allowedSteps:   []string{debianUpgradeStep},
		},
	}
}

func TestRuntimeDockerfilesArePinnedAndHardened(t *testing.T) {
	t.Parallel()
	for _, tc := range runtimeDockerfileCases() {
		t.Run(tc.provider, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(tc.dockerfile)
			if err != nil {
				t.Fatal(err)
			}
			contents := string(data)

			for line := range strings.SplitSeq(contents, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "FROM ") && !strings.Contains(trimmed, "@sha256:") {
					t.Errorf("un-pinned base image: %s", line)
				}
			}

			scanned := contents
			for _, step := range tc.allowedSteps {
				if count := strings.Count(contents, step); count != 1 {
					t.Errorf("Dockerfile contains %d copies of allowed step %q, want 1", count, step)
				}
				scanned = strings.Replace(scanned, step, "", 1)
			}
			if slices.Contains(tc.allowedSteps, debianUpgradeStep) &&
				strings.Index(contents, debianUpgradeStep) < strings.LastIndex(contents, "\nFROM ") {
				t.Error("Debian package upgrade must run in the final stage")
			}

			forbidden := append(append([]string(nil), universalForbiddenSubstrings...), tc.extraForbidden...)
			for _, value := range forbidden {
				if strings.Contains(scanned, value) {
					t.Errorf("Dockerfile contains forbidden mutable or secret-bearing surface %q", value)
				}
			}

			for _, pin := range tc.requiredPins {
				if pin == "" {
					t.Fatal("empty required pin constant")
				}
				if !strings.Contains(contents, pin) {
					t.Errorf("Dockerfile is missing pinned artifact reference %q from internal/acp/pins.go", pin)
				}
			}

			for _, required := range []string{
				"ORKA_ACP_PROVIDER=" + tc.provider,
				"ENTRYPOINT [\"/usr/local/bin/orka-acp-runtime\"]",
			} {
				if !strings.Contains(contents, required) {
					t.Errorf("Dockerfile is missing %q", required)
				}
			}
		})
	}
}

func TestAgentKitDockerfileRequiresFrozenRuntimeImage(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("agentkit", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	helper, err := os.ReadFile(filepath.Join("agentkit", "prepare-overlay.sh"))
	if err != nil {
		t.Fatal(err)
	}
	contents := string(data)
	for _, required := range []string{
		"ARG AGENTKIT_RUNTIME_IMAGE",
		"ARG AGENTKIT_ADAPTER_DIGEST",
		"FROM --platform=$TARGETPLATFORM ${AGENTKIT_RUNTIME_IMAGE} AS runtime-source",
		"FROM supervisor-builder AS runtime-preparer",
		"RUN --mount=from=runtime-source,target=/runtime,ro",
		"sh workers/acp/images/agentkit/prepare-overlay.sh /runtime /out/prepared",
	} {
		if !strings.Contains(contents, required) {
			t.Errorf("AgentKit Dockerfile is missing %q", required)
		}
	}
	preparation := contents + "\n" + string(helper)
	for _, required := range []string{
		"case \"$AGENTKIT_RUNTIME_IMAGE\" in *@sha256:*",
		"test \"${#digest}\" -eq 64",
		"case \"$digest\" in *[!0-9a-f]*)",
		"case \"$AGENTKIT_ADAPTER_DIGEST\" in sha256:*",
		"test \"${#adapter_digest}\" -eq 64",
		"case \"$adapter_digest\" in *[!0-9a-f]*)",
		"test \"$AGENTKIT_ADAPTER_DIGEST\" = \"sha256:$digest\"",
		"serve=$(resolve_source /opt/agentkit/bin/agentkit-serve)",
		"test -x \"$serve\"",
		"config=$(resolve_source /agent/agent.yaml)",
		"test -s \"$config\"",
		"chown -R 0:0 \"$overlay/opt/agentkit\"",
		"chmod -R a+rX,go-w \"$overlay/opt/agentkit\"",
		"chown 0:0 \"$overlay/agent\" \"$overlay${config#\"$source\"}\"",
		"chmod 0555 \"$overlay/agent\"",
		"chmod 0711 \"$overlay/sessions\"",
		"chmod 0444 \"$overlay${config#\"$source\"}\"",
	} {
		if !strings.Contains(preparation, required) {
			t.Errorf("AgentKit build-stage preparation is missing %q", required)
		}
	}
	for _, forbidden := range universalForbiddenSubstrings {
		if strings.Contains(preparation, forbidden) {
			t.Errorf("AgentKit composition contains forbidden mutable or secret-bearing surface %q", forbidden)
		}
	}

	lastFrom := strings.LastIndex(contents, "FROM ")
	finalBase := "FROM --platform=$TARGETPLATFORM ${AGENTKIT_RUNTIME_IMAGE}\n"
	if lastFrom < 0 || !strings.HasPrefix(contents[lastFrom:], finalBase) {
		t.Fatal("AgentKit runtime image is not the final base stage")
	}
	finalStage := contents[lastFrom:]
	for line := range strings.SplitSeq(finalStage, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && strings.EqualFold(fields[0], "RUN") {
			t.Errorf("AgentKit final stage must not execute RUN instructions: %s", line)
		}
	}
	for _, required := range []string{
		"COPY --from=runtime-preparer /out/prepared/ /",
		"ORKA_ACP_PROVIDER=agentkit",
		"ORKA_ACP_AGENTKIT_ADAPTER_DIGEST=${AGENTKIT_ADAPTER_DIGEST}",
		"ai.orka.acp.adapter.name=\"agentkit-serve-acp\"",
		"CMD []",
		"ENTRYPOINT [\"/usr/local/bin/orka-acp-runtime\"]",
	} {
		if !strings.Contains(finalStage, required) {
			t.Errorf("AgentKit final stage is missing %q", required)
		}
	}
}

func TestFoundryDockerfileRequiresFrozenRuntimeImage(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("foundry", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	contents := string(data)
	for _, required := range []string{
		"ARG FOUNDRY_RUNTIME_IMAGE\n",
		"ARG FOUNDRY_ADAPTER_DIGEST\n",
		"FROM --platform=$TARGETPLATFORM ${FOUNDRY_RUNTIME_IMAGE} AS foundry",
		"case \"$FOUNDRY_RUNTIME_IMAGE\" in *@sha256:*",
		"test \"${#digest}\" -eq 64",
		"case \"$digest\" in *[!0-9a-f]*)",
		"test \"$FOUNDRY_ADAPTER_DIGEST\" = \"sha256:$digest\"",
		"COPY --from=foundry /agent-runtime-foundry /out/agent-runtime-foundry",
		"COPY --from=foundry /agent/foundry.json /out/agent/foundry.json",
		"test -x /out/agent-runtime-foundry",
		"test -s /out/agent/foundry.json",
		"test \"$TARGETOS\" = linux",
		"case \"$TARGETARCH\" in amd64|arm64)",
		"chmod 0711 /out/sessions",
		"chmod 0555 /out/agent /out/agent-runtime-foundry",
		"chmod 0444 /out/agent/foundry.json",
	} {
		if !strings.Contains(contents, required) {
			t.Errorf("Foundry Dockerfile is missing %q", required)
		}
	}
	forbidden := append([]string{
		"AZURE_CLIENT_" + "SECRET=", "AZURE_FEDERATED_" + "TOKEN_FILE=",
		"FOUNDRY_RUNTIME_IMAGE=", "FOUNDRY_ADAPTER_DIGEST=sha256:",
	}, universalForbiddenSubstrings...)
	for _, value := range forbidden {
		if strings.Contains(contents, value) {
			t.Errorf("Foundry Dockerfile contains forbidden mutable or credential default %q", value)
		}
	}
	lastFrom := strings.LastIndex(contents, "FROM ")
	finalBase := "FROM --platform=$TARGETPLATFORM ${FOUNDRY_RUNTIME_IMAGE}\n"
	if lastFrom < 0 || !strings.HasPrefix(contents[lastFrom:], finalBase) {
		t.Fatal("Foundry runtime image is not the final base stage")
	}
	for _, required := range []string{
		"ORKA_ACP_PROVIDER=foundry",
		"ORKA_ACP_FOUNDRY_ADAPTER_DIGEST=${FOUNDRY_ADAPTER_DIGEST}",
		"ai.orka.acp.adapter.name=\"foundry-serve-acp\"",
		"COPY --from=supervisor-builder --chown=0:0 /out/orka-acp-runtime /usr/local/bin/orka-acp-runtime",
		"COPY --from=supervisor-builder --chown=0:0 /out/orka-acp-exec-helper /usr/local/bin/orka-acp-exec-helper",
		"COPY --from=supervisor-builder --chown=0:0 /out/agent-runtime-foundry /agent-runtime-foundry",
		"COPY --from=supervisor-builder --chown=0:0 /out/agent /agent",
		"COPY --from=supervisor-builder --chown=0:0 /out/sessions /sessions",
		"USER 0:0\n",
		"CMD []",
		"ENTRYPOINT [\"/usr/local/bin/orka-acp-runtime\"]",
	} {
		if !strings.Contains(contents[lastFrom:], required) {
			t.Errorf("Foundry final stage is missing %q", required)
		}
	}
}

func TestCopilotPinIsNewerThanCredentiallessBYOKACPFixBoundary(t *testing.T) {
	t.Parallel()
	got := parseVersionCore(t, acp.CopilotCLIVersion)
	fixBoundary := [3]int{1, 0, 76}
	if compareVersionCore(got, fixBoundary) <= 0 {
		t.Fatalf(
			"Copilot CLI version %q must be newer than credentialless BYOK ACP fix boundary 1.0.76-0",
			acp.CopilotCLIVersion,
		)
	}
}

func parseVersionCore(t *testing.T, version string) [3]int {
	t.Helper()
	var parsed [3]int
	core, _, _ := strings.Cut(version, "-")
	if count, err := fmt.Sscanf(core, "%d.%d.%d", &parsed[0], &parsed[1], &parsed[2]); err != nil || count != len(parsed) {
		t.Fatalf("parse Copilot CLI version %q: parsed %d components: %v", version, count, err)
	}
	return parsed
}

func compareVersionCore(left, right [3]int) int {
	for index := range left {
		if left[index] < right[index] {
			return -1
		}
		if left[index] > right[index] {
			return 1
		}
	}
	return 0
}

func TestRuntimeImagesBlockRepositoryAgentConfiguration(t *testing.T) {
	t.Parallel()
	patch, err := os.ReadFile(filepath.Join("codex", "patch-agent-mode.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(patch)
	if got := hex.EncodeToString(sum[:]); got != acp.CodexACPOrkaPatchSHA256 {
		t.Fatalf("patch-agent-mode.mjs SHA-256 = %s, want %s", got, acp.CodexACPOrkaPatchSHA256)
	}
	for _, required := range []string{`trust_level: "trusted",`, "            projects: {},", "exactly once"} {
		if !strings.Contains(string(patch), required) {
			t.Errorf("Codex adapter patch is missing %q", required)
		}
	}
	codex, err := os.ReadFile(filepath.Join("codex", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	const patchStep = "node /tmp/patch-agent-mode.mjs /src/src/AgentMode.ts /src/src/CodexAcpClient.ts;"
	if !strings.Contains(string(codex), patchStep) {
		t.Error("Codex Dockerfile does not patch the adapter's session root trust")
	}
	copilot, err := os.ReadFile(filepath.Join("copilot", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"install -d -o 0 -g 0 -m 0755 /etc/github-copilot;",
		`printf '%s\n' '{"allowManagedHooksOnly":true}' > /etc/github-copilot/managed-settings.json;`,
		"chown 0:0 /etc/github-copilot/managed-settings.json;",
		"chmod 0644 /etc/github-copilot/managed-settings.json",
	} {
		if !strings.Contains(string(copilot), required) {
			t.Errorf("Copilot Dockerfile is missing managed hook policy step %q", required)
		}
	}
}

func TestDockerContextIncludesCopilotLicenseInputs(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	contents := string(data)
	for _, pattern := range []string{"!LICENSE", "!NOTICE.md"} {
		if !strings.Contains(contents, pattern) {
			t.Errorf(".dockerignore is missing %q", pattern)
		}
	}
}

func TestOpenCodeRootInstructionIsPinnedAndFailClosed(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("opencode", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != acp.OpenCodeRootInstructionSHA256 {
		t.Fatalf("AGENTS.md SHA-256 = %s, want %s", got, acp.OpenCodeRootInstructionSHA256)
	}
	content := string(data)
	for _, required := range []string{
		"workspace, provider proxy, MCP broker, and permission policy are authoritative",
		"Do not inspect or modify other session trees",
		"Never bypass an OpenCode allow/deny decision",
		"Do not change OpenCode configuration",
		"Never print, copy, persist, or expose credentials",
	} {
		if !strings.Contains(content, required) {
			t.Errorf("AGENTS.md is missing guardrail %q", required)
		}
	}
}

func TestOpenCodeImageNoticeIsPinnedAndIncludesOpenCodeLicense(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("opencode", "NOTICE.md"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != acp.OpenCodeImageNoticeSHA256 {
		t.Fatalf("NOTICE.md SHA-256 = %s, want %s", got, acp.OpenCodeImageNoticeSHA256)
	}
	root, err := os.ReadFile(filepath.Join("..", "..", "..", "NOTICE.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(root) != string(data) {
		t.Fatal("image NOTICE.md does not match the repository third-party notice")
	}
	content := string(data)
	for _, required := range []string{
		"## OpenCode",
		"OpenCode " + acp.OpenCodeVersion + " native binary",
		"Copyright (c) 2025 opencode",
	} {
		if !strings.Contains(content, required) {
			t.Errorf("NOTICE.md is missing %q", required)
		}
	}
}
