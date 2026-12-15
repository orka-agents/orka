package publisher

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/dockerfilecheck"
)

const debianBookwormSlimImage = `docker\.io/library/debian:bookworm-slim@sha256:[0-9a-f]{64}`

var (
	goBuilderImage = regexp.MustCompile(`^FROM --platform=\$BUILDPLATFORM ` +
		`docker\.io/library/golang:\d+\.\d+\.\d+-bookworm@sha256:[0-9a-f]{64} AS service-builder$`)
	gitBuilderImage = regexp.MustCompile(`^FROM --platform=\$TARGETPLATFORM ` +
		debianBookwormSlimImage + ` AS git-builder$`)
	runtimeImage = regexp.MustCompile(`^FROM ` + debianBookwormSlimImage + `$`)
)

func fromStages(t *testing.T, contents string) []string {
	t.Helper()
	instructions, err := dockerfilecheck.Parse(strings.Split(contents, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	stages := make([]string, 0, len(instructions))
	for _, instruction := range instructions {
		if instruction.Name == "FROM" {
			stages = append(stages, "FROM "+strings.Join(strings.Fields(instruction.Args), " "))
		}
	}
	return stages
}

func hasPinnedRuntimeStage(stages []string) bool {
	return len(stages) > 0 && runtimeImage.MatchString(stages[len(stages)-1])
}

func TestDockerfilePinsCleanRoomProfile(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	contents := strings.ReplaceAll(string(data), "\r\n", "\n")
	stages := fromStages(t, contents)
	if !slices.ContainsFunc(stages, goBuilderImage.MatchString) {
		t.Errorf("Dockerfile has no digest-pinned golang:<version>-bookworm service-builder stage")
	}
	if !slices.ContainsFunc(stages, gitBuilderImage.MatchString) {
		t.Error("Dockerfile has no digest-pinned Debian bookworm-slim git-builder stage for $TARGETPLATFORM")
	}
	if !hasPinnedRuntimeStage(stages) {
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
	for _, line := range stages {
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
		if hasPinnedRuntimeStage(fromStages(t, "FROM "+base+"\n"+finalFrom+"\n")) {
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
		if !hasPinnedRuntimeStage(fromStages(t, "FROM scratch\n"+finalFrom+"\nUSER 65532:65532\n")) {
			t.Errorf("rejected compliant continued final stage %q", finalFrom)
		}
	}
}

func TestContinuedBuilderStagesAreRecognized(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	contents := "FROM --platform=$BUILDPLATFORM \\\n  docker.io/library/golang:1.27.4-bookworm" + digest +
		" AS service-builder\n"
	if !slices.ContainsFunc(fromStages(t, contents), goBuilderImage.MatchString) {
		t.Error("continued golang service-builder stage not recognized")
	}
}

func TestFromStagesIgnoreCommentsAndHeredocs(t *testing.T) {
	t.Parallel()
	base := "docker.io/library/debian:bookworm-slim@sha256:" + strings.Repeat("a", 64)
	contents := "FROM " + base + "\n# This comment does not continue \\\n" +
		"FROM debian:trixie-slim\n" +
		"COPY <<-'EOF' /script\nFROM " + base + "\n\tEOF\n"
	stages := fromStages(t, contents)
	if len(stages) != 2 || stages[1] != "FROM debian:trixie-slim" {
		t.Fatalf("got stages %q, want both real FROM instructions and no heredoc content", stages)
	}
	if hasPinnedRuntimeStage(stages) {
		t.Fatal("accepted an unpinned final stage hidden by a comment or heredoc")
	}
}
