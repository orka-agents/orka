//go:build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
)

const (
	e2eBuildImageGroupEnvVar = "E2E_BUILD_IMAGE_GROUP"
	e2eBuiltImagesFileEnvVar = "E2E_BUILT_IMAGES_FILE"
)

func e2eImageGroups() map[string][]string {
	return map[string][]string{
		"controller": {managerImage},
		"workers":    {aiWorkerImage, generalWorkerImage, harnessV2FixtureImage},
		"publisher": {
			workspacePublisherImage, fakeForgeImage, mockLLMCaptureImage, aimockAuthorityImage, fakeEntraImage,
		},
		"acp-a": {acpCodexRuntimeImage, acpClaudeRuntimeImage},
		"acp-b": {acpCopilotRuntimeImage, acpOpencodeRuntimeImage},
	}
}

func e2eImageGroupBuilds(group string, builds []e2eImageBuild) ([]e2eImageBuild, error) {
	images, ok := e2eImageGroups()[group]
	if !ok {
		names := make([]string, 0, len(e2eImageGroups()))
		for name := range e2eImageGroups() {
			names = append(names, name)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unknown image group %q, want one of %s", group, strings.Join(names, ", "))
	}
	var selected []e2eImageBuild
	for _, build := range builds {
		if slices.Contains(images, build.image) {
			selected = append(selected, build)
		}
	}
	if len(selected) != len(images) {
		return nil, fmt.Errorf("image group %q lists %d images but %d are built", group, len(images), len(selected))
	}
	return selected, nil
}

func TestE2EBuildImageGroup(t *testing.T) {
	group := strings.TrimSpace(os.Getenv(e2eBuildImageGroupEnvVar))
	if group == "" {
		t.Skipf("%s is not set", e2eBuildImageGroupEnvVar)
	}
	listPath := strings.TrimSpace(os.Getenv(e2eBuiltImagesFileEnvVar))
	if listPath == "" {
		t.Fatalf("%s must name the file that receives the built image list", e2eBuiltImagesFileEnvVar)
	}
	builds, err := e2eImageGroupBuilds(group, e2eImageBuilds())
	if err != nil {
		t.Fatal(err)
	}
	if err := runE2EImageBuilds(builds, t.Logf); err != nil {
		t.Fatal(err)
	}
	var list strings.Builder
	for _, build := range builds {
		list.WriteString(build.image)
		list.WriteByte('\n')
	}
	if err := os.WriteFile(listPath, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestE2EImageGroupsCoverEveryBuiltImageOnce(t *testing.T) {
	t.Setenv(gatewayE2EEnvVar, "")
	seen := map[string]string{}
	for group, images := range e2eImageGroups() {
		for _, image := range images {
			if previous, dup := seen[image]; dup {
				t.Fatalf("image %s is in both %s and %s", image, previous, group)
			}
			seen[image] = group
		}
	}
	for _, build := range e2eImageBuilds() {
		if _, ok := seen[build.image]; !ok {
			t.Fatalf("image %s is built by the suite but belongs to no image group", build.image)
		}
		delete(seen, build.image)
	}
	for image, group := range seen {
		t.Fatalf("image group %s lists %s, which the suite does not build", group, image)
	}
}

func TestE2EImageGroupBuildsRejectsUnknownGroup(t *testing.T) {
	t.Setenv(gatewayE2EEnvVar, "")
	if _, err := e2eImageGroupBuilds("missing", e2eImageBuilds()); err == nil {
		t.Fatal("an unknown image group must be rejected")
	}
}
