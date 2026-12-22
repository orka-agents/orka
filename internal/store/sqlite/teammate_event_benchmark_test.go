package sqlite

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const (
	teammateEventBenchmarkSource = "builds.example.org"
	teammateEventBenchmarkType   = "build.failed"
	teammateEventBenchmarkRule   = "nightly-build"
	teammateEventBenchmarkStorm  = 100
	teammateEventTestSenders     = 32
)

type teammateEventState struct {
	changes   int64
	watermark int64
	entries   int64
	accepted  int64
	receipts  int64
	messages  int64
}

func teammateEventKeys(count int) []string {
	keys := make([]string, count)
	for i := range keys {
		keys[i] = store.CanonicalControlID("teammate-event",
			teammateEventBenchmarkSource, teammateEventBenchmarkType, fmt.Sprintf("event-%04d", i))
	}
	return keys
}

func admitTeammateEvent(ctx context.Context, s *Store, scope storagev1.TeammateScope, key string) (storagev1.TeammateReceipt, error) {
	return s.AdmitTeammateInput(ctx, storagev1.TeammateInput{
		TeammateScope: scope, Kind: "event",
		EventActiveUntil: s.now().Add(time.Hour), Key: key,
		Text: fmt.Sprintf("Event subscription %q fired. Follow your charter.", teammateEventBenchmarkRule),
	})
}

func readTeammateEventState(tb testing.TB, s *Store, scope storagev1.TeammateScope) teammateEventState {
	tb.Helper()
	var state teammateEventState
	require.NoError(tb, s.db.QueryRowContext(tb.Context(), `SELECT total_changes(),
		(SELECT last_wake_at_ns FROM teammate_claims WHERE namespace = ?1 AND teammate_uid = ?2),
		(SELECT COUNT(*) FROM teammate_entries WHERE namespace = ?1 AND teammate_uid = ?2 AND kind = 'wake'),
		(SELECT COUNT(*) FROM teammate_receipts WHERE namespace = ?1 AND teammate_uid = ?2 AND kind = 'wake' AND accepted = 1),
		(SELECT COUNT(*) FROM teammate_receipts WHERE namespace = ?1 AND teammate_uid = ?2),
		(SELECT COUNT(*) FROM teammate_messages WHERE namespace = ?1 AND teammate_uid = ?2)`, scope.Namespace, scope.UID).
		Scan(&state.changes, &state.watermark, &state.entries, &state.accepted, &state.receipts, &state.messages))
	return state
}

func (f *teammateBenchmark) drainWake(b *testing.B) {
	b.Helper()
	claim := f.request(teammateTurnClaim, storagev1.TeammateTurn{})
	claim.LeaseDuration, claim.CharterDigest = teammateTestLease, controlTestDigest("charter")
	finish := f.request(teammateTurnFinish, f.step(b, claim))
	finish.Outcome = teammateOutcomeCancelled
	f.step(b, finish)
}

func (f *teammateBenchmark) resetWithWatermark(b *testing.B) {
	b.Helper()
	f.reset(b)
	receipt, err := f.s.AdmitTeammateInput(b.Context(), storagev1.TeammateInput{
		TeammateScope: f.scope, Kind: teammateKindWake, ScheduledAt: f.s.now(),
	})
	require.NoError(b, err)
	require.Equal(b, teammateEntryQueued, receipt.State)
	f.drainWake(b)
}

func (f *teammateBenchmark) requireAdmittedEvents(b *testing.B, count int) teammateEventState {
	b.Helper()
	state := readTeammateEventState(b, f.s, f.scope)
	admitted := int64(count) + 1
	require.Equal(b, f.s.now().UnixNano(), state.watermark)
	require.Equal(b, admitted, state.entries)
	require.Equal(b, admitted, state.accepted)
	require.Equal(b, admitted, state.receipts)
	return state
}

func (f *teammateBenchmark) seedEvents(b *testing.B, keys []string) []storagev1.TeammateReceipt {
	b.Helper()
	f.resetWithWatermark(b)
	receipts := make([]storagev1.TeammateReceipt, len(keys))
	for i, key := range keys {
		if i > 0 {
			f.drainWake(b)
			receipts[i-1].State = teammateOutcomeCancelled
		}
		receipt, err := admitTeammateEvent(b.Context(), f.s, f.scope, key)
		require.NoError(b, err)
		require.Equal(b, teammateEntryQueued, receipt.State)
		receipts[i] = receipt
	}
	return receipts
}

func (f *teammateBenchmark) measureEventDuplicates(
	b *testing.B, keys []string, receipts []storagev1.TeammateReceipt, duplicates int,
) {
	b.Helper()
	before := f.requireAdmittedEvents(b, len(keys))
	ctx := b.Context()
	next := 0
	b.ReportAllocs()
	for b.Loop() {
		for range duplicates {
			receipt, err := admitTeammateEvent(ctx, f.s, f.scope, keys[next])
			if err != nil {
				b.Fatal(err)
			}
			if receipt != receipts[next] {
				b.Fatalf("duplicate returned a different receipt for %s", keys[next])
			}
			next = (next + 1) % len(keys)
		}
	}
	require.Equal(b, before, f.requireAdmittedEvents(b, len(keys)))
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*duplicates), "ns/duplicate")
	b.ReportMetric(float64(len(keys)), "admitted")
}

func benchmarkTeammateEventAdmit(b *testing.B, f *teammateBenchmark, keys []string) {
	f.resetWithWatermark(b)
	ctx := b.Context()
	sent := 0
	b.ReportAllocs()
	for b.Loop() {
		receipt, err := admitTeammateEvent(ctx, f.s, f.scope, keys[sent])
		if err != nil {
			b.Fatal(err)
		}
		if receipt.State != teammateEntryQueued {
			b.Fatalf("got receipt state %q", receipt.State)
		}
		b.StopTimer()
		sent++
		f.drainWake(b)
		if sent == len(keys) {
			f.requireAdmittedEvents(b, sent)
			f.resetWithWatermark(b)
			sent = 0
		}
		b.StartTimer()
	}
	f.requireAdmittedEvents(b, sent)
}

func BenchmarkTeammateEventSignal(b *testing.B) {
	keys := teammateEventKeys(int(defaultTeammateLimits.wakeHourly) - 1)
	for _, storage := range []struct {
		name   string
		onDisk bool
	}{{"memory", false}, {"file", true}} {
		b.Run("storage="+storage.name, func(b *testing.B) {
			f := newTeammateBenchmark(b, storage.onDisk, storagev1.TeammateClaimRequest{})
			b.Run("op=admit", func(b *testing.B) { benchmarkTeammateEventAdmit(b, f, keys) })
			b.Run("op=duplicate", func(b *testing.B) {
				f.measureEventDuplicates(b, keys, f.seedEvents(b, keys), 1)
			})
		})
	}
}

func BenchmarkTeammateEventDuplicateStorm(b *testing.B) {
	for _, admitted := range []int{1, 48, 1024} {
		b.Run(fmt.Sprintf("admitted=%d", admitted), func(b *testing.B) {
			f := newTeammateBenchmark(b, true, storagev1.TeammateClaimRequest{
				WakeHourlyLimit: teammateBenchmarkSeedQuota, WakeDailyLimit: teammateBenchmarkSeedQuota,
			})
			keys := teammateEventKeys(admitted)
			receipts := f.seedEvents(b, keys)
			for _, duplicates := range []int{1, teammateEventBenchmarkStorm} {
				b.Run(fmt.Sprintf("duplicates=%d", duplicates), func(b *testing.B) {
					f.measureEventDuplicates(b, keys, receipts, duplicates)
				})
			}
		})
	}
}

func TestTeammateEventDuplicateStormAddsNoWork(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	scheduled := f.now
	f.mustWake(scheduled)
	f.mustAnswer("scheduled report")
	f.now = scheduled.Add(2 * time.Minute)
	keys := teammateEventKeys(2)

	receipts := make([]storagev1.TeammateReceipt, teammateEventTestSenders)
	errs := make([]error, teammateEventTestSenders)
	var group sync.WaitGroup
	for i := range receipts {
		group.Go(func() { receipts[i], errs[i] = admitTeammateEvent(t.Context(), f.s, f.scope, keys[0]) })
	}
	group.Wait()
	admitted := receipts[0]
	require.NotEmpty(t, admitted.EntryID)
	require.Equal(t, teammateEntryQueued, admitted.State)
	for i, receipt := range receipts {
		require.NoError(t, errs[i])
		require.Equal(t, admitted, receipt)
	}
	provenance := f.provenance()
	require.Len(t, provenance, 3)
	require.Equal(t, teammateProvenance{kind: "event", method: "controller", channel: "event"}, provenance[2])

	before := readTeammateEventState(t, f.s, f.scope)
	require.Equal(t, scheduled.UnixNano(), before.watermark)
	require.Equal(t, int64(2), before.entries)
	require.Equal(t, int64(2), before.accepted)
	require.Equal(t, int64(2), before.receipts)
	claim, records := f.dump("teammate_claims"), f.privateRecords()
	for _, elapsed := range []time.Duration{0, time.Minute, 2 * time.Hour} {
		f.now = f.now.Add(elapsed)
		for range teammateEventTestSenders {
			receipt, err := admitTeammateEvent(t.Context(), f.s, f.scope, keys[0])
			require.NoError(t, err)
			require.Equal(t, admitted, receipt)
		}
	}
	require.Equal(t, before, readTeammateEventState(t, f.s, f.scope))

	_, err := admitTeammateEvent(t.Context(), f.s, f.scope, keys[1])
	require.ErrorIs(t, err, store.ErrCapacity)
	require.Equal(t, claim, f.dump("teammate_claims"))
	require.Equal(t, records, f.privateRecords())

	require.Equal(t, admitted.EntryID, f.mustAnswer("event report").EntryID)
	answered := readTeammateEventState(t, f.s, f.scope)
	receipt, err := admitTeammateEvent(t.Context(), f.s, f.scope, keys[0])
	require.NoError(t, err)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: admitted.EntryID, State: teammateOutcomeSucceeded}, receipt)
	require.Equal(t, answered, readTeammateEventState(t, f.s, f.scope))
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)

	require.Equal(t, teammateEntryQueued, f.mustWake(scheduled.Add(time.Minute)).State)
}
