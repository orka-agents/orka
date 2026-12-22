package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammatePoolTestUID     = "44444444-4444-4444-4444-444444444444"
	teammatePoolTestOther   = "55555555-5555-5555-5555-555555555555"
	teammatePoolTestName    = "installation"
	teammatePoolTestEntry   = "entry-1"
	teammatePoolTestAccount = "account-uid"
	teammatePoolTestPrivate = "private store detail"
)

type teammatePoolTestInbox struct {
	storagev1.TeammateInboxStore
	claim    storagev1.TeammateClaim
	turn     storagev1.TeammateTurn
	err      error
	inspects int
	mutated  []string
}

func (i *teammatePoolTestInbox) ReconcileTeammateClaim(_ context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	if request.Action != acpTeammateActionInspect {
		i.mutated = append(i.mutated, "claim:"+request.Action)
		return storagev1.TeammateClaim{}, storagev1.ErrConflict
	}
	i.inspects++
	return i.claim, i.err
}

func (i *teammatePoolTestInbox) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	if request.Action != acpTeammateActionInspect {
		i.mutated = append(i.mutated, "turn:"+request.Action)
		if request.Action == acpTeammateActionFinish && request.Outcome == acpTeammateOutcomeCancelled &&
			request.EntryID == i.turn.EntryID && request.TaskUID == i.turn.TaskUID && i.claim.State == "Suspended" {
			i.turn.State, i.turn.Outcome = acpTeammateTurnCompleted, request.Outcome
			return i.turn, nil
		}
		return storagev1.TeammateTurn{}, storagev1.ErrConflict
	}
	return i.turn, i.err
}

type teammatePoolFixture struct {
	ctx        context.Context
	reconciler *TaskReconciler
	inbox      *teammatePoolTestInbox
	task       *corev1alpha1.Task
	agent      *corev1alpha1.Agent
}

func teammatePoolTestImage(digit string) string {
	return "docker.io/example/claude@sha256:" + strings.Repeat(digit, 64)
}

func stripTeammatePoolMetadata(task *corev1alpha1.Task) {
	delete(task.Labels, acpTeammateLabel)
	delete(task.Annotations, acpTeammateEntryAnnotation)
	task.OwnerReferences = nil
}

func newTeammatePoolFixture(t *testing.T, mutate func(*corev1alpha1.Task, *corev1alpha1.Agent)) *teammatePoolFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	task := bindingTestTask()
	task.Spec.Workspace.GitRepo = ""
	task.Labels = map[string]string{acpTeammateLabel: teammatePoolTestName}
	task.Annotations = map[string]string{acpTeammateEntryAnnotation: teammatePoolTestEntry}
	task.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: acpTeammateKind,
		Name: teammatePoolTestName, UID: teammatePoolTestUID, Controller: new(true),
	}}
	agent := bindingTestAgent()
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeClaude
	agent.Spec.Runtime.DefaultAllowedTools = []string{}
	agent.Spec.Runtime.DefaultAllowBash = new(false)
	if mutate != nil {
		mutate(task, agent)
	}

	tm := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{Name: teammatePoolTestName, Namespace: task.Namespace, UID: teammatePoolTestUID}}
	tm.Spec.AgentRef.Name = agent.Name
	tm.Spec.ServiceAccountName = "reader"
	tm.Spec.Owner = corev1alpha1.TeammateOwner{Issuer: "https://login.example.org", Subject: "4127"}
	if acpTeammateEvidence(task) {
		markACPTeammateAgent(agent)
	}
	reconciler, control := newBindingTestReconciler(t, task, bindingTestNamespace(), tm, agent)
	watching, ok := reconciler.Client.(client.WithWatch)
	if !ok {
		t.Fatal("binding test client does not support interception")
	}
	reconciler.Client = interceptor.NewClient(watching, interceptor.Funcs{
		Create: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if pool, ok := object.(*corev1alpha1.RuntimePool); ok && pool.UID == "" {
				pool.UID, pool.Generation = types.UID("created-"+pool.Name), 1
			}
			return delegate.Create(ctx, object, options...)
		},
	})
	epochs, stop := startACPRecoveryEpochManager(t, ctx, control, "controller-test")
	t.Cleanup(stop)

	inbox := &teammatePoolTestInbox{
		claim: storagev1.TeammateClaim{
			UID: teammatePoolTestUID, AgentUID: string(bindingTestAgent().UID), ServiceAccountUID: teammatePoolTestAccount,
			State: acpTeammateClaimHeld, ActiveEntryID: teammatePoolTestEntry, Generation: 1, Epoch: 1,
		},
		turn: storagev1.TeammateTurn{
			EntryID: teammatePoolTestEntry, TaskName: task.Name, TaskUID: string(task.UID),
			State: acpTeammateTurnBound, ClaimGeneration: 1, Epoch: 1,
		},
	}
	reconciler.DurableControlStore = control
	reconciler.ControllerEpochManager = epochs
	reconciler.ACPRuntimeNamespace = "orka-runtimes"
	reconciler.ACPRuntimeImages.Claude = teammatePoolTestImage("a")
	reconciler.TeammateTurns = &ACPTeammateTurns{
		Store: inbox,
		Scope: func(_ context.Context, ref ACPTeammateTurnRef) (ACPTeammateTurnScope, error) {
			return ACPTeammateTurnScope{
				TeammateScope: storagev1.TeammateScope{
					Namespace: ref.Namespace, UID: string(ref.TeammateUID), Generation: 1,
					Issuer: "https://login.example.org", Subject: "4127",
				},
				AgentUID: string(bindingTestAgent().UID), ServiceAccountUID: teammatePoolTestAccount,
			}, nil
		},
		Ready: func(context.Context, ACPTeammateReadiness) error { return nil },
		Charter: func(context.Context, ACPTeammateTurnRef) (ACPTeammateCharter, error) {
			return ACPTeammateCharter{}, errors.New("admission must not read the charter")
		},
	}
	return &teammatePoolFixture{ctx: ctx, reconciler: reconciler, inbox: inbox, task: task, agent: agent}
}

func (f *teammatePoolFixture) live(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	live := &corev1alpha1.Task{}
	if err := f.reconciler.Get(f.ctx, client.ObjectKeyFromObject(f.task), live); err != nil {
		t.Fatal(err)
	}
	return live
}

func (f *teammatePoolFixture) pools(t *testing.T) []corev1alpha1.RuntimePool {
	t.Helper()
	list := &corev1alpha1.RuntimePoolList{}
	if err := f.reconciler.List(f.ctx, list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func (f *teammatePoolFixture) bind(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	return bindACPQueueTaskForTest(t, f.ctx, f.reconciler, f.task, f.agent)
}

func (f *teammatePoolFixture) queue(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	if _, err := f.reconciler.queueACPRuntimeTask(f.ctx, f.live(t), f.agent); err != nil {
		t.Fatalf("queue Task: %v", err)
	}
	return f.live(t)
}

func (f *teammatePoolFixture) loadBound(t *testing.T, task *corev1alpha1.Task) *verifiedAgentExecution {
	t.Helper()
	bound, err := f.reconciler.loadVerifiedBoundExecution(f.ctx, task, task.Status.AgentExecutionBinding)
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

func (f *teammatePoolFixture) dispatcher() *ACPDispatcher {
	return &ACPDispatcher{
		Client: f.reconciler.Client, Store: f.reconciler.DurableControlStore,
		Snapshots: f.reconciler.AgentExecutionSnapshots, Epochs: f.reconciler.ControllerEpochManager,
		TeammateTurns: f.reconciler.TeammateTurns, APIReader: f.reconciler.Client, EventStore: f.reconciler.DurableControlStore.(store.ExecutionEventStore), ResultStore: f.reconciler.DurableControlStore.(store.ResultStore),
	}
}

func requireTeammatePoolFailure(t *testing.T, task *corev1alpha1.Task, reason corev1alpha1.TaskExecutionReason) {
	t.Helper()
	execution := task.Status.Execution
	if execution == nil || execution.State != corev1alpha1.TaskExecutionStateFailed || execution.Reason != reason {
		t.Fatalf("Task execution = %+v, want Failed with reason %q", execution, reason)
	}
}

func teammatePoolTestPlan(t *testing.T, teammateUID types.UID, image string) ACPRuntimePlan {
	t.Helper()
	profile := harnessProfileForTest()
	profile.ProviderKind = runtimePoolProviderClaude
	profile.AdapterDigests = acp.BuiltInRuntimeAdapterDigests(profile.ProviderKind)
	digest, err := harnessv2.CanonicalProfileDigest(profile)
	if err != nil {
		t.Fatal(err)
	}
	plan := ACPRuntimePlan{Profile: profile, Digest: digest}
	if teammateUID != "" {
		plan.Teammate = ACPRuntimeTeammate{Name: teammatePoolTestName, UID: teammateUID}
	}
	plan, err = acpRuntimePlanWithImage(plan, image)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func teammatePoolTestPool(t *testing.T, plan ACPRuntimePlan) *corev1alpha1.RuntimePool {
	t.Helper()
	identity, err := acpRuntimePoolTrustIdentity("default", plan)
	if err != nil {
		t.Fatal(err)
	}
	pool := runtimePoolForImageRotationTest("default", "pool-uid", plan)
	pool.Generation = 1
	pool.Labels = map[string]string{acpRuntimePoolLabel: booleanTrueValue}
	pool.Spec.TrustDomain.Identity = identity
	return pool
}

func TestACPTeammatePoolPlansStaySeparated(t *testing.T) {
	t.Parallel()
	image := teammatePoolTestImage("a")
	plans := map[string]ACPRuntimePlan{
		"ordinary": teammatePoolTestPlan(t, "", image),
		"first":    teammatePoolTestPlan(t, teammatePoolTestUID, image),
		"second":   teammatePoolTestPlan(t, teammatePoolTestOther, image),
	}
	for planName, plan := range plans {
		if got, want := strings.HasPrefix(plan.PoolName, teammateRuntimePoolNamePrefix), planName != "ordinary"; got != want {
			t.Fatalf("%s pool name %q dedicated = %v, want %v", planName, plan.PoolName, got, want)
		}
		for poolName, poolPlan := range plans {
			pool := teammatePoolTestPool(t, poolPlan)
			if err := requireACPRuntimePoolTrustDomain(pool, plan); (err == nil) != (planName == poolName) {
				t.Errorf("%s plan with %s pool: %v", planName, poolName, err)
			}
			if _, err := acpRuntimeDeliveryPlanForSelectedPool(plan, pool); (err == nil) != (planName == poolName) {
				t.Errorf("%s plan selecting %s pool: %v", planName, poolName, err)
			}
		}
	}

	disguised := teammatePoolTestPool(t, plans["first"])
	disguised.Spec.TrustDomain.Identity = "namespace:default"
	for _, planName := range []string{"ordinary", "first"} {
		if err := requireACPRuntimePoolTrustDomain(disguised, plans[planName]); err == nil {
			t.Errorf("%s plan accepted a reserved name with an ordinary trust domain", planName)
		}
	}
	if err := requireACPRuntimePoolTrustDomain(nil, plans["ordinary"]); err == nil {
		t.Error("missing RuntimePool was accepted")
	}

	mismatched := plans["first"]
	mismatched.PoolName = plans["ordinary"].PoolName
	if _, err := acpRuntimePoolTrustIdentity("default", mismatched); err == nil {
		t.Error("Teammate plan accepted an ordinary pool name")
	}
}

func TestACPTeammatePoolSurvivesImageRotation(t *testing.T) {
	t.Parallel()
	oldImage, newImage := teammatePoolTestImage("a"), teammatePoolTestImage("b")
	plan := teammatePoolTestPlan(t, teammatePoolTestUID, oldImage)
	selection, err := currentACPRuntimeDeliveryPlan(plan, ACPRuntimeImages{Claude: newImage})
	if err != nil {
		t.Fatal(err)
	}
	want := teammatePoolTestPlan(t, teammatePoolTestUID, newImage)
	if !selection.allowPoolCreation || selection.plan.PoolName != want.PoolName || selection.plan.Image != newImage ||
		selection.plan.Teammate != plan.Teammate || selection.plan.PoolName == plan.PoolName {
		t.Fatalf("rotated selection = %+v, want dedicated pool %q", selection, want.PoolName)
	}
	pool := teammatePoolTestPool(t, plan)
	if !acpRuntimePoolImageRequiresHistoricalRecovery(pool, ACPRuntimeImages{Claude: newImage}) {
		t.Error("superseded dedicated pool was not reported")
	}
	if acpRuntimePoolImageRequiresHistoricalRecovery(pool, ACPRuntimeImages{Claude: oldImage}) {
		t.Error("current dedicated pool was reported as superseded")
	}
	selected, err := acpRuntimeDeliveryPlanForSelectedPool(selection.plan, pool)
	if err != nil {
		t.Fatalf("select the original dedicated pool after rotation: %v", err)
	}
	if selected.PoolName != plan.PoolName || selected.Image != oldImage {
		t.Fatalf("selected plan = %q %q, want the original pool and image", selected.PoolName, selected.Image)
	}
}

func TestACPTeammateBindingFreezesDedicatedPool(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, nil)
	bound := f.loadBound(t, f.bind(t))
	want := agentExecutionSnapshotTeammate{Name: teammatePoolTestName, UID: teammatePoolTestUID, EntryID: teammatePoolTestEntry}
	if bound.body.Teammate == nil || *bound.body.Teammate != want {
		t.Fatalf("frozen Teammate = %+v, want %+v", bound.body.Teammate, want)
	}
	if !strings.HasPrefix(bound.body.PoolName, teammateRuntimePoolNamePrefix) || bound.plan.PoolName != bound.body.PoolName ||
		bound.plan.Teammate != want.runtimeTeammate() {
		t.Fatalf("frozen plan = %+v, want a dedicated pool", bound.plan)
	}
	if len(f.pools(t)) != 0 || len(f.inbox.mutated) != 0 {
		t.Fatalf("binding created pools or changed the inbox: %v", f.inbox.mutated)
	}
}

func TestACPTeammateBindingRefusesUnverifiedTurns(t *testing.T) {
	t.Parallel()
	unverified, unsupported := errACPTeammateUnverified.reason, errACPTeammateUnsupported.reason
	for name, test := range map[string]struct {
		mutate  func(*corev1alpha1.Task, *corev1alpha1.Agent)
		arrange func(*teammatePoolFixture)
		reason  corev1alpha1.TaskExecutionReason
	}{
		"label only": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Annotations, task.OwnerReferences = nil, nil
		}},
		"entry missing": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Annotations = nil
		}},
		"label names another Teammate": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Labels[acpTeammateLabel] = "another"
		}},
		"owner is not the controller": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.OwnerReferences[0].Controller = nil
		}},
		"owner group is foreign": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.OwnerReferences[0].APIVersion = "example.org/v1"
		}},
		"owner UID cannot name a trust domain": {reason: unverified, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.OwnerReferences[0].UID = "Not_A_Label"
		}},
		"Session": {reason: unsupported, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"}
		}},
		"execution workspace": {reason: unsupported, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Spec.Execution = &corev1alpha1.ExecutionSpec{Workspace: &corev1alpha1.ExecutionWorkspaceSpec{}}
		}},
		"write intent": {reason: unsupported, mutate: func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Spec.Workspace.Intent = corev1alpha1.WorkspaceIntentWrite
		}},
		"shell access": {reason: acpInvalidRuntimeProfileReason, mutate: func(_ *corev1alpha1.Task, agent *corev1alpha1.Agent) {
			agent.Spec.Runtime.DefaultAllowBash = new(true)
		}},
		"unsupported provider": {reason: acpInvalidRuntimeProfileReason, mutate: func(_ *corev1alpha1.Task, agent *corev1alpha1.Agent) {
			agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex
			agent.Spec.Runtime.DefaultAllowedTools, agent.Spec.Runtime.DefaultAllowBash = nil, nil
		}},
		"store is not configured": {reason: unsupported, arrange: func(f *teammatePoolFixture) {
			f.reconciler.TeammateTurns = nil
		}},
		"claim is missing": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.err = storagev1.ErrNotFound
		}},
		"claim is suspended": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.claim.State = "Suspended"
		}},
		"claim belongs to another Agent": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.claim.AgentUID = "another-agent"
		}},
		"another entry is active": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.claim.ActiveEntryID = "entry-2"
		}},
		"turn is bound to another Task": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.turn.TaskUID = "another-task"
		}},
		"turn was stopped": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.claim.StopGeneration = 1
		}},
		"turn already completed": {reason: unverified, arrange: func(f *teammatePoolFixture) {
			f.inbox.turn.State = acpTeammateTurnCompleted
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammatePoolFixture(t, test.mutate)
			if test.arrange != nil {
				test.arrange(f)
			}
			if _, err, handled := f.reconciler.ensureAgentExecutionBinding(f.ctx, f.live(t), f.agent); err != nil || !handled {
				t.Fatalf("binding handled = %v, error = %v; want a settled refusal", handled, err)
			}
			live := f.live(t)
			requireTeammatePoolFailure(t, live, test.reason)
			if live.Status.AgentExecutionBinding != nil || len(f.pools(t)) != 0 || len(f.inbox.mutated) != 0 {
				t.Fatalf("refusal left binding %+v or changed the inbox %v", live.Status.AgentExecutionBinding, f.inbox.mutated)
			}
		})
	}
}

func TestACPTeammateBindingWaitsForTurn(t *testing.T) {
	t.Parallel()
	for name, arrange := range map[string]func(*teammatePoolTestInbox){
		"turn has no Task yet": func(inbox *teammatePoolTestInbox) {
			inbox.turn.State, inbox.turn.TaskUID = acpTeammateTurnClaimed, ""
		},
		"store is unavailable": func(inbox *teammatePoolTestInbox) {
			inbox.err = errors.New(teammatePoolTestPrivate)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammatePoolFixture(t, nil)
			arrange(f.inbox)
			result, err, handled := f.reconciler.ensureAgentExecutionBinding(f.ctx, f.live(t), f.agent)
			if err != nil || !handled || result.RequeueAfter <= 0 {
				t.Fatalf("binding = %+v, handled = %v, error = %v; want a retry", result, handled, err)
			}
			if live := f.live(t); live.Status.AgentExecutionBinding != nil || live.Status.Execution != nil {
				t.Fatalf("waiting Task status = %+v", live.Status)
			}
			_, err = f.reconciler.resolveAgentExecutionCandidate(f.ctx, f.live(t), f.agent)
			if err == nil || strings.Contains(err.Error(), teammatePoolTestPrivate) {
				t.Fatalf("candidate error = %v, want an error without store details", err)
			}
		})
	}
}

func TestACPTeammateVerificationUsesLiveTask(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, nil)
	task := f.bind(t)
	bound := f.loadBound(t, task)
	if err := f.reconciler.verifyACPTeammateTurn(f.ctx, task, bound, ""); err != nil {
		t.Fatal(err)
	}
	stripped := task.DeepCopy()
	stripped.ResourceVersion = ""
	stripTeammatePoolMetadata(stripped)
	f.reconciler.APIReader = fake.NewClientBuilder().WithScheme(f.reconciler.Scheme).WithObjects(stripped).Build()
	if err := f.reconciler.verifyACPTeammateTurn(f.ctx, task, bound, ""); !errors.Is(err, errACPTeammateUnverified) {
		t.Fatalf("stale Task verification error = %v, want refusal", err)
	}
}

func TestQueueACPTeammateTurnUsesDedicatedPool(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, nil)
	plan := f.loadBound(t, f.bind(t)).plan
	queued := f.queue(t)
	pools := f.pools(t)
	if len(pools) != 1 {
		t.Fatalf("RuntimePools = %d, want 1", len(pools))
	}
	pool := pools[0]
	if pool.Name != plan.PoolName || pool.Spec.TrustDomain.Identity != teammateRuntimePoolIdentityPrefix+teammatePoolTestUID ||
		pool.Spec.TrustDomain.Namespace != "default" || pool.Spec.ExecutionWorkspace != nil {
		t.Fatalf("dedicated pool = %s %+v", pool.Name, pool.Spec.TrustDomain)
	}
	if len(pool.OwnerReferences) != 1 || pool.OwnerReferences[0].UID != teammatePoolTestUID || pool.OwnerReferences[0].Controller != nil {
		t.Fatalf("dedicated pool owners = %+v", pool.OwnerReferences)
	}
	execution := queued.Status.Execution
	if execution == nil || execution.State != corev1alpha1.TaskExecutionStateQueued || execution.RuntimePoolName != pool.Name ||
		execution.RuntimePoolUID != string(pool.UID) {
		t.Fatalf("queued execution = %+v", execution)
	}

	attemptID, err := promptAttemptIDFromTask(queued)
	if err != nil {
		t.Fatal(err)
	}
	f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnRunning, attemptID
	again := f.queue(t)
	if again.Status.Execution == nil || again.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued || len(f.pools(t)) != 1 {
		t.Fatalf("repeated queue pass = %+v with %d pools", again.Status.Execution, len(f.pools(t)))
	}

	f.inbox.turn.AttemptID = "another-attempt"
	requireTeammatePoolFailure(t, f.queue(t), errACPTeammateUnverified.reason)
	attempt, err := f.reconciler.DurableControlStore.GetPromptAttempt(f.ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionFailed || attempt.TerminalReason != string(errACPTeammateUnverified.reason) {
		t.Fatalf("refused attempt = %s %q", attempt.ExecutionState, attempt.TerminalReason)
	}
	if len(f.inbox.mutated) != 0 {
		t.Fatalf("queueing changed the inbox: %v", f.inbox.mutated)
	}
}

func TestQueueACPTeammateTurnRechecksBeforePoolCreation(t *testing.T) {
	t.Parallel()
	t.Run("suspended", func(t *testing.T) {
		t.Parallel()
		f := newTeammatePoolFixture(t, nil)
		f.bind(t)
		f.inbox.claim.State = "Suspended"
		requireTeammatePoolFailure(t, f.queue(t), errACPTeammateUnverified.reason)
		if len(f.pools(t)) != 0 {
			t.Fatal("suspended turn created a RuntimePool")
		}
	})
	t.Run("not ready", func(t *testing.T) {
		t.Parallel()
		f := newTeammatePoolFixture(t, nil)
		f.bind(t)
		f.inbox.turn.State, f.inbox.turn.TaskUID = acpTeammateTurnClaimed, ""
		if queued := f.queue(t); queued.Status.Execution != nil || len(f.pools(t)) != 0 {
			t.Fatalf("waiting turn execution = %+v with %d pools", queued.Status.Execution, len(f.pools(t)))
		}
	})
	t.Run("metadata removed", func(t *testing.T) {
		t.Parallel()
		f := newTeammatePoolFixture(t, nil)
		task := f.bind(t)
		stripTeammatePoolMetadata(task)
		if err := f.reconciler.Update(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := f.reconciler.queueACPRuntimeTask(f.ctx, f.live(t), f.agent); !errors.Is(err, errACPTeammateUnverified) {
			t.Fatalf("queue error = %v, want refusal", err)
		}
		if _, err, handled := f.reconciler.ensureAgentExecutionBinding(f.ctx, f.live(t), f.agent); err != nil || !handled {
			t.Fatalf("binding recheck handled = %v, error = %v", handled, err)
		}
		requireTeammatePoolFailure(t, f.live(t), errACPTeammateUnverified.reason)
		if len(f.pools(t)) != 0 {
			t.Fatal("stripped turn created a RuntimePool")
		}
	})
	t.Run("pool has an ordinary trust domain", func(t *testing.T) {
		t.Parallel()
		f := newTeammatePoolFixture(t, nil)
		plan := f.loadBound(t, f.bind(t)).plan
		pool := teammatePoolTestPool(t, plan)
		pool.Spec.TrustDomain.Identity = "namespace:default"
		if err := f.reconciler.Create(f.ctx, pool); err != nil {
			t.Fatal(err)
		}
		requireTeammatePoolFailure(t, f.queue(t), acpInvalidRuntimeProfileReason)
	})
}

func TestQueueOrdinaryACPTaskKeepsSharedPool(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) { stripTeammatePoolMetadata(task) })
	f.reconciler.TeammateTurns = nil
	bound := f.loadBound(t, f.bind(t))
	if bound.body.Teammate != nil || strings.Contains(string(bound.snapshot.Body), `"teammate"`) {
		t.Fatal("ordinary snapshot carries Teammate data")
	}
	queued := f.queue(t)
	pools := f.pools(t)
	if len(pools) != 1 || pools[0].Spec.TrustDomain.Identity != "namespace:default" || len(pools[0].OwnerReferences) != 0 ||
		strings.HasPrefix(pools[0].Name, teammateRuntimePoolNamePrefix) {
		t.Fatalf("ordinary RuntimePools = %+v", pools)
	}
	if queued.Status.Execution == nil || queued.Status.Execution.RuntimePoolName != pools[0].Name || f.inbox.inspects != 0 {
		t.Fatalf("ordinary execution = %+v after %d inbox reads", queued.Status.Execution, f.inbox.inspects)
	}
	ready, err := f.dispatcher().admitReservableACPTeammateTurn(f.ctx, queued, "", store.ControllerEpochFence{})
	if err != nil || !ready {
		t.Fatalf("ordinary reservation admission = %v, %v", ready, err)
	}
}

func TestReserveACPTeammateTurnRechecksClaim(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, nil)
	f.bind(t)
	queued := f.queue(t)
	attemptID, err := promptAttemptIDFromTask(queued)
	if err != nil {
		t.Fatal(err)
	}
	fence, err := f.reconciler.ControllerEpochManager.CurrentFence(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := f.dispatcher()
	if ready, err := dispatcher.admitReservableACPTeammateTurn(f.ctx, queued, attemptID, fence); err != nil || !ready {
		t.Fatalf("verified reservation admission = %v, %v", ready, err)
	}

	f.inbox.err = errors.New(teammatePoolTestPrivate)
	if ready, err := dispatcher.admitReservableACPTeammateTurn(f.ctx, queued, attemptID, fence); ready || err == nil ||
		strings.Contains(err.Error(), teammatePoolTestPrivate) {
		t.Fatalf("unavailable store admission = %v, %v", ready, err)
	}
	f.inbox.err = nil

	f.inbox.turn.State, f.inbox.turn.TaskUID = acpTeammateTurnClaimed, ""
	if ready, err := dispatcher.admitReservableACPTeammateTurn(f.ctx, queued, attemptID, fence); err != nil || ready {
		t.Fatalf("waiting reservation admission = %v, %v", ready, err)
	}
	f.inbox.turn.State, f.inbox.turn.TaskUID = acpTeammateTurnBound, string(queued.UID)

	f.inbox.claim.State = "Suspended"
	if ready, err := dispatcher.admitReservableACPTeammateTurn(f.ctx, queued, attemptID, fence); err != nil || ready {
		t.Fatalf("suspended reservation admission = %v, %v", ready, err)
	}
	if f.inbox.turn.Outcome != acpTeammateOutcomeCancelled || len(f.inbox.mutated) != 1 {
		t.Fatalf("unexpected settlement: %v", f.inbox.mutated)
	}
	requireTeammatePoolFailure(t, f.live(t), errACPTeammateUnverified.reason)
}

func TestRecoveredValidationRequiresOriginalTeammatePool(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, nil)
	f.bind(t)
	queued := f.queue(t)
	pools := f.pools(t)
	if len(pools) != 1 {
		t.Fatalf("RuntimePools = %d, want 1", len(pools))
	}
	dispatcher := f.dispatcher()
	stripTeammatePoolMetadata(queued)
	if err := dispatcher.requireRecoveredValidationPool(f.ctx, queued, queued.UID, &pools[0]); err != nil {
		t.Fatalf("original dedicated pool: %v", err)
	}
	for _, identity := range []string{"namespace:default", teammateRuntimePoolIdentityPrefix + teammatePoolTestOther} {
		foreign := pools[0].DeepCopy()
		foreign.Spec.TrustDomain.Identity = identity
		if err := dispatcher.requireRecoveredValidationPool(f.ctx, queued, queued.UID, foreign); !errors.Is(err, store.ErrConflict) {
			t.Errorf("pool with trust identity %q error = %v, want conflict", identity, err)
		}
	}
	if err := dispatcher.requireRecoveredValidationPool(f.ctx, queued, queued.UID, nil); !errors.Is(err, store.ErrConflict) {
		t.Errorf("missing pool error = %v, want conflict", err)
	}
}
