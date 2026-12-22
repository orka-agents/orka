package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const (
	teammateBenchmarkQuota         = 30
	teammateBenchmarkSeedQuota     = 1 << 20
	teammateBenchmarkTextBytes     = 256
	teammateBenchmarkTurnsPerEpoch = 20
	teammateBenchmarkRetainEpochs  = 4
	teammateBenchmarkPage          = 50
)

type teammateBenchmark struct {
	s      *Store
	scope  storagev1.TeammateScope
	limits storagev1.TeammateClaimRequest
}

func newTeammateBenchmark(b *testing.B, onDisk bool, limits storagev1.TeammateClaimRequest) *teammateBenchmark {
	b.Helper()
	path := ":memory:"
	if onDisk {
		path = filepath.Join(b.TempDir(), "teammate.db")
	}
	db, err := NewDB(path)
	require.NoError(b, err)
	b.Cleanup(func() { _ = db.Close() })

	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	s := NewStore(db, path)
	s.clock = func() time.Time { return now }
	info, err := s.Describe(b.Context())
	require.NoError(b, err)
	_, err = s.AdvanceControllerEpoch(b.Context(), storagev1.AdvanceControllerEpochRequest{
		DatasetID: info.DatasetID, InstallationID: "installation",
		Epoch: store.ControllerEpoch{
			Name: testWriteFence.Name, Epoch: testWriteFence.Epoch, HolderID: testWriteFence.HolderID,
			RequestDigest: controlTestDigest("epoch-" + testWriteFence.HolderID), Version: testWriteFence.Epoch,
			AcquiredAt: now, UpdatedAt: now,
		},
	})
	require.NoError(b, err)

	limits.AgentUID, limits.ServiceAccountUID = "agent-1", "account-1"
	f := &teammateBenchmark{s: s, limits: limits, scope: storagev1.TeammateScope{
		Namespace: "ns", UID: "teammate-1", Issuer: "https://login.example.org", Subject: "4127", Fence: testWriteFence,
	}}
	f.hold(b)
	return f
}

func (f *teammateBenchmark) claim(b *testing.B, action string) storagev1.TeammateClaim {
	b.Helper()
	request := f.limits
	request.TeammateScope, request.Action = f.scope, action
	claim, err := f.s.ReconcileTeammateClaim(b.Context(), request)
	require.NoError(b, err, action)
	return claim
}

func (f *teammateBenchmark) hold(b *testing.B) {
	b.Helper()
	f.scope.Generation = 0
	f.scope.Generation = f.claim(b, teammateClaimReserve).Generation
	f.claim(b, teammateClaimActivate)
}

func (f *teammateBenchmark) reset(b *testing.B) {
	b.Helper()
	for _, action := range []string{teammateClaimRetire, teammateClaimPurge, teammateClaimRelease} {
		f.claim(b, action)
	}
	f.hold(b)
}

func (f *teammateBenchmark) send(ctx context.Context, key, text string) (storagev1.TeammateReceipt, error) {
	return f.s.AdmitTeammateInput(ctx, storagev1.TeammateInput{
		TeammateScope: f.scope, Kind: teammateKindMessage, Key: key, Text: text,
	})
}

func (f *teammateBenchmark) request(action string, turn storagev1.TeammateTurn) storagev1.TeammateTurnRequest {
	return storagev1.TeammateTurnRequest{
		TeammateScope: f.scope, Action: action, EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID,
		AttemptID: turn.AttemptID, ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
}

func (f *teammateBenchmark) step(b *testing.B, request storagev1.TeammateTurnRequest) storagev1.TeammateTurn {
	b.Helper()
	turn, err := f.s.AdvanceTeammateTurn(b.Context(), request)
	require.NoError(b, err, request.Action)
	return turn
}

func (f *teammateBenchmark) begin(b *testing.B, key, text string) storagev1.TeammateTurn {
	b.Helper()
	_, err := f.send(b.Context(), key, text)
	require.NoError(b, err)
	claim := f.request(teammateTurnClaim, storagev1.TeammateTurn{})
	claim.LeaseDuration, claim.CharterDigest = teammateTestLease, controlTestDigest("charter")
	claimed := f.step(b, claim)
	bind := f.request(teammateTurnBind, claimed)
	bind.TaskUID = "task-" + claimed.EntryID
	begin := f.request(teammateTurnBegin, f.step(b, bind))
	beginTeammateTest(&begin)
	return f.step(b, begin)
}

func (f *teammateBenchmark) seed(b *testing.B, turns int, text string) storagev1.TeammateTurn {
	b.Helper()
	for i := range turns {
		stage := f.request(teammateTurnStage, f.begin(b, fmt.Sprintf("seed-%d", i), text))
		stage.Reply = text
		finish := f.request(teammateTurnFinish, f.step(b, stage))
		finish.Outcome = teammateOutcomeSucceeded
		f.step(b, finish)
	}
	return f.begin(b, "current", text)
}

func (f *teammateBenchmark) measureTurn(b *testing.B, request storagev1.TeammateTurnRequest, want int) {
	b.Helper()
	measureTeammateMessages(b, want, func(ctx context.Context) (int, error) {
		turn, err := f.s.AdvanceTeammateTurn(ctx, request)
		return len(turn.Messages), err
	})
}

func measureTeammateMessages(b *testing.B, want int, read func(context.Context) (int, error)) {
	b.Helper()
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		got, err := read(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if got != want {
			b.Fatalf("got %d messages, want %d", got, want)
		}
	}
	b.ReportMetric(float64(want), "messages/op")
}

func BenchmarkTeammateOwnerMessage(b *testing.B) {
	keys := make([]string, teammateBenchmarkQuota)
	for i := range keys {
		keys[i] = fmt.Sprintf("key-%02d", i)
	}
	for _, storage := range []struct {
		name   string
		onDisk bool
	}{{"memory", false}, {"file", true}} {
		for _, size := range []int{teammateBenchmarkTextBytes, teammateWindowBytes - teammateMessageHeaderBytes} {
			b.Run(fmt.Sprintf("storage=%s/bytes=%d", storage.name, size), func(b *testing.B) {
				f := newTeammateBenchmark(b, storage.onDisk, storagev1.TeammateClaimRequest{HourlyLimit: teammateBenchmarkQuota})
				text := strings.Repeat("q", size)
				b.Run("op=admit", func(b *testing.B) { benchmarkTeammateAdmit(b, f, keys, text) })
				b.Run("op=retry", func(b *testing.B) { benchmarkTeammateRetry(b, f, keys, text) })
			})
		}
	}
}

func benchmarkTeammateAdmit(b *testing.B, f *teammateBenchmark, keys []string, text string) {
	f.reset(b)
	ctx := b.Context()
	sent := 0
	b.ReportAllocs()
	for b.Loop() {
		if sent == len(keys) {
			b.StopTimer()
			f.reset(b)
			sent = 0
			b.StartTimer()
		}
		receipt, err := f.send(ctx, keys[sent], text)
		if err != nil {
			b.Fatal(err)
		}
		if receipt.State != teammateEntryQueued {
			b.Fatalf("got receipt state %q", receipt.State)
		}
		sent++
	}
}

func benchmarkTeammateRetry(b *testing.B, f *teammateBenchmark, keys []string, text string) {
	f.reset(b)
	ctx := b.Context()
	receipts := make([]storagev1.TeammateReceipt, len(keys))
	for i, key := range keys {
		receipt, err := f.send(ctx, key, text)
		require.NoError(b, err)
		receipts[i] = receipt
	}
	next := 0
	b.ReportAllocs()
	for b.Loop() {
		receipt, err := f.send(ctx, keys[next], text)
		if err != nil {
			b.Fatal(err)
		}
		if receipt != receipts[next] {
			b.Fatalf("retry returned a different receipt for %s", keys[next])
		}
		next = (next + 1) % len(keys)
	}
}

func BenchmarkTeammateReplay(b *testing.B) {
	for _, test := range []struct {
		name     string
		turns    int
		bytes    int
		rotateAt int64
		messages int
	}{
		{"input_only", 0, teammateBenchmarkTextBytes, 40, 1},
		{"message_bound", 19, teammateBenchmarkTextBytes, 40, 39},
		{"byte_bound", 19, 8 * 1024, 40, 15},
		{"byte_bound_long_epoch", 99, 8 * 1024, 200, 15},
	} {
		b.Run(test.name, func(b *testing.B) {
			f := newTeammateBenchmark(b, true, storagev1.TeammateClaimRequest{
				HourlyLimit: teammateBenchmarkSeedQuota, RotateAtMessages: test.rotateAt,
			})
			running := f.seed(b, test.turns, strings.Repeat("q", test.bytes))
			require.Equal(b, int64(1), running.Epoch)
			f.measureTurn(b, f.request(teammateTurnReplay, running), test.messages)
		})
	}
}

func BenchmarkTeammateRetainedHistory(b *testing.B) {
	for _, rotations := range []int{5, 40} {
		b.Run(fmt.Sprintf("rotations=%d", rotations), func(b *testing.B) {
			f := newTeammateBenchmark(b, true, storagev1.TeammateClaimRequest{
				HourlyLimit: teammateBenchmarkSeedQuota, RotateAtMessages: 2 * teammateBenchmarkTurnsPerEpoch,
				RetainEpochs: teammateBenchmarkRetainEpochs,
			})
			running := f.seed(b, rotations*teammateBenchmarkTurnsPerEpoch, strings.Repeat("q", teammateBenchmarkTextBytes))
			require.Equal(b, int64(rotations+1), running.Epoch)
			owner := storagev1.TeammatePageRequest{TeammateScope: f.scope, Limit: teammateMaxPageMessages}
			retained, err := f.s.ListTeammateMessages(b.Context(), owner)
			require.NoError(b, err)
			require.Empty(b, retained.Next)
			require.Len(b, retained.Messages, 2*teammateBenchmarkTurnsPerEpoch*teammateBenchmarkRetainEpochs+1)

			owner.Limit = teammateBenchmarkPage
			first := f.request(teammateTurnHistory, running)
			first.PageSize = teammateBenchmarkPage
			next := first
			next.After = f.step(b, first).Next
			require.NotEmpty(b, next.After)

			b.Run("op=owner_page", func(b *testing.B) {
				measureTeammateMessages(b, teammateBenchmarkPage, func(ctx context.Context) (int, error) {
					page, err := f.s.ListTeammateMessages(ctx, owner)
					return len(page.Messages), err
				})
			})
			b.Run("op=turn_first_page", func(b *testing.B) { f.measureTurn(b, first, teammateBenchmarkPage+1) })
			b.Run("op=turn_next_page", func(b *testing.B) { f.measureTurn(b, next, teammateBenchmarkPage) })
			b.Run("op=turn_replay", func(b *testing.B) { f.measureTurn(b, f.request(teammateTurnReplay, running), 2) })
		})
	}
}
