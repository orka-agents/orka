package wire_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func securityClient(t *testing.T, provider *recordingProvider) (*chunkCounter, *wire.Client) {
	t.Helper()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	return counter, wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)
}

func TestSecurityScanListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	reviewed := at.Add(time.Minute)
	slices := make([]storagev1.ReviewSlice, 20_000)
	for index := range slices {
		slices[index] = storagev1.ReviewSlice{SchemaVersion: 1, ID: "slice-" + strconv.Itoa(index), Namespace: "n",
			RepositoryScan: "scan", Source: "deterministic", Title: "title", Summary: pad, Kind: "api",
			OwnedFiles:        []storagev1.ReviewSliceFile{{Path: "api/handler.go", Reason: "entrypoint"}},
			ChangedLineRanges: []storagev1.ChangedLineRange{{Path: "api/handler.go", StartLine: 3, EndLine: 9}},
			Tags:              []string{"auth"}, Confidence: "high", Status: "pending", LastReviewedAt: &reviewed,
			CreatedAt: at, UpdatedAt: at}
	}
	provider.set("ListReviewSlices", []any{slices, "20000"}, nil)
	filter := storagev1.ReviewSliceFilter{Namespace: "n", RepositoryScan: "scan", Limit: 20_000, Cursor: "0"}
	got, next, err := client.ListReviewSlices(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, slices, got, "the slices cross whole and in order")
	require.Equal(t, "20000", next, "the next cursor crosses with the list")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"a list over the message limit crosses in several messages")
	require.LessOrEqual(t, counter.largest.Load(), int64(wire.MaxListPartBytes))
	calls := provider.callsTo("ListReviewSlices")
	require.Len(t, calls, 1)
	require.Equal(t, filter, calls[0].args[0])

	provider.set("ListReviewSlices", []any{[]storagev1.ReviewSlice(nil), ""}, nil)
	got, next, err = client.ListReviewSlices(t.Context(), filter)
	require.NoError(t, err)
	require.Empty(t, got, "an empty last page crosses as one message")
	require.Empty(t, next)
}

func TestSecurityScanRunListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	done := at.Add(time.Hour)
	runs := make([]storagev1.ScanRun, 20_000)
	for index := range runs {
		runs[index] = storagev1.ScanRun{ID: "run-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			Mode: "full", Phase: "running", StartedAt: at, CompletedAt: &done, Summary: pad,
			CancellationVersion: 2, CancellationPending: true}
	}
	for _, method := range []string{"ListActiveScanRuns", "ListScanRunsPendingCancellation"} {
		provider.set(method, []any{runs}, nil)
	}
	got, err := client.ListActiveScanRuns(t.Context(), "n", "scan")
	require.NoError(t, err)
	require.Equal(t, runs, got)
	got, err = client.ListScanRunsPendingCancellation(t.Context(), "n", "scan")
	require.NoError(t, err)
	require.Equal(t, runs, got, "the hidden cancellation fields cross with the run")
	require.Greater(t, counter.messages.Load(), int64(2*wire.MaxMessageBytes/wire.MaxListPartBytes))

	provider.set("ListScanRuns", []any{runs[:3], "3"}, nil)
	page, next, err := client.ListScanRuns(t.Context(), "n", "scan", 3, "")
	require.NoError(t, err)
	require.Equal(t, runs[:3], page)
	require.Equal(t, "3", next)
}

func TestSecurityScanWritesWriteTheRecordBack(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	started := time.Date(2026, 12, 8, 1, 2, 3, 4, time.UTC)
	provider.setWritten("CreateScanRun", []any{storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan",
		Phase: "pending", StartedAt: started}})
	provider.setWritten("UpsertReviewSlice", []any{storagev1.ReviewSlice{SchemaVersion: 1, ID: "slice", Namespace: "n",
		RepositoryScan: "scan", Kind: "unknown", Confidence: "medium", Status: "pending", CreatedAt: started, UpdatedAt: started}})

	run := &storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan", Phase: "pending"}
	require.NoError(t, client.CreateScanRun(t.Context(), run))
	require.True(t, started.Equal(run.StartedAt), "the start time the provider chose reaches the caller's run")

	slice := &storagev1.ReviewSlice{ID: "slice", Namespace: "n", RepositoryScan: "scan"}
	require.NoError(t, client.UpsertReviewSlice(t.Context(), slice))
	require.Equal(t, 1, slice.SchemaVersion)
	require.Equal(t, "unknown", slice.Kind)
	require.Equal(t, "medium", slice.Confidence)
	require.Equal(t, "pending", slice.Status)
	require.True(t, started.Equal(slice.UpdatedAt))
}

func TestSecurityFindingListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	number := 42
	findings := make([]storagev1.Finding, 20_000)
	for index := range findings {
		findings[index] = storagev1.Finding{ID: "finding-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			Fingerprint: "fp", TargetKey: "target", Title: "t", Summary: pad, DecisionAt: at,
			Evidence: []storagev1.FindingEvidenceRef{{Kind: "task", Path: "a.go", StartLine: 1, EndLine: 2}},
			PRNumber: &number, CreatedAt: at, UpdatedAt: at}
	}
	provider.set("ListFindings", []any{findings, "20000"}, nil)
	filter := storagev1.FindingFilter{Namespace: "n", RepositoryScan: "scan", Limit: 20_000, Cursor: "0", IncludeDuplicates: true}
	got, next, err := client.ListFindings(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, findings, got, "the findings cross whole with their hidden fields")
	require.Equal(t, "20000", next)
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes))
	calls := provider.callsTo("ListFindings")
	require.Len(t, calls, 1)
	require.Equal(t, filter, calls[0].args[0])

	dropped := make([]storagev1.DroppedFinding, 20_000)
	for index := range dropped {
		dropped[index] = storagev1.DroppedFinding{ID: "drop-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			ScanRunID: "run", TaskName: "review", Reason: "missing evidence", SampleJSON: pad, CreatedAt: at}
	}
	provider.set("ListDroppedFindings", []any{dropped, ""}, nil)
	gotDropped, next, err := client.ListDroppedFindings(t.Context(), storagev1.DroppedFindingFilter{Namespace: "n"})
	require.NoError(t, err)
	require.Equal(t, dropped, gotDropped)
	require.Empty(t, next)

	proposals := make([]storagev1.PatchProposal, 20_000)
	for index := range proposals {
		proposals[index] = storagev1.PatchProposal{ID: "patch-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			FindingID: "finding", TaskName: "patch", Branch: pad, Status: "pr_opened", PRNumber: &number,
			PublicationEvidence: &storagev1.PatchPublicationEvidence{PublicationID: "pub", PRIntent: storagev1.PullRequestIntent{
				BaseRef: "main", PublicationGeneration: 3}, PRReceipt: storagev1.PatchPullRequestEvidence{Number: 42, State: "open"}},
			CreatedAt: at, UpdatedAt: at}
	}
	provider.set("ListPatchProposals", []any{proposals}, nil)
	gotProposals, err := client.ListPatchProposals(t.Context(), "n", "finding")
	require.NoError(t, err)
	require.Equal(t, proposals, gotProposals)
}

func TestSecurityFindingWritesWriteTheRecordBack(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	at := time.Date(2026, 12, 8, 1, 2, 3, 4, time.UTC)
	number := 7
	provider.setWritten("UpsertFinding", []any{storagev1.Finding{ID: "finding", Namespace: "n", RepositoryScan: "scan",
		Fingerprint: "fp", TargetKey: "derived", State: "open", DecisionAt: at, CreatedAt: at, UpdatedAt: at}})
	provider.setWritten("CreateDroppedFinding", []any{storagev1.DroppedFinding{ID: "drop_derived", Namespace: "n",
		RepositoryScan: "scan", ScanRunID: "run", TaskName: "review", Reason: "r", CreatedAt: at}})
	provider.setWritten("BindPatchProposalPublicationEvidence", []any{storagev1.PatchProposal{ID: "patch", Namespace: "n",
		RepositoryScan: "scan", FindingID: "finding", Status: "pr_opened", PRNumber: &number, UpdatedAt: at}})

	finding := &storagev1.Finding{ID: "finding", Namespace: "n", RepositoryScan: "scan", Fingerprint: "fp"}
	require.NoError(t, client.UpsertFinding(t.Context(), finding))
	require.Equal(t, "derived", finding.TargetKey, "the hidden fields the provider sets reach the caller")
	require.True(t, at.Equal(finding.DecisionAt))
	require.Equal(t, "open", finding.State)

	dropped := &storagev1.DroppedFinding{Namespace: "n", RepositoryScan: "scan", ScanRunID: "run", TaskName: "review", Reason: "r"}
	require.NoError(t, client.CreateDroppedFinding(t.Context(), dropped))
	require.Equal(t, "drop_derived", dropped.ID)

	proposal := &storagev1.PatchProposal{ID: "patch", Namespace: "n", RepositoryScan: "scan", FindingID: "finding"}
	require.NoError(t, client.BindPatchProposalPublicationEvidence(t.Context(), proposal))
	require.Equal(t, "pr_opened", proposal.Status)
	require.NotNil(t, proposal.PRNumber)
	require.Equal(t, 7, *proposal.PRNumber)

	provider.setWritten("UpsertObservedFinding", []any{storagev1.Finding{ID: "observed", Namespace: "n", RepositoryScan: "scan",
		Fingerprint: "observed", CreatedAt: at, UpdatedAt: at}})
	provider.setWritten("CreatePatchProposal", []any{storagev1.PatchProposal{ID: "created", Namespace: "n",
		RepositoryScan: "scan", FindingID: "finding", Status: "pending", CreatedAt: at, UpdatedAt: at}})
	provider.setWritten("UpdatePatchProposal", []any{storagev1.PatchProposal{ID: "created", Namespace: "n",
		RepositoryScan: "scan", FindingID: "finding", Status: "failed", CreatedAt: at, UpdatedAt: at.Add(time.Minute)}})

	observed := &storagev1.Finding{Namespace: "n", RepositoryScan: "scan", Fingerprint: "observed"}
	require.NoError(t, client.UpsertObservedFinding(t.Context(), observed))
	require.Equal(t, "observed", observed.ID)
	require.True(t, at.Equal(observed.CreatedAt))

	created := &storagev1.PatchProposal{ID: "created", Namespace: "n", RepositoryScan: "scan", FindingID: "finding"}
	require.NoError(t, client.CreatePatchProposal(t.Context(), created))
	require.True(t, at.Equal(created.CreatedAt))
	require.NoError(t, client.UpdatePatchProposal(t.Context(), created))
	require.Equal(t, "failed", created.Status)
	require.True(t, at.Add(time.Minute).Equal(created.UpdatedAt))
}

func TestSecurityFindingListsCarryACursorOnAnEmptyPage(t *testing.T) {
	provider := newRecordingProvider()
	_, client := securityClient(t, provider)

	provider.set("ListFindings", []any{[]storagev1.Finding(nil), "50"}, nil)
	filter := storagev1.FindingFilter{Namespace: "n"}
	got, next, err := client.ListFindings(t.Context(), filter)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Equal(t, "50", next, "a cursor crosses even when the page holds no findings")
	require.Equal(t, filter, provider.callsTo("ListFindings")[0].args[0], "a zero limit crosses as zero")

	provider.set("ListDroppedFindings", []any{[]storagev1.DroppedFinding(nil), "50"}, nil)
	dropped, next, err := client.ListDroppedFindings(t.Context(), storagev1.DroppedFindingFilter{Namespace: "n"})
	require.NoError(t, err)
	require.Empty(t, dropped)
	require.Equal(t, "50", next)
}

func ingestionSteps(at time.Time, pad string, findings int) []storagev1.ScanIngestionStep {
	number := 42
	list := make([]storagev1.Finding, findings)
	for index := range list {
		list[index] = storagev1.Finding{ID: "finding-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			Fingerprint: "fp", TargetKey: "target", Title: "t", Summary: pad, DecisionAt: at,
			Evidence: []storagev1.FindingEvidenceRef{{Kind: "task", Path: "a.go", StartLine: 1, EndLine: 2}},
			PRNumber: &number, CreatedAt: at, UpdatedAt: at}
	}
	reviewed := at.Add(time.Minute)
	return []storagev1.ScanIngestionStep{
		{GetScanRun: &storagev1.ScanRunKey{Namespace: "n", ID: "run"},
			Expect: &storagev1.ScanIngestionReadResult{ScanRun: &storagev1.ScanRun{ID: "run", Namespace: "n",
				RepositoryScan: "scan", Phase: "running", StartedAt: at, CancellationVersion: 2, CancellationPending: true}}},
		{ListFindings: &storagev1.FindingFilter{Namespace: "n", RepositoryScan: "scan", Limit: findings},
			Expect: &storagev1.ScanIngestionReadResult{Findings: list, NextCursor: "next"}},
		{GetReviewSlice: &storagev1.ReviewSliceKey{Namespace: "n", RepositoryScan: "scan", ID: "slice"},
			Expect: &storagev1.ScanIngestionReadResult{NotFound: true}},
		{UpsertReviewSlice: &storagev1.ReviewSlice{ID: "slice", Namespace: "n", RepositoryScan: "scan", LastReviewedAt: &reviewed}},
		{UpdateReviewSliceStatus: &storagev1.ReviewSliceStatusUpdate{Namespace: "n", RepositoryScan: "scan", ID: "slice",
			LastScanRunID: "run", Status: "reviewed"}},
		{SaveThreatModel: &storagev1.ThreatModel{Namespace: "n", RepositoryScan: "scan", Content: "# Model", CreatedAt: at}},
		{UpsertFinding: &storagev1.Finding{ID: "finding", Namespace: "n", RepositoryScan: "scan", TargetKey: "target", DecisionAt: at}},
		{UpsertObservedFinding: &storagev1.Finding{ID: "observed", Namespace: "n", RepositoryScan: "scan"}},
		{MarkFindingDuplicate: &storagev1.FindingDuplicate{Namespace: "n", ID: "observed", CanonicalID: "finding"}},
		{CreateDroppedFinding: &storagev1.DroppedFinding{ID: "drop", Namespace: "n", RepositoryScan: "scan", ScanRunID: "run",
			TaskName: "review", Reason: "r"}},
	}
}

func TestSecurityIngestionPreviewStreamsPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	number := 42
	results := make([]storagev1.ScanIngestionReadResult, 303)
	for index := 1; index <= 300; index++ {
		findings := make([]storagev1.Finding, 60)
		for item := range findings {
			findings[item] = storagev1.Finding{ID: "finding-" + strconv.Itoa(index) + "-" + strconv.Itoa(item),
				Namespace: "n", RepositoryScan: "scan", Fingerprint: "fp", TargetKey: "target", Title: "t", Summary: pad,
				DecisionAt: at, Evidence: []storagev1.FindingEvidenceRef{{Kind: "task", Path: "a.go", StartLine: 1, EndLine: 2}},
				PRNumber: &number, CreatedAt: at, UpdatedAt: at}
		}
		results[index] = storagev1.ScanIngestionReadResult{Findings: findings, NextCursor: "60"}
	}
	results[301] = storagev1.ScanIngestionReadResult{NotFound: true}
	provider.set("PreviewScanTaskIngestion", []any{results}, nil)

	steps := append([]storagev1.ScanIngestionStep{
		{ListFindings: &storagev1.FindingFilter{Namespace: "n", RepositoryScan: "scan", Limit: 60}},
	}, ingestionSteps(at, "", 2)[3:]...)
	preview := storagev1.ScanIngestionPreview{Namespace: "n", RepositoryScan: "scan", At: at, Steps: steps}
	got, err := client.PreviewScanTaskIngestion(t.Context(), preview)
	require.NoError(t, err)
	require.Equal(t, results, got, "one result per step crosses whole and in order, the empty results of write steps included")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"results over the message limit cross in several messages")
	calls := provider.callsTo("PreviewScanTaskIngestion")
	require.Len(t, calls, 1)
	require.Equal(t, preview, calls[0].args[0], "the steps cross with their hidden fields")

	provider.set("PreviewScanTaskIngestion", []any{[]storagev1.ScanIngestionReadResult(nil)}, nil)
	got, err = client.PreviewScanTaskIngestion(t.Context(), preview)
	require.NoError(t, err)
	require.Empty(t, got, "a preview with no reads crosses as one empty message")
}

func TestSecurityIngestionCommitCrossesWithItsSteps(t *testing.T) {
	provider := newRecordingProvider()
	_, client := securityClient(t, provider)

	at := time.Unix(1_700_000_000, 7).UTC()
	expected := storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan", Phase: "running", StartedAt: at,
		CancellationVersion: 2, CancellationPending: true}
	run := expected
	run.ReviewedSliceCount = 1
	commit := storagev1.ScanTaskIngestionCommit{
		Ingestion: storagev1.ScanTaskIngestion{ScanTaskIdentity: storagev1.ScanTaskIdentity{Namespace: "n", RepositoryScan: "scan",
			ScanRunID: "run", TaskName: "review", TaskUID: "uid", Stage: "review", SliceID: "slice"},
			FindingIDs: []string{"finding"}, DroppedFindingsJSON: "{}", IngestedAt: at},
		ExpectedRun: expected, Run: run, At: at, Steps: ingestionSteps(at, "", 2),
	}
	provider.set("CommitScanTaskIngestion", []any{true}, nil)
	applied, err := client.CommitScanTaskIngestion(t.Context(), commit)
	require.NoError(t, err)
	require.True(t, applied)
	calls := provider.callsTo("CommitScanTaskIngestion")
	require.Len(t, calls, 1)
	require.Equal(t, commit, calls[0].args[0], "the receipt, both runs and every step cross with their hidden fields")

	provider.set("CommitScanTaskIngestion", []any{false}, nil)
	applied, err = client.CommitScanTaskIngestion(t.Context(), commit)
	require.NoError(t, err)
	require.False(t, applied, "a replayed ingestion reports that it applied nothing")
}

func TestSecurityIngestionCommitOverTheMessageLimitIsRefusedBeforeSending(t *testing.T) {
	provider := newRecordingProvider()
	_, client := securityClient(t, provider)

	at := time.Unix(1_700_000_000, 7).UTC()
	commit := storagev1.ScanTaskIngestionCommit{
		Ingestion: storagev1.ScanTaskIngestion{ScanTaskIdentity: storagev1.ScanTaskIdentity{Namespace: "n", RepositoryScan: "scan",
			ScanRunID: "run", TaskName: "review", TaskUID: "uid"}},
		ExpectedRun: storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan"}, At: at,
		Steps: ingestionSteps(at, strings.Repeat("x", 960), 20_000),
	}
	_, err := client.CommitScanTaskIngestion(t.Context(), commit)
	require.ErrorIs(t, err, storagev1.ErrTooLarge)
	require.Empty(t, provider.callsTo("CommitScanTaskIngestion"), "a refused request never reaches the provider")
}
