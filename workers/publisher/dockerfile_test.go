package publisher

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const debianBookwormSlimImage = `docker\.io/library/debian:bookworm-slim@sha256:[0-9a-f]{64}`

var (
	goBuilderImage = regexp.MustCompile(`(?m)^FROM --platform=\$BUILDPLATFORM ` +
		`docker\.io/library/golang:\d+\.\d+\.\d+-bookworm@sha256:[0-9a-f]{64} AS service-builder$`)
	gitBuilderImage = regexp.MustCompile(`(?m)^FROM --platform=\$TARGETPLATFORM ` +
		debianBookwormSlimImage + ` AS git-builder$`)
	fromInstruction = regexp.MustCompile(`(?im)^[\t ]*FROM[\t ]+[^\r\n]*`)
	runtimeImage    = regexp.MustCompile(`(?i:^FROM)[\t ]+` + debianBookwormSlimImage + `$`)
	continuation    = regexp.MustCompile(`[\t ]*\\[\t ]*\n(?:[\t ]*(?:#[^\n]*)?\n)*[\t ]*`)
)

func joinContinuations(contents string) string {
	return continuation.ReplaceAllString(contents, " ")
}

func hasPinnedRuntimeStage(contents string) bool {
	stages := fromInstruction.FindAllString(joinContinuations(contents), -1)
	return len(stages) > 0 && runtimeImage.MatchString(strings.TrimSpace(stages[len(stages)-1]))
}

func TestDockerfilePinsCleanRoomProfile(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	contents := strings.ReplaceAll(string(data), "\r\n", "\n")
	instructions := joinContinuations(contents)
	if !goBuilderImage.MatchString(instructions) {
		t.Errorf("Dockerfile has no digest-pinned golang:<version>-bookworm service-builder stage")
	}
	if !gitBuilderImage.MatchString(instructions) {
		t.Error("Dockerfile has no digest-pinned Debian bookworm-slim git-builder stage for $TARGETPLATFORM")
	}
	if !hasPinnedRuntimeStage(contents) {
		t.Error("Dockerfile final stage must use digest-pinned Debian bookworm-slim without a platform override")
	}
	required := []string{
		"GIT_VERSION=2.55.0",
		"457fdb04dc8728e007d4688695e6912e6f680727920f2a40bf11eacc17505357",
		"e9019fcafe0040228b8631c30f97ae1adb61bcdc",
		"ADD --checksum=sha256:",
		"NO_RUST=YesPlease",
		"USER 65532:65532",
		"ai.orka.network.identity=\"workspace-publisher\"",
		"ai.orka.provider-access=\"false\"",
		"ai.orka.mcp-access=\"false\"",
		"COPY --from=git-builder /src/COPYING /usr/share/licenses/git/COPYING",
		"ENTRYPOINT [\"/usr/local/bin/orka-workspace-publisher\"]",
	}
	for _, value := range required {
		if !strings.Contains(contents, value) {
			t.Errorf("Dockerfile is missing %q", value)
		}
	}
	forbidden := []string{
		"apt-get install -y git", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "CODEX_API_KEY",
		"MCP_SERVER", "npx ", "npm install", "curl ", "wget ",
	}
	for _, value := range forbidden {
		if strings.Contains(contents, value) {
			t.Errorf("Dockerfile contains forbidden mutable/provider surface %q", value)
		}
	}
	for _, line := range fromInstruction.FindAllString(instructions, -1) {
		if !strings.Contains(line, "@sha256:") {
			t.Errorf("un-pinned base image: %s", line)
		}
	}
}

func TestPinnedRuntimeStageRequiresFinalFrom(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	base := "docker.io/library/debian:bookworm-slim" + digest
	for _, finalFrom := range []string{
		"FROM docker.io/library/debian:trixie-slim" + digest,
		"  from --platform=$BUILDPLATFORM " + base,
		"FROM \\\n  --platform=$BUILDPLATFORM \\\n  " + base,
		"FROM \\\n  docker.io/library/debian:bookworm-slim",
	} {
		if hasPinnedRuntimeStage("FROM " + base + "\n" + finalFrom + "\n") {
			t.Errorf("accepted noncompliant final stage %q", finalFrom)
		}
	}
}

func TestPinnedRuntimeStageAcceptsContinuedFinalFrom(t *testing.T) {
	t.Parallel()
	base := "docker.io/library/debian:bookworm-slim@sha256:" + strings.Repeat("a", 64)
	for _, finalFrom := range []string{
		"FROM \\\n  " + base,
		"FROM \\\n  # pinned runtime\n  " + base,
	} {
		if !hasPinnedRuntimeStage("FROM scratch\n" + finalFrom + "\nUSER 65532:65532\n") {
			t.Errorf("rejected compliant continued final stage %q", finalFrom)
		}
	}
}

func TestContinuedBuilderStagesAreRecognized(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	contents := "FROM --platform=$BUILDPLATFORM \\\n  docker.io/library/golang:1.27.4-bookworm" + digest +
		" AS service-builder\n"
	if goBuilderImage.MatchString(contents) {
		t.Fatal("test fixture must be unrecognized before continuation joining")
	}
	if !goBuilderImage.MatchString(joinContinuations(contents)) {
		t.Error("continued golang service-builder stage not recognized")
	}
}
