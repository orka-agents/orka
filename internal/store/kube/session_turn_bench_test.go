package kube

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	"github.com/orka-agents/orka/internal/store"
	sqlitestore "github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type turnWorkload struct {
	cold, hold            bool
	delay, stagger, pause time.Duration
}

type turnTiming struct {
	pause                                                  time.Duration
	task                                                   corev1alpha1.Task
	control                                                *store.SessionControl
	wall, reads, writes, create, lease, open, final, ready time.Duration
	err                                                    error
}

func BenchmarkACPSessionTurns(b *testing.B) {
	benchmarkSessionTurns(b, turnWorkload{})
}

func BenchmarkACPNewSessionTurns(b *testing.B) {
	benchmarkSessionTurns(b, turnWorkload{cold: true})
}

func BenchmarkACPSessionInterlock(b *testing.B) {
	benchmarkSessionInterlock(b, turnWorkload{})
}

func BenchmarkACPSessionInterlockSpaced(b *testing.B) {
	benchmarkSessionInterlock(b, turnWorkload{stagger: 25 * time.Millisecond, pause: 750 * time.Millisecond})
}

func benchmarkSessionInterlock(b *testing.B, scenario turnWorkload) {
	for _, delay := range []time.Duration{0, 5 * time.Millisecond} {
		for _, hold := range []bool{false, true} {
			if !b.Run(fmt.Sprintf("reuse=%t/delay=%s", hold, delay), func(b *testing.B) {
				work := scenario
				work.delay, work.hold = delay, hold
				benchmarkSessionTurns(b, work)
			}) {
				b.FailNow()
			}
		}
	}
}

func benchmarkSessionTurns(b *testing.B, work turnWorkload) {
	cfg, scheme := startControlStoreTestServer(b)
	for _, workers := range []int{1, 4, 16, 64, 256} {
		if !b.Run(fmt.Sprintf("tasks=%d", workers), func(b *testing.B) {
			counted := *cfg
			count := &controlStoreCounts{delay: work.delay}
			counted.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &controlStoreTransport{rt, count} })
			api, err := client.New(&counted, client.Options{Scheme: scheme})
			require.NoError(b, err)
			ctx := b.Context()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "turns-"}}
			require.NoError(b, api.Create(ctx, ns))
			db, err := sqlitestore.NewDB(filepath.Join(b.TempDir(), "turns.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, db.Close()) })
			backend := sqlitestore.NewStore(db, "")
			persist := storageclienttest.Client(b, backend)
			s, err := NewComposite(api, ns.Name, persist, WithAPIReader(api), WithWatchNamespace(ns.Name), WithControllerEpochInterlockHold(work.hold))
			require.NoError(b, err)
			epoch, err := s.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{NewEpoch: 1, HolderID: "benchmark", RequestDigest: testDigest("epoch")})
			require.NoError(b, err)
			require.NoError(b, backend.SyncControllerEpochMirror(ctx, *epoch))
			fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
			turns := make([]turnTiming, workers*b.N)
			for i := range turns {
				name := fmt.Sprintf("task-%d", i)
				x := &turns[i]
				x.pause = work.pause
				x.task = corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name}, Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "benchmark"}}
				require.NoError(b, api.Create(ctx, &x.task))
				require.NoError(b, backend.CreateSession(ctx, &store.SessionRecord{Namespace: ns.Name, Name: name, SessionType: "task"}))
				if !work.cold {
					require.NoError(b, x.createSession(ctx, s, fence))
				}
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range workers {
				wg.Go(func() {
					<-start
					time.Sleep(time.Duration(i) * work.stagger)
					for j := range b.N {
						x := &turns[j*workers+i]
						x.err = x.run(ctx, s, fence)
					}
				})
			}
			require.NoError(b, s.ReleaseHeldControllerEpochInterlock(ctx))
			count.calls.Store(0)
			count.fenceCalls.Store(0)
			count.sessionLists.Store(0)
			count.promptLists.Store(0)
			b.ResetTimer()
			close(start)
			wg.Wait()
			require.NoError(b, s.ReleaseHeldControllerEpochInterlock(ctx))
			b.StopTimer()
			timedCalls := count.calls.Load()
			timedFences := count.fenceCalls.Load()
			b.ReportMetric(float64(count.sessionLists.Load()), "session-lists")
			b.ReportMetric(float64(count.promptLists.Load()), "prompt-lists")
			stages := make(map[string][]time.Duration)
			for i := range turns {
				x := &turns[i]
				require.NoError(b, x.err)
				stages["total"] = append(stages["total"], x.wall)
				if work.cold {
					stages["create-session"] = append(stages["create-session"], x.create)
				}
				stages["reads"] = append(stages["reads"], x.reads)
				stages["writes"] = append(stages["writes"], x.writes)
				stages["lease"] = append(stages["lease"], x.lease)
				stages["open"] = append(stages["open"], x.open)
				stages["final"] = append(stages["final"], x.final)
				stages["running"] = append(stages["running"], x.ready)
				after, err := s.GetSessionControl(ctx, x.control.Namespace, x.control.SessionName)
				require.NoError(b, err)
				require.Nil(b, after.Lease)
				entries, err := backend.LoadTranscript(ctx, x.control.Namespace, x.control.SessionName, 10)
				require.NoError(b, err)
				require.Len(b, entries, 2)
				projection, err := s.GetOutboxProjection(ctx, x.task.Name)
				require.NoError(b, err)
				require.Less(b, projection.AvailableAt.Year(), 9999)
			}
			total := float64(len(turns))
			b.ReportMetric(total/b.Elapsed().Seconds(), "turns/s")
			b.ReportMetric(float64(timedCalls)/total, "api/turn")
			b.ReportMetric(float64(timedFences)/total, "fence/turn")
			for stage, values := range stages {
				slices.Sort(values)
				b.ReportMetric(float64(values[(len(values)*95+99)/100-1])/float64(time.Millisecond), stage+"-p95-ms")
			}
		}) {
			b.FailNow()
		}
	}
}

func (x *turnTiming) createSession(ctx context.Context, s *Store, fence store.ControllerEpochFence) error {
	name := x.task.Name
	control, err := s.CreateSessionControl(ctx, &store.SessionControl{
		Namespace: x.task.Namespace, SessionName: name, SessionUID: "session-" + name, RequestDigest: testDigest(name),
	}, fence)
	x.control = control
	return err
}

func (x *turnTiming) run(ctx context.Context, s *Store, fence store.ControllerEpochFence) error {
	start := time.Now()
	request, err := x.prepare(ctx, s, fence)
	if err != nil {
		return err
	}
	before := time.Now()
	_, err = s.FinalizeSessionTurn(ctx, request)
	x.final = time.Since(before)
	x.wall = time.Since(start)
	return err
}

func (x *turnTiming) prepare(ctx context.Context, s *Store, fence store.ControllerEpochFence) (store.FinalizeSessionTurnRequest, error) {
	start := time.Now()
	key := store.PromptAttemptKey{Namespace: x.task.Namespace, TaskUID: string(x.task.UID), PromptID: x.task.Name, Attempt: 1}
	a, err := s.CreatePromptAttempt(ctx, boundPromptAttemptForKubeTest(&store.PromptAttempt{
		Key: key, OwnerTaskName: x.task.Name, RequestDigest: testDigest(x.task.Name),
	}), fence)
	if err != nil {
		return store.FinalizeSessionTurnRequest{}, err
	}
	x.writes = time.Since(start)
	if x.control == nil {
		before := time.Now()
		if err := x.createSession(ctx, s, fence); err != nil {
			return store.FinalizeSessionTurnRequest{}, err
		}
		x.create = time.Since(before)
	}
	control := x.control
	tk := store.SessionTurnKey{SessionUID: control.SessionUID, LeaseGeneration: control.LeaseGeneration + 1, TaskUID: key.TaskUID, Attempt: key.Attempt, PromptID: key.PromptID}
	var turn *store.SessionTurn
	for _, state := range []store.PromptExecutionState{store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned, store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning, store.PromptExecutionSettling, store.PromptExecutionSucceeded} {
		before := time.Now()
		if state == store.PromptExecutionReserved || state == store.PromptExecutionSettling {
			a, err = s.GetPromptAttempt(ctx, a.ID)
			if err != nil {
				return store.FinalizeSessionTurnRequest{}, err
			}
			x.reads += time.Since(before)
			before = time.Now()
			a, err = s.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
				ID: a.ID, Fence: fence, ExpectedVersion: a.Version, ExpectedState: a.ExecutionState, NewState: state, OperationID: string(state), OperationDigest: testDigest(string(state)),
			})
		} else {
			step := store.PromptAttemptExecutionStep{ID: a.ID, Fence: fence, From: a.ExecutionState, To: state, Operation: string(state)}
			if state == store.PromptExecutionSessionStarting {
				step.SessionUID = tk.SessionUID
				step.SessionLeaseGeneration = tk.LeaseGeneration
				step.RuntimeInstanceID = x.task.Name
			}
			err = step.Apply(ctx, s)
			a.ExecutionState = state
		}
		if err != nil {
			return store.FinalizeSessionTurnRequest{}, err
		}
		x.writes += time.Since(before)
		if state == store.PromptExecutionRunning {
			x.ready = time.Since(start)
			time.Sleep(x.pause)
		}
		if state != store.PromptExecutionSessionStarting {
			continue
		}
		digest, err := store.SessionMutationLeaseRequestDigest(tk.SessionUID, tk.LeaseGeneration, key.TaskUID, key.Attempt, key.PromptID, a.RequestDigest)
		if err != nil {
			return store.FinalizeSessionTurnRequest{}, err
		}
		before = time.Now()
		control, err = s.AcquireSessionMutationLease(ctx, store.AcquireSessionMutationLeaseRequest{
			Namespace: control.Namespace, SessionName: control.SessionName, SessionUID: control.SessionUID,
			Fence: fence, ExpectedVersion: control.Version, ExpectedLeaseGeneration: control.LeaseGeneration,
			TaskUID: key.TaskUID, Attempt: 1, PromptID: key.PromptID, RequestDigest: digest, Lineage: testSessionLineageClaim(control), AcquiredAt: time.Now().UTC(),
		})
		if err != nil {
			return store.FinalizeSessionTurnRequest{}, err
		}
		x.lease = time.Since(before)
		before = time.Now()
		turn, err = s.CreateSessionTurn(ctx, store.CreateSessionTurnRequest{
			Turn:  store.SessionTurn{Key: tk, PromptAttemptID: a.ID, RequestDigest: testDigest("turn-" + key.PromptID), UserPrompt: "test"},
			Fence: fence, ExpectedSessionVersion: control.Version,
		})
		if err != nil {
			return store.FinalizeSessionTurnRequest{}, err
		}
		x.open = time.Since(before)
	}
	payload := []byte(`{"phase":"Succeeded"}`)
	return store.FinalizeSessionTurnRequest{
		Key: tk, Fence: fence, ExpectedSessionVersion: control.Version, ExpectedTurnVersion: turn.Version, FinalizationDigest: testDigest("final-" + key.PromptID),
		TerminalKind: store.SessionTurnAssistantResult, TerminalContent: "ok", FinalizedAt: time.Now().UTC(),
		Projection: store.OutboxProjection{ID: x.task.Name, AggregateKind: sessionTurnAggregateKind, AggregateID: turn.ID, ProjectionKind: "TaskTerminalStatus", Payload: payload, PayloadDigest: testBytesDigest(payload)},
	}, nil
}

type redirectedCommit struct {
	store.SessionTurnPersistenceStore
	from, to string
}

func (p redirectedCommit) CommitSessionTurnFinalization(ctx context.Context, request store.CommitSessionTurnFinalizationRequest) (*store.SessionTurn, error) {
	turn, err := p.SessionTurnPersistenceStore.CommitSessionTurnFinalization(ctx, request)
	if err == nil && turn.ProjectionID == p.from {
		turn.ProjectionID = p.to
	}
	return turn, err
}

func TestBatchedTurnCommitRecovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, raw, fence := newTestStoreWithEpoch(t)
	db, err := sqlitestore.NewDB(filepath.Join(t.TempDir(), "turns.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	backend := sqlitestore.NewStore(db, "")
	persistence := storageclienttest.Client(t, backend)
	s, err := NewComposite(raw, testControlNamespace, persistence)
	require.NoError(t, err)
	syncTestEpochMirror(t, s, backend)

	var requests [2]store.FinalizeSessionTurnRequest
	for i := range requests {
		name := fmt.Sprintf("task-%d", i)
		task := ensureActiveAgentTask(t, ctx, raw, "tenant-a", name, name)
		require.NoError(t, backend.CreateSession(ctx, &store.SessionRecord{Namespace: task.Namespace, Name: name, SessionType: "task"}))
		x := turnTiming{task: *task}
		requests[i], err = x.prepare(ctx, s, fence)
		require.NoError(t, err)
	}
	s.sessionTurns = redirectedCommit{persistence, requests[0].Projection.ID, requests[1].Projection.ID}
	require.NoError(t, s.epochMutations.Acquire(ctx, 1))
	release := sync.OnceFunc(func() { s.epochMutations.Release(1) })
	defer release()
	var failures [2]error
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() { _, failures[i] = s.FinalizeSessionTurn(ctx, requests[i]) })
	}
	require.Eventually(t, func() bool {
		s.turnBatches.mu.Lock()
		defer s.turnBatches.mu.Unlock()
		group := s.turnBatches.pending
		return group != nil && group.remaining.Load() == 2
	}, 5*time.Second, time.Millisecond)
	release()
	wg.Wait()
	require.ErrorIs(t, failures[0], store.ErrConflict)
	require.NoError(t, failures[1])
	s.sessionTurns = persistence
	for i, request := range requests {
		name := request.Projection.ID
		control, err := s.GetSessionControl(ctx, "tenant-a", name)
		require.NoError(t, err)
		projection, err := s.GetOutboxProjection(ctx, name)
		require.NoError(t, err)
		if i == 0 {
			require.NotNil(t, control.Lease)
			require.Equal(t, 9999, projection.AvailableAt.Year())
			_, err = s.FinalizeSessionTurn(ctx, request)
			require.NoError(t, err)
			control, err = s.GetSessionControl(ctx, "tenant-a", name)
			require.NoError(t, err)
			projection, err = s.GetOutboxProjection(ctx, name)
			require.NoError(t, err)
		}
		require.Nil(t, control.Lease)
		require.Less(t, projection.AvailableAt.Year(), 9999)
		require.Equal(t, request.Projection.AggregateID, projection.AggregateID)
		entries, err := backend.LoadTranscript(ctx, "tenant-a", name, 10)
		require.NoError(t, err)
		require.Len(t, entries, 2)
	}
}
