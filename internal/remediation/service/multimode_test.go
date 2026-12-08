package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	pv "github.com/orka-agents/orka/internal/patchverification"
	"github.com/orka-agents/orka/internal/remediation"
	"github.com/orka-agents/orka/internal/remediation/contract"
)

func TestRemediationThreeModesValidateVerifyAndGenerate(t *testing.T) {
	t.Run("validate-only consumes zero patch generation calls", func(t *testing.T) {
		f := newServiceFixture(t)
		stop := f.start()
		defer stop()

		req := f.request(contract.Validate)
		_, err := f.service.Submit(t.Context(), "private", "subject", req)
		require.NoError(t, err)
		status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
		require.Equal(t, contract.PhaseSucceeded, status.Phase)
		require.Equal(t, contract.OutcomeReproduced, status.Outcome)
		require.False(t, status.PatchReady)

		loaded, err := f.service.load(t.Context(), req.RequestID)
		require.NoError(t, err)
		require.Nil(t, loaded.state.Agents[contract.StageGenerate])
	})

	t.Run("verify-patch verifies supplied diff with zero LLM patch generation", func(t *testing.T) {
		f := newServiceFixture(t)
		stop := f.start()
		defer stop()

		req := f.request(contract.Verify)
		req.Patch = "diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-hello old\n+hello new\n"
		_, err := f.service.Submit(t.Context(), "private", "subject", req)
		require.NoError(t, err)
		status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
		require.Equal(t, contract.PhaseSucceeded, status.Phase)
		require.Equal(t, contract.OutcomeVerified, status.Outcome)
		require.True(t, status.PatchReady)

		loaded, err := f.service.load(t.Context(), req.RequestID)
		require.NoError(t, err)
		require.Nil(t, loaded.state.Agents[contract.StageGenerate])

		downloaded, err := f.service.Patch(t.Context(), "private", req.RequestID)
		require.NoError(t, err)
		require.Equal(t, req.Patch, string(downloaded))
	})

	t.Run("verify-patch with supplied checks executes zero LLM calls total", func(t *testing.T) {
		f := newServiceFixture(t)
		stop := f.start()
		defer stop()

		proposal := remediation.CheckProposal{
			Scope:               []string{"parser diagnostic and control"},
			Gaps:                []string{},
			Requirements:        []pv.EnvironmentRequirement{{Kind: "process", Name: "go", Description: "Go compiler"}},
			BuildCommand:        []string{"/checks/build.sh"},
			BuildTimeoutSeconds: 120,
			Files: []remediation.ProposedFile{
				{Path: "build.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true},
				{Path: "run.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true},
			},
			Checks: []pv.Check{
				{
					ID: "repro", Kind: pv.Reproduction, Command: []string{"/checks/run.sh", "repro"},
					Healthy:        pv.Expectation{ExitCode: 0, Stdout: "PASS\n"},
					Failure:        pv.Expectation{ExitCode: 1, Stdout: "FAIL\n"},
					TimeoutSeconds: 10,
				},
				{
					ID: "normal", Kind: pv.Normal, Command: []string{"/checks/run.sh", "normal"},
					Healthy:        pv.Expectation{ExitCode: 0, Stdout: "PASS\n"},
					Failure:        pv.Expectation{ExitCode: 1, Stdout: "FAIL\n"},
					TimeoutSeconds: 10,
				},
			},
			Services: []pv.Service{},
		}
		files, err := remediation.FreezeProposalFiles(proposal)
		require.NoError(t, err)

		req := contract.Request{
			RequestID:  "verify-supplied-checks",
			Mode:       contract.Verify,
			Repository: "https://github.com/example/project",
			Ref:        "main",
			Report:     json.RawMessage(`{"title":"Parser diagnostic","problem":"Wrong endpoint key in error."}`),
			Patch:      "diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-hello old\n+hello new\n",
			Checks: &contract.Checks{
				Scope:               proposal.Scope,
				Gaps:                proposal.Gaps,
				Requirements:        proposal.Requirements,
				BuildCommand:        proposal.BuildCommand,
				BuildTimeoutSeconds: proposal.BuildTimeoutSeconds,
				Files:               files,
				Checks:              proposal.Checks,
			},
		}
		_, err = f.service.Submit(t.Context(), "private", "subject", req)
		require.NoError(t, err)
		status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
		require.Equal(t, contract.PhaseSucceeded, status.Phase)
		require.Equal(t, contract.OutcomeVerified, status.Outcome)

		loaded, err := f.service.load(t.Context(), req.RequestID)
		require.NoError(t, err)
		require.Empty(t, loaded.state.Agents)
	})
}
