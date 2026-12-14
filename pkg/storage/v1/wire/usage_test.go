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
)

func TestUsageReportsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	tokens := int64(3)
	retained := at.Add(-time.Hour)
	merged := at.Add(time.Minute)
	report := storagev1.UsageData{
		RetainedSince:          &retained,
		HiddenTasks:            map[string]bool{"hidden": true},
		HiddenSessionBaselines: map[string]bool{"n/s": true},
	}
	for index := range 10_000 {
		id := strconv.Itoa(index)
		report.Works = append(report.Works, storagev1.UsageWorkRequest{ID: "work-" + id, Namespace: "n", Repository: pad, StartedAt: at})
		report.Tasks = append(report.Tasks, storagev1.UsageTask{Namespace: "n", TaskUID: "task-" + id, TaskName: pad,
			StartedAt: at, PhaseObservedAt: at, PhaseAttempt: 2,
			PhaseHistory: []storagev1.UsageTaskPhase{{Phase: "Running", ObservedAt: at, RecordedAt: at, Attempt: 2}}})
		report.Observations = append(report.Observations, storagev1.UsageObservation{ID: "observation-" + id, Namespace: "n",
			CounterID: pad, Scope: storagev1.UsageScopeCall, Source: storagev1.UsageSourceAgent, InputTokens: &tokens, ObservedAt: at})
	}
	report.Links = []storagev1.UsagePRLink{{Namespace: "n", WorkID: "work-0", Repository: "org/repo", Number: 7, LinkedAt: at}}
	report.PullRequests = []storagev1.UsagePullRequest{{Namespace: "n", Repository: "org/repo", Number: 7, GitHubID: "PR_7",
		State: "merged", MergedAt: &merged, ObservedAt: at}}
	provider.set("LoadUsage", []any{report}, nil)

	filter := storagev1.UsageFilter{Namespaces: []string{"n"}, NamespaceUIDs: map[string]string{"n": "uid"}, WorkID: "work-0",
		MaxRecords: 40_000, AsOf: at}
	got, err := client.LoadUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, report, got, "the report crosses whole, each list in order")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"a report over the message limit crosses in several messages")
	calls := provider.callsTo("LoadUsage")
	require.Len(t, calls, 1)
	require.Equal(t, filter, calls[0].args[0], "the filter crosses with its server-supplied fields")

	provider.set("LoadUsage", []any{storagev1.UsageData{}}, nil)
	got, err = client.LoadUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, storagev1.UsageData{}, got, "an empty report crosses as one message")
}
