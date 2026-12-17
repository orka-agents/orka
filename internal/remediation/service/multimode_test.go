package service

import (
	"encoding/json"
	"fmt"
	"strings"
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
		require.True(t, loaded.state.Inventory.empty())
	})

	t.Run("verify-patch with supplied checks settles NotReproduced when original is healthy", func(t *testing.T) {
		f := newServiceFixture(t)
		f.backend.original = "not-reproduced"
		stop := f.start()
		defer stop()

		proposal := remediation.CheckProposal{
			Scope:        []string{"healthy baseline control"},
			Requirements: []pv.EnvironmentRequirement{{Kind: "process", Name: "go", Description: "Go compiler"}},
			Files: []remediation.ProposedFile{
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
		}
		files, err := remediation.FreezeProposalFiles(proposal)
		require.NoError(t, err)

		req := contract.Request{
			RequestID:  "verify-supplied-checks-not-reproduced",
			Mode:       contract.Verify,
			Repository: "https://github.com/example/project",
			Ref:        "main",
			Report:     json.RawMessage(`{"title":"Parser diagnostic","problem":"Wrong endpoint key in error."}`),
			Patch:      "diff --git a/README b/README\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-hello old\n+hello new\n",
			Checks: &contract.Checks{
				Scope: proposal.Scope, Requirements: proposal.Requirements,
				Files: files, Checks: proposal.Checks,
			},
		}
		_, err = f.service.Submit(t.Context(), "private", "subject", req)
		require.NoError(t, err)
		status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
		require.Equal(t, contract.PhaseSucceeded, status.Phase)
		require.Equal(t, contract.OutcomeNotReproduced, status.Outcome)
		require.Equal(t, "original-not-reproduced", status.Reason)
	})

	t.Run("revisedChecks cannot weaken or replace frozen baseline check definitions", func(t *testing.T) {
		f := newServiceFixture(t)
		weakened := proposedChecks(t)
		weakened.Checks[0].Healthy.Stdout = "WEAKENED\n"
		approved := false
		f.responses["verify-0"] = marshalTest(t, remediation.CandidateReview{
			Approved: &approved, Summary: "attempt to mutate baseline check", RevisedChecks: &weakened,
		})
		stop := f.start()
		defer stop()

		req := f.request(contract.Generate)
		_, err := f.service.Submit(t.Context(), "private", "subject", req)
		require.NoError(t, err)
		status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
		require.Equal(t, contract.PhaseFailed, status.Phase)
		require.Equal(t, "validation-invalid", status.Reason)
	})

	t.Run("revisedChecks cannot mutate BuildCommand or BuildTimeoutSeconds", func(t *testing.T) {
		for name, mutate := range map[string]func(base *remediation.CheckProposal, revised *remediation.CheckProposal){
			"replace-build-command": func(base *remediation.CheckProposal, revised *remediation.CheckProposal) {
				base.Files = append(base.Files, remediation.ProposedFile{
					Path: "build.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true,
				})
				base.BuildCommand = []string{"/checks/build.sh"}
				base.BuildTimeoutSeconds = 120
				*revised = *base
				revised.Files = append(append([]remediation.ProposedFile(nil), base.Files...), remediation.ProposedFile{
					Path: "stub-build.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true,
				})
				revised.BuildCommand = []string{"/checks/stub-build.sh"}
			},
			"inject-build-command": func(_ *remediation.CheckProposal, revised *remediation.CheckProposal) {
				revised.Files = append(append([]remediation.ProposedFile(nil), revised.Files...), remediation.ProposedFile{
					Path: "stub-build.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true,
				})
				revised.BuildCommand = []string{"/checks/stub-build.sh"}
				revised.BuildTimeoutSeconds = 60
			},
			"mutate-build-timeout": func(base *remediation.CheckProposal, revised *remediation.CheckProposal) {
				base.Files = append(base.Files, remediation.ProposedFile{
					Path: "build.sh", Content: "#!/bin/sh\nexit 0\n", Executable: true,
				})
				base.BuildCommand = []string{"/checks/build.sh"}
				base.BuildTimeoutSeconds = 120
				*revised = *base
				revised.BuildTimeoutSeconds = 60
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newServiceFixture(t)
				base := proposedChecks(t)
				revised := proposedChecks(t)
				mutate(&base, &revised)
				extra := revised.Checks[1]
				httpCfg := *extra.HTTP
				httpCfg.Path = "/additional-normal-case"
				extra.ID = "normal-extra"
				extra.HTTP = &httpCfg
				revised.Checks = append(append([]pv.Check(nil), revised.Checks...), extra)
				f.responses["checks"] = marshalTest(t, base)
				approved := false
				f.responses["verify-0"] = marshalTest(t, remediation.CandidateReview{
					Approved: &approved, Summary: "attempt to mutate frozen build step", RevisedChecks: &revised,
				})
				stop := f.start()
				defer stop()

				req := f.request(contract.Generate)
				_, err := f.service.Submit(t.Context(), "private", "subject", req)
				require.NoError(t, err)
				status := f.awaitStatus(req.RequestID, func(st *contract.Status) bool { return contract.TerminalPhase(st.Phase) })
				require.Equal(t, contract.PhaseFailed, status.Phase)
				require.Equal(t, "validation-invalid", status.Reason)
			})
		}
	})

	t.Run("declaredChangesFromPatch chunks patches with over 128 files", func(t *testing.T) {
		var sb strings.Builder
		for i := range 200 {
			fmt.Fprintf(&sb, "diff --git a/templates/t%03d.yaml b/templates/t%03d.yaml\n--- a/templates/t%03d.yaml\n+++ b/templates/t%03d.yaml\n@@ -1 +1 @@\n-old\n+new\n", i, i, i, i)
		}
		changes := declaredChangesFromPatch(sb.String())
		require.Len(t, changes, 2)
		require.Len(t, changes[0].Paths, 128)
		require.Len(t, changes[1].Paths, 72)
	})
}
