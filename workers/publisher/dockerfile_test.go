package publisher

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// goBuilderImage checks the form of the Go builder: a digest-pinned bookworm
// golang image. test/gopins checks that its version matches the other Go pins.
var goBuilderImage = regexp.MustCompile(`(?m)^FROM --platform=\$BUILDPLATFORM ` +
	`docker\.io/library/golang:\d+\.\d+\.\d+-bookworm@sha256:[0-9a-f]{64} AS service-builder$`)

func TestDockerfilePinsCleanRoomProfile(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(data)
	if !goBuilderImage.MatchString(contents) {
		t.Errorf("Dockerfile has no digest-pinned golang:<version>-bookworm service-builder stage")
	}
	required := []string{
		"docker.io/library/debian:bookworm-slim@sha256:7b140f374b289a7c2befc338f42ebe6441b7ea838a042bbd5acbfca6ec875818",
		"GIT_VERSION=2.55.0",
		"FROM --platform=$TARGETPLATFORM docker.io/library/debian:bookworm-slim@sha256:" +
			"7b140f374b289a7c2befc338f42ebe6441b7ea838a042bbd5acbfca6ec875818 AS git-builder",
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
		"FROM --platform=$BUILDPLATFORM docker.io/library/debian:bookworm-slim@sha256:" +
			"7b140f374b289a7c2befc338f42ebe6441b7ea838a042bbd5acbfca6ec875818 AS git-builder",
	}
	for _, value := range forbidden {
		if strings.Contains(contents, value) {
			t.Errorf("Dockerfile contains forbidden mutable/provider surface %q", value)
		}
	}
	for line := range strings.SplitSeq(contents, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "FROM ") && !strings.Contains(trimmed, "@sha256:") {
			t.Errorf("un-pinned base image: %s", line)
		}
	}
}
