package tools

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

const budgetUnitParentUID = apitypes.UID("budget-parent-uid")

var budgetUnitParentKey = client.ObjectKey{Namespace: defaultNamespace, Name: parentTaskName}

type budgetUnitPatchHook func(ctx context.Context, c client.Client, task *corev1alpha1.Task, attempt int32, apply func() error) error

type budgetUnit struct {
	backend client.WithWatch
	tool    *DelegateTaskTool
	toolCtx *ToolContext
	dc      *delegationContext
	child   *corev1alpha1.Task
	hook    budgetUnitPatchHook
	patches atomic.Int32
}

func budgetUnitLimits(tasks, turns int32) *corev1alpha1.DelegationBudget {
	return &corev1alpha1.DelegationBudget{MaxChildTasks: tasks, MaxChildTurns: turns}
}

func budgetUnitUsage(tasks, turns int32) *corev1alpha1.DelegationUsage {
	return &corev1alpha1.DelegationUsage{ChildTasks: tasks, ChildTurns: turns}
}

func newBudgetUnit(t *testing.T, limits *corev1alpha1.DelegationBudget, usage *corev1alpha1.DelegationUsage) *budgetUnit {
	t.Helper()
	target := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: testResearcherAgentName, Namespace: defaultNamespace, UID: "budget-target-uid"},
		Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex}},
	}
	coordinator := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: testCoordinatorTaskName, Namespace: defaultNamespace, UID: "budget-coordinator-uid"},
		Spec: corev1alpha1.AgentSpec{
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex},
			Coordination: &corev1alpha1.CoordinationConfig{
				Enabled:       true,
				AllowedAgents: []corev1alpha1.AllowedAgent{{Name: testResearcherAgentName}},
			},
		},
	}
	parent := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: parentTaskName, Namespace: defaultNamespace, UID: budgetUnitParentUID},
		Spec: corev1alpha1.TaskSpec{
			Type:             corev1alpha1.TaskTypeAgent,
			AgentRef:         &corev1alpha1.AgentReference{Name: testCoordinatorTaskName},
			Prompt:           "coordinate",
			DelegationBudget: limits,
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, DelegationUsage: usage},
	}
	backend, ok := newFakeClient(target, coordinator, parent).(client.WithWatch)
	if !ok {
		t.Fatal("fake client does not support interception")
	}
	u := &budgetUnit{backend: backend}
	unexpected := func(operation string) error {
		t.Errorf("reservation issued an unexpected %s", operation)
		return errors.New("unexpected write")
	}
	c := interceptor.NewClient(backend, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return unexpected("create")
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return unexpected("update")
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return unexpected("metadata or spec patch")
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return unexpected("delete")
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return unexpected("subresource update")
		},
		SubResourcePatch: func(ctx context.Context, w client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			task, isTask := obj.(*corev1alpha1.Task)
			if !isTask || name != "status" || client.ObjectKeyFromObject(obj) != budgetUnitParentKey {
				return unexpected("subresource patch outside the parent Task status")
			}
			attempt := u.patches.Add(1)
			apply := func() error { return w.SubResource(name).Patch(ctx, obj, patch, opts...) }
			if u.hook == nil {
				return apply()
			}
			return u.hook(ctx, w, task, attempt, apply)
		},
	})
	u.tool = &DelegateTaskTool{k8sClient: c, brokeredTransactionExchange: &BrokeredDelegateTaskTransactionExchangeConfig{}}
	u.toolCtx = &ToolContext{
		Client: c, PolicyReader: c, Brokered: true, Namespace: defaultNamespace,
		TaskID: parentTaskName, TaskUID: string(budgetUnitParentUID),
		AgentName: coordinator.Name, AgentUID: string(coordinator.UID),
		SessionID: testSessionID, OperationID: "budget-operation",
	}
	u.dc = &delegationContext{
		args:        DelegateTaskArgs{Agent: target.Name, Prompt: "research"},
		parentName:  parentTaskName,
		namespace:   defaultNamespace,
		agentNS:     defaultNamespace,
		parentTask:  u.liveParent(t),
		targetAgent: target.DeepCopy(),
	}
	u.child = &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: parentTaskName + "-child-",
			Namespace:    defaultNamespace,
			Annotations: map[string]string{
				labels.AnnotationParentTaskName:      parentTaskName,
				labels.AnnotationParentTaskUID:       string(budgetUnitParentUID),
				labels.AnnotationParentTaskNamespace: defaultNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1alpha1.GroupVersion.String(), Kind: taskKindString,
				Name: parentTaskName, UID: budgetUnitParentUID, Controller: new(true),
			}},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:             corev1alpha1.TaskTypeAgent,
			AgentRef:         &corev1alpha1.AgentReference{Name: target.Name},
			Prompt:           "research",
			AgentRuntime:     &corev1alpha1.AgentRuntimeSpec{},
			DelegationBudget: budgetUnitLimits(0, 0),
		},
	}
	u.requestTurns(10)
	return u
}

func (u *budgetUnit) requestTurns(turns int32) {
	u.dc.args.MaxTurns = new(turns)
	u.child.Spec.AgentRuntime.MaxTurns = new(turns)
}

func (u *budgetUnit) reserveWith(dc *delegationContext, child *corev1alpha1.Task) error {
	return u.tool.reserveDelegationBudget(WithToolContext(context.Background(), u.toolCtx), dc, child)
}

func (u *budgetUnit) reserve() error {
	return u.reserveWith(u.dc, u.child)
}

func (u *budgetUnit) liveParent(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	live := &corev1alpha1.Task{}
	if err := u.backend.Get(context.Background(), budgetUnitParentKey, live); err != nil {
		t.Fatal(err)
	}
	return live
}

func (u *budgetUnit) requireUsage(t *testing.T, want *corev1alpha1.DelegationUsage) {
	t.Helper()
	got := u.liveParent(t).Status.DelegationUsage
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("delegation usage = %+v, want %+v", got, want)
	}
}

func (u *budgetUnit) requirePatches(t *testing.T, want int32) {
	t.Helper()
	if got := u.patches.Load(); got != want {
		t.Fatalf("status patches = %d, want %d", got, want)
	}
}

func (u *budgetUnit) requireRefusedBeforePatch(t *testing.T, want *corev1alpha1.DelegationUsage) {
	t.Helper()
	if err := u.reserve(); err == nil {
		t.Fatal("reservation succeeded, want it refused")
	}
	u.requirePatches(t, 0)
	u.requireUsage(t, want)
}

func budgetUnitChangeParent(ctx context.Context, c client.Client, change func(*corev1alpha1.Task)) error {
	live := &corev1alpha1.Task{}
	if err := c.Get(ctx, budgetUnitParentKey, live); err != nil {
		return err
	}
	change(live)
	status := live.Status.DeepCopy()
	if err := c.Update(ctx, live); err != nil {
		return err
	}
	live.Status = *status
	return c.Status().Update(ctx, live)
}

func budgetUnitReplaceParent(ctx context.Context, c client.Client) error {
	live := &corev1alpha1.Task{}
	if err := c.Get(ctx, budgetUnitParentKey, live); err != nil {
		return err
	}
	replacement := live.DeepCopy()
	if err := c.Delete(ctx, live); err != nil {
		return err
	}
	replacement.UID = "replacement-parent-uid"
	replacement.ResourceVersion = ""
	status := replacement.Status.DeepCopy()
	if err := c.Create(ctx, replacement); err != nil {
		return err
	}
	replacement.Status = *status
	return c.Status().Update(ctx, replacement)
}

func budgetUnitConflict() error {
	return apierrors.NewConflict(corev1alpha1.GroupVersion.WithResource("tasks").GroupResource(), parentTaskName, errors.New("concurrent status writer"))
}

func TestReserveDelegationBudgetAbsentIsANoOp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*budgetUnit)
	}{
		{"brokered agent child", func(*budgetUnit) {}},
		{"no tool context", func(u *budgetUnit) { u.toolCtx = nil }},
		{"nonbrokered", func(u *budgetUnit) { u.toolCtx.Brokered = false }},
		{"native ai child", func(u *budgetUnit) {
			u.dc.targetAgent.Spec.Runtime = nil
			u.child.Spec.Type = corev1alpha1.TaskTypeAI
			u.child.Spec.AgentRuntime = nil
		}},
		{"unset turns and auto retry", func(u *budgetUnit) {
			u.dc.args.MaxTurns = nil
			u.child.Spec.AgentRuntime.MaxTurns = nil
			u.dc.args.AutoRetry = true
			u.child.Annotations[labels.AnnotationAutoRetry] = trueStr
		}},
		{"no parent task", func(u *budgetUnit) {
			u.toolCtx = nil
			u.dc.parentName = ""
			u.dc.parentTask = &corev1alpha1.Task{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, nil, nil)
			u.child.Spec.DelegationBudget = nil
			tc.change(u)
			if err := u.reserve(); err != nil {
				t.Fatalf("reservation without a budget = %v, want no-op", err)
			}
			u.requirePatches(t, 0)
			u.requireUsage(t, nil)
			if u.child.Spec.DelegationBudget != nil {
				t.Fatalf("child budget = %+v, want it left absent", u.child.Spec.DelegationBudget)
			}
		})
	}
}

func TestReserveDelegationBudgetZeroPairProhibitsDelegation(t *testing.T) {
	u := newBudgetUnit(t, budgetUnitLimits(0, 0), nil)
	u.requestTurns(1)
	u.requireRefusedBeforePatch(t, nil)
}

func TestReserveDelegationBudgetRejectsInvalidLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits *corev1alpha1.DelegationBudget
	}{
		{"zero tasks", budgetUnitLimits(0, 10)},
		{"zero turns", budgetUnitLimits(10, 0)},
		{"negative tasks", budgetUnitLimits(-1, 10)},
		{"negative turns", budgetUnitLimits(1, -10)},
		{"negative pair", budgetUnitLimits(-1, -1)},
		{"too many tasks", budgetUnitLimits(129, 1000)},
		{"too many turns", budgetUnitLimits(128, 128001)},
		{"fewer turns than tasks", budgetUnitLimits(10, 9)},
		{"largest integers", budgetUnitLimits(math.MaxInt32, math.MaxInt32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, tc.limits, nil)
			u.requestTurns(1)
			u.requireRefusedBeforePatch(t, nil)
		})
	}
}

func TestReserveDelegationBudgetRequiresBrokeredDelegation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*budgetUnit)
	}{
		{"no tool context", func(u *budgetUnit) { u.toolCtx = nil }},
		{"nonbrokered", func(u *budgetUnit) { u.toolCtx.Brokered = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
			tc.change(u)
			u.requireRefusedBeforePatch(t, nil)
		})
	}
}

func TestReserveDelegationBudgetRequiresExplicitTurns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		turns *int32
	}{
		{"missing", nil},
		{"zero", new(int32(0))},
		{"negative", new(int32(-1))},
		{"above the limit", new(int32(1001))},
		{"largest integer", new(int32(math.MaxInt32))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(128, 128000), nil)
			u.dc.targetAgent.Spec.Runtime.DefaultMaxTurns = new(int32(10))
			u.dc.args.MaxTurns = tc.turns
			u.child.Spec.AgentRuntime.MaxTurns = tc.turns
			u.requireRefusedBeforePatch(t, nil)
		})
	}
	t.Run("missing runtime settings", func(t *testing.T) {
		u := newBudgetUnit(t, budgetUnitLimits(128, 128000), nil)
		u.dc.args.MaxTurns = nil
		u.child.Spec.AgentRuntime = nil
		u.requireRefusedBeforePatch(t, nil)
	})
}

func TestReserveDelegationBudgetRejectsUnsupportedChildren(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*budgetUnit)
	}{
		{"native ai child", func(u *budgetUnit) {
			u.dc.targetAgent.Spec.Runtime = nil
			u.child.Spec.Type = corev1alpha1.TaskTypeAI
		}},
		{"container child", func(u *budgetUnit) { u.child.Spec.Type = corev1alpha1.TaskTypeContainer }},
		{"runtimeRef target", func(u *budgetUnit) {
			u.dc.targetAgent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{
				RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "external-runtime"},
			}
		}},
		{"autonomous target", func(u *budgetUnit) {
			u.dc.targetAgent.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true, Autonomous: true}
		}},
		{"scheduled child", func(u *budgetUnit) { u.child.Spec.Schedule = "0 * * * *" }},
		{"auto retry", func(u *budgetUnit) {
			u.dc.args.AutoRetry = true
			u.child.Annotations[labels.AnnotationAutoRetry] = trueStr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
			tc.change(u)
			u.requireRefusedBeforePatch(t, nil)
		})
	}
}

func TestReserveDelegationBudgetNeverAdmitsAChildThatCanDelegate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits *corev1alpha1.DelegationBudget
	}{
		{"missing pair", nil},
		{"positive pair", budgetUnitLimits(1, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
			u.child.Spec.DelegationBudget = tc.limits
			if err := u.reserve(); err != nil {
				u.requirePatches(t, 0)
				u.requireUsage(t, nil)
				return
			}
			if got := u.child.Spec.DelegationBudget; got == nil || *got != *budgetUnitLimits(0, 0) {
				t.Fatalf("admitted child budget = %+v, want the zero pair", got)
			}
			u.requireUsage(t, budgetUnitUsage(1, 10))
		})
	}
}

func TestReserveDelegationBudgetRequiresTheLiveRunningParent(t *testing.T) {
	phase := func(value corev1alpha1.TaskPhase) func(context.Context, client.Client) error {
		return func(ctx context.Context, c client.Client) error {
			return budgetUnitChangeParent(ctx, c, func(task *corev1alpha1.Task) { task.Status.Phase = value })
		}
	}
	change := func(mutate func(*corev1alpha1.Task)) func(context.Context, client.Client) error {
		return func(ctx context.Context, c client.Client) error { return budgetUnitChangeParent(ctx, c, mutate) }
	}
	for _, tc := range []struct {
		name    string
		prepare func(context.Context, client.Client) error
		refresh bool
	}{
		{"unset phase", phase(""), true},
		{"pending", phase(corev1alpha1.TaskPhasePending), true},
		{"finalizing", phase(corev1alpha1.TaskPhaseFinalizing), true},
		{"succeeded", phase(corev1alpha1.TaskPhaseSucceeded), true},
		{"failed", phase(corev1alpha1.TaskPhaseFailed), true},
		{"scheduled", phase(corev1alpha1.TaskPhaseScheduled), true},
		{"cancelled", phase(corev1alpha1.TaskPhaseCancelled), true},
		{"cancel requested", change(func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{labels.AnnotationCancelRequested: "cancelled by alice"}
		}), true},
		{"deleting", func(ctx context.Context, c client.Client) error {
			if err := budgetUnitChangeParent(ctx, c, func(task *corev1alpha1.Task) {
				task.Finalizers = []string{"orka.ai/budget-test"}
			}); err != nil {
				return err
			}
			live := &corev1alpha1.Task{}
			if err := c.Get(ctx, budgetUnitParentKey, live); err != nil {
				return err
			}
			return c.Delete(ctx, live)
		}, true},
		{"native ai parent", change(func(task *corev1alpha1.Task) { task.Spec.Type = corev1alpha1.TaskTypeAI }), true},
		{"scheduled parent", change(func(task *corev1alpha1.Task) { task.Spec.Schedule = "0 * * * *" }), true},
		{"replaced", budgetUnitReplaceParent, false},
		{"budget removed", change(func(task *corev1alpha1.Task) { task.Spec.DelegationBudget = nil }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, refreshed := range []bool{false, true} {
				if refreshed && !tc.refresh {
					continue
				}
				u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
				if err := tc.prepare(context.Background(), u.backend); err != nil {
					t.Fatal(err)
				}
				if refreshed {
					u.dc.parentTask = u.liveParent(t)
				}
				u.requireRefusedBeforePatch(t, nil)
			}
		})
	}

	t.Run("gone", func(t *testing.T) {
		u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
		if err := u.backend.Delete(context.Background(), u.liveParent(t)); err != nil {
			t.Fatal(err)
		}
		if err := u.reserve(); err == nil {
			t.Fatal("reservation for a deleted parent succeeded")
		}
		u.requirePatches(t, 0)
	})

	t.Run("cached client is behind the policy reader", func(t *testing.T) {
		u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
		cancelled := u.liveParent(t)
		cancelled.ResourceVersion = ""
		cancelled.Status.Phase = corev1alpha1.TaskPhaseCancelled
		u.toolCtx.PolicyReader = newFakeClient(cancelled, u.dc.targetAgent.DeepCopy())
		u.requireRefusedBeforePatch(t, nil)
	})

	t.Run("live read fails", func(t *testing.T) {
		u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
		u.toolCtx.PolicyReader = newFakeClientWithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("apiserver unavailable")
			},
		})
		u.requireRefusedBeforePatch(t, nil)
	})
}

func TestReserveDelegationBudgetChargesMonotonically(t *testing.T) {
	u := newBudgetUnit(t, budgetUnitLimits(4, 1020), nil)
	for i, step := range []struct {
		turns  int32
		refuse bool
		want   *corev1alpha1.DelegationUsage
	}{
		{turns: 1, want: budgetUnitUsage(1, 1)},
		{turns: 1000, want: budgetUnitUsage(2, 1001)},
		{turns: 20, refuse: true, want: budgetUnitUsage(2, 1001)},
		{turns: 7, want: budgetUnitUsage(3, 1008)},
		{turns: 12, want: budgetUnitUsage(4, 1020)},
		{turns: 1, refuse: true, want: budgetUnitUsage(4, 1020)},
	} {
		u.requestTurns(step.turns)
		before := u.patches.Load()
		err := u.reserve()
		if (err != nil) != step.refuse {
			t.Fatalf("step %d: reservation error = %v, want refused = %t", i, err, step.refuse)
		}
		wantPatches := before + 1
		if step.refuse {
			wantPatches = before
		}
		u.requirePatches(t, wantPatches)
		u.requireUsage(t, step.want)
	}
	if got := u.liveParent(t); got.UID != budgetUnitParentUID || got.Status.Phase != corev1alpha1.TaskPhaseRunning ||
		got.Spec.DelegationBudget == nil || *got.Spec.DelegationBudget != *budgetUnitLimits(4, 1020) {
		t.Fatalf("reservations changed the parent beyond its usage: %+v", got)
	}
}

func TestReserveDelegationBudgetExhaustsEachLimitExactly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits *corev1alpha1.DelegationBudget
		usage  *corev1alpha1.DelegationUsage
		turns  int32
		want   *corev1alpha1.DelegationUsage
	}{
		{"smallest budget", budgetUnitLimits(1, 1), nil, 1, budgetUnitUsage(1, 1)},
		{"largest budget", budgetUnitLimits(128, 128000), budgetUnitUsage(127, 127000), 1000, budgetUnitUsage(128, 128000)},
		{"last task", budgetUnitLimits(2, 100), budgetUnitUsage(1, 10), 10, budgetUnitUsage(2, 20)},
		{"last turns", budgetUnitLimits(5, 20), budgetUnitUsage(1, 10), 10, budgetUnitUsage(2, 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, tc.limits, tc.usage)
			u.requestTurns(tc.turns)
			if err := u.reserve(); err != nil {
				t.Fatalf("reservation reaching the limit = %v", err)
			}
			u.requireUsage(t, tc.want)
			u.requestTurns(1)
			if err := u.reserve(); err == nil {
				t.Fatal("reservation past the limit succeeded")
			}
			u.requirePatches(t, 1)
			u.requireUsage(t, tc.want)
		})
	}
}

func TestReserveDelegationBudgetRejectsCorruptOrOverflowingUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage *corev1alpha1.DelegationUsage
	}{
		{"negative tasks", budgetUnitUsage(-1, 10)},
		{"negative turns", budgetUnitUsage(1, -10)},
		{"tasks above the limit", budgetUnitUsage(129, 1000)},
		{"turns above the limit", budgetUnitUsage(1, 128001)},
		{"tasks would overflow", budgetUnitUsage(math.MaxInt32, 1000)},
		{"turns would overflow", budgetUnitUsage(1, math.MaxInt32)},
		{"both would overflow", budgetUnitUsage(math.MaxInt32, math.MaxInt32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(128, 128000), tc.usage)
			u.requestTurns(1000)
			u.requireRefusedBeforePatch(t, tc.usage)
		})
	}
}

func TestReserveDelegationBudgetVerifiesTheResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(*corev1alpha1.Task)
	}{
		{"usage dropped", func(task *corev1alpha1.Task) { task.Status.DelegationUsage = nil }},
		{"usage unchanged", func(task *corev1alpha1.Task) { task.Status.DelegationUsage = budgetUnitUsage(1, 10) }},
		{"tasks short", func(task *corev1alpha1.Task) { task.Status.DelegationUsage = budgetUnitUsage(1, 20) }},
		{"turns short", func(task *corev1alpha1.Task) { task.Status.DelegationUsage = budgetUnitUsage(2, 19) }},
		{"usage inflated", func(task *corev1alpha1.Task) { task.Status.DelegationUsage = budgetUnitUsage(3, 30) }},
		{"another parent", func(task *corev1alpha1.Task) { task.UID = "another-parent-uid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(5, 100), budgetUnitUsage(1, 10))
			u.hook = func(_ context.Context, _ client.Client, task *corev1alpha1.Task, _ int32, apply func() error) error {
				if err := apply(); err != nil {
					return err
				}
				tc.corrupt(task)
				return nil
			}
			if err := u.reserve(); err == nil {
				t.Fatal("reservation accepted a response that does not confirm its charge")
			}
			u.requirePatches(t, 1)
			u.requireUsage(t, budgetUnitUsage(2, 20))
		})
	}
}

func TestReserveDelegationBudgetRechargesFromLiveUsageAfterAConflict(t *testing.T) {
	u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
	u.hook = func(ctx context.Context, c client.Client, _ *corev1alpha1.Task, attempt int32, apply func() error) error {
		if attempt == 1 {
			if err := budgetUnitChangeParent(ctx, c, func(task *corev1alpha1.Task) {
				task.Status.DelegationUsage = budgetUnitUsage(2, 30)
				task.Status.Message = "written concurrently"
			}); err != nil {
				return err
			}
		}
		return apply()
	}
	if err := u.reserve(); err != nil {
		t.Fatalf("reservation after one conflict = %v", err)
	}
	u.requirePatches(t, 2)
	u.requireUsage(t, budgetUnitUsage(3, 40))
	if got := u.liveParent(t).Status.Message; got != "written concurrently" {
		t.Fatalf("status message = %q, want the concurrent write preserved", got)
	}
}

func TestReserveDelegationBudgetRevalidatesAfterAConflict(t *testing.T) {
	change := func(mutate func(*corev1alpha1.Task)) func(context.Context, client.Client) error {
		return func(ctx context.Context, c client.Client) error { return budgetUnitChangeParent(ctx, c, mutate) }
	}
	for _, tc := range []struct {
		name    string
		compete func(context.Context, client.Client) error
		want    *corev1alpha1.DelegationUsage
	}{
		{"tasks exhausted", change(func(task *corev1alpha1.Task) {
			task.Status.DelegationUsage = budgetUnitUsage(5, 50)
		}), budgetUnitUsage(5, 50)},
		{"turns exhausted", change(func(task *corev1alpha1.Task) {
			task.Status.DelegationUsage = budgetUnitUsage(1, 91)
		}), budgetUnitUsage(1, 91)},
		{"cancelled", change(func(task *corev1alpha1.Task) {
			task.Status.Phase = corev1alpha1.TaskPhaseCancelled
		}), nil},
		{"cancel requested", change(func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{labels.AnnotationCancelRequested: "cancelled by alice"}
		}), nil},
		{"succeeded", change(func(task *corev1alpha1.Task) {
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
		}), nil},
		{"replaced", budgetUnitReplaceParent, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
			u.hook = func(ctx context.Context, c client.Client, _ *corev1alpha1.Task, attempt int32, apply func() error) error {
				if attempt == 1 {
					if err := tc.compete(ctx, c); err != nil {
						return err
					}
				}
				return apply()
			}
			if err := u.reserve(); err == nil {
				t.Fatal("reservation succeeded against a parent that no longer allows it")
			}
			u.requirePatches(t, 1)
			u.requireUsage(t, tc.want)
		})
	}
}

func TestReserveDelegationBudgetStopsUnderPersistentContention(t *testing.T) {
	u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
	u.hook = func(context.Context, client.Client, *corev1alpha1.Task, int32, func() error) error {
		return budgetUnitConflict()
	}
	if err := u.reserve(); err == nil {
		t.Fatal("reservation succeeded without recording its charge")
	}
	if got := u.patches.Load(); got < 2 {
		t.Fatalf("status patches = %d, want conflicts retried", got)
	}
	u.requireUsage(t, nil)
}

func TestReserveDelegationBudgetConcurrentReservationsNeverOverspend(t *testing.T) {
	u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		dc := *u.dc
		dc.parentTask = u.dc.parentTask.DeepCopy()
		dc.targetAgent = u.dc.targetAgent.DeepCopy()
		child := u.child.DeepCopy()
		wg.Go(func() {
			if u.reserveWith(&dc, child) == nil {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	got := admitted.Load()
	if got < 1 || got > 5 {
		t.Fatalf("admitted reservations = %d, want between 1 and 5", got)
	}
	u.requireUsage(t, budgetUnitUsage(got, got*10))
}

func TestReserveDelegationBudgetStopsOnAmbiguousOutcomes(t *testing.T) {
	resource := corev1alpha1.GroupVersion.WithResource("tasks").GroupResource()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline exceeded", context.DeadlineExceeded},
		{"connection reset", errors.New("connection reset by peer")},
		{"server timeout", apierrors.NewServerTimeout(resource, "patch", 1)},
		{"request timeout", apierrors.NewTimeoutError("request timed out", 1)},
		{"internal error", apierrors.NewInternalError(errors.New("storage unavailable"))},
	} {
		for _, committed := range []bool{true, false} {
			name := tc.name + " before commit"
			first, second := (*corev1alpha1.DelegationUsage)(nil), budgetUnitUsage(1, 10)
			if committed {
				name = tc.name + " after commit"
				first, second = budgetUnitUsage(1, 10), budgetUnitUsage(2, 20)
			}
			t.Run(name, func(t *testing.T) {
				u := newBudgetUnit(t, budgetUnitLimits(5, 100), nil)
				u.hook = func(_ context.Context, _ client.Client, _ *corev1alpha1.Task, attempt int32, apply func() error) error {
					if attempt > 1 {
						return apply()
					}
					if committed {
						if err := apply(); err != nil {
							t.Errorf("commit the ambiguous charge: %v", err)
						}
					}
					return tc.err
				}
				if err := u.reserve(); err == nil {
					t.Fatal("reservation continued after an unknown outcome")
				}
				u.requirePatches(t, 1)
				u.requireUsage(t, first)
				if err := u.reserve(); err != nil {
					t.Fatalf("later reservation = %v", err)
				}
				u.requirePatches(t, 2)
				u.requireUsage(t, second)
			})
		}
	}
}
