//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidationWorkerMustRecheckItsOwnCgroup(t *testing.T) {
	processChecks, cgroupChecks := 0, 0
	missing := errors.New("finite pids.max missing")
	process := func() error { processChecks++; return nil }
	cgroups := func() error {
		cgroupChecks++
		if cgroupChecks == 2 {
			return missing
		}
		return nil
	}
	require.NoError(t, verifySupervisorPolicies(process, cgroups))
	require.ErrorIs(t, verifySupervisorPolicies(process, cgroups), missing)
	require.Equal(t, 2, processChecks)
	require.Equal(t, 2, cgroupChecks, "a prior preparation or worker qualification cannot replace this worker's check")
}

func TestReclaimOwnedTreePreservesHardLinkedSharedBuildArtifactModes(t *testing.T) {
	prevReclaimChown, prevSealChown := reclaimTreeChown, sealSharedChown
	reclaimTreeChown = func(string, int, int) error { return nil }
	sealSharedChown = func(string, int, int) error { return nil }
	t.Cleanup(func() {
		reclaimTreeChown = prevReclaimChown
		sealSharedChown = prevSealChown
	})

	root := t.TempDir()
	roleDir := filepath.Join(root, "work", "1001")
	roleNested := filepath.Join(roleDir, "nested")
	sharedDir := filepath.Join(root, "work", "shared")
	require.NoError(t, os.MkdirAll(roleNested, 0700))
	require.NoError(t, os.MkdirAll(sharedDir, 0700))
	t.Cleanup(func() {
		_ = os.Chmod(sharedDir, 0700)
		_ = os.Chmod(roleNested, 0700)
	})

	roleTool := filepath.Join(roleNested, "pkg.test")
	roleData := filepath.Join(roleNested, "fixture.json")
	require.NoError(t, os.WriteFile(roleTool, []byte("#!/bin/sh\nexit 0\n"), 0755))
	require.NoError(t, os.WriteFile(roleData, []byte("{}\n"), 0644))

	sharedTool := filepath.Join(sharedDir, "pkg.test")
	sharedData := filepath.Join(sharedDir, "fixture.json")
	require.NoError(t, os.Link(roleTool, sharedTool))
	require.NoError(t, os.Link(roleData, sharedData))
	require.NoError(t, os.Chmod(roleNested, 0000))

	require.NoError(t, sealSharedBuildDirectory(sharedDir))
	require.NoError(t, reclaimOwnedTree(roleDir))
	require.NoError(t, os.RemoveAll(roleDir))

	_, err := os.Lstat(roleDir)
	require.True(t, os.IsNotExist(err))

	toolInfo, err := os.Stat(sharedTool)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0555), toolInfo.Mode().Perm())

	dataInfo, err := os.Stat(sharedData)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0444), dataInfo.Mode().Perm())
}
