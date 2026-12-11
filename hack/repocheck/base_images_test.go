/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var digestPinnedImagePattern = regexp.MustCompile(`@sha256:[0-9a-f]{64}(\s|$)`)

func TestShippedWorkerImagesPinTheirBaseImagesByDigest(t *testing.T) {
	root := repoRoot(t)
	for _, dockerfile := range []string{
		"workers/ai/Dockerfile",
		"workers/general/Dockerfile",
		"cmd/orka-workspace-agent/Dockerfile",
	} {
		data, err := os.ReadFile(filepath.Join(root, dockerfile))
		if err != nil {
			t.Fatal(err)
		}
		stages := map[string]bool{}
		froms := 0
		for number, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
				continue
			}
			froms++
			image := fields[1]
			for _, field := range fields[1:] {
				if !strings.HasPrefix(field, "--") {
					image = field
					break
				}
			}
			if !stages[strings.ToLower(image)] && !digestPinnedImagePattern.MatchString(image+" ") {
				t.Errorf("%s:%d: base image %q is not pinned by digest", dockerfile, number+1, image)
			}
			if len(fields) >= 4 && strings.EqualFold(fields[len(fields)-2], "AS") {
				stages[strings.ToLower(fields[len(fields)-1])] = true
			}
		}
		if froms == 0 {
			t.Errorf("%s has no FROM instruction", dockerfile)
		}
	}
}
