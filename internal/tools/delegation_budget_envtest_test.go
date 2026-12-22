// Copyright (c) 2026. MIT License - see LICENSE file for details.

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

const (
	delegationBudgetNamespace       = "delegation-budget"
	delegationBudgetCoordinator     = "budget-coordinator"
	delegationBudgetLeaf            = "budget-leaf"
	delegationBudgetNativeLeaf      = "budget-native-leaf"
	delegationBudgetAutonomousLeaf  = "budget-autonomous-leaf"
	delegationBudgetConflictRetries = 100
)

type delegationBudgetEnvironment struct {
	client client.WithWatch
	leaf   *corev1alpha1.Agent
}

func TestDelegationBudgetAPIServer(t *testing.T) {
	env := startDelegationBudgetEnvironment(t)
	t.Run("spec validation", env.testSpecValidation)
	t.Run("spec immutability", env.testSpecImmutability)
	t.Run("usage validation", env.testUsageValidation)
	t.Run("usage survives status removal", env.testUsageSurvivesStatusRemoval)
	t.Run("usage is written only through status", env.testUsageRequiresStatusSubresource)
	t.Run("concurrent reservations", env.testConcurrentReservations)
	t.Run("concurrent delegations", env.testConcurrentDelegations)
	t.Run("conflicting reservation is recounted", env.testConflictingReservation)
	t.Run("faults never refund or overspend", env.testFaultsKeepTheCharge)
	t.Run("live parent is required", env.testLiveParentRequired)
	t.Run("zero budget prohibits delegation", env.testZeroBudget)
	t.Run("absent budget is unchanged", env.testAbsentBudget)
	t.Run("unsupported delegations are not charged", env.testUnsupportedDelegations)
}

func startDelegationBudgetEnvironment(t *testing.T) *delegationBudgetEnvironment {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run delegation budgets against an API server")
	}
	bases := filepath.Join("..", "..", "config", "crd", "bases")
	environment := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(bases, "core.orka.ai_tasks.yaml"),
			filepath.Join(bases, "core.orka.ai_agents.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	direct, err := client.NewWithWatch(config, client.Options{Scheme: newTestScheme()})
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, direct.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: delegationBudgetNamespace}}))

	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	agent := func(name string) *corev1alpha1.Agent {
		return &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: delegationBudgetNamespace},
			Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: &contract,
			}},
		}
	}
	coordinator := agent(delegationBudgetCoordinator)
	coordinator.Spec.Coordination = &corev1alpha1.CoordinationConfig{
		Enabled: true, MaxDepth: 3,
		AllowedAgents: []corev1alpha1.AllowedAgent{
			{Name: delegationBudgetLeaf}, {Name: delegationBudgetNativeLeaf}, {Name: delegationBudgetAutonomousLeaf},
		},
	}
	leaf := agent(delegationBudgetLeaf)
	native := agent(delegationBudgetNativeLeaf)
	native.Spec.Runtime = nil
	autonomous := agent(delegationBudgetAutonomousLeaf)
	autonomous.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true, Autonomous: true, MaxDepth: 3}
	for _, object := range []*corev1alpha1.Agent{coordinator, leaf, native, autonomous} {
		require.NoError(t, direct.Create(ctx, object))
	}
	return &delegationBudgetEnvironment{client: direct, leaf: leaf}
}

func envtestDelegationBudget(tasks, turns int32) *corev1alpha1.DelegationBudget {
	return &corev1alpha1.DelegationBudget{MaxChildTasks: tasks, MaxChildTurns: turns}
}

func envtestDelegationUsage(tasks, turns int32) *corev1alpha1.DelegationUsage {
	return &corev1alpha1.DelegationUsage{ChildTasks: tasks, ChildTurns: turns}
}

func delegationBudgetTask(budget *corev1alpha1.DelegationBudget) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "budget-", Namespace: delegationBudgetNamespace},
		Spec: corev1alpha1.TaskSpec{
			Type:             corev1alpha1.TaskTypeAgent,
			AgentRef:         &corev1alpha1.AgentReference{Name: delegationBudgetCoordinator},
			Prompt:           "Coordinate the inspection",
			DelegationBudget: budget,
		},
	}
}

func requireDelegationRejected(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.True(t, apierrors.IsInvalid(err), "want an Invalid response, got %v", err)
	require.Contains(t, strings.ToLower(err.Error()), "delegation")
}

func (e *delegationBudgetEnvironment) live(t *testing.T, task *corev1alpha1.Task) *corev1alpha1.Task {
	t.Helper()
	live := &corev1alpha1.Task{}
	require.NoError(t, e.client.Get(t.Context(), client.ObjectKeyFromObject(task), live))
	return live
}

func (e *delegationBudgetEnvironment) setStatus(t *testing.T, task *corev1alpha1.Task, mutate func(*corev1alpha1.TaskStatus)) error {
	t.Helper()
	live := e.live(t, task)
	mutate(&live.Status)
	return e.client.Status().Update(t.Context(), live)
}

func (e *delegationBudgetEnvironment) runningParent(t *testing.T, budget *corev1alpha1.DelegationBudget) *corev1alpha1.Task {
	t.Helper()
	parent := delegationBudgetTask(budget)
	require.NoError(t, e.client.Create(t.Context(), parent))
	require.NoError(t, e.setStatus(t, parent, func(status *corev1alpha1.TaskStatus) {
		status.Phase = corev1alpha1.TaskPhaseRunning
	}))
	return e.live(t, parent)
}

func (e *delegationBudgetEnvironment) children(t *testing.T, parent *corev1alpha1.Task) []corev1alpha1.Task {
	t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, e.client.List(t.Context(), tasks, client.InNamespace(parent.Namespace),
		client.MatchingLabels{labels.LabelParentTask: labels.SelectorValue(parent.Name)}))
	return tasks.Items
}

func delegationBudgetContext(ctx context.Context, c client.Client, parent *corev1alpha1.Task, operation string) context.Context {
	return WithToolContext(ctx, &ToolContext{
		Client: c, PolicyReader: c, Brokered: true, TaskProvenanceProtected: true,
		Namespace: parent.Namespace, TaskID: parent.Name, TaskUID: string(parent.UID),
		AgentName: delegationBudgetCoordinator, SessionID: "delegation-budget-session", OperationID: operation,
	})
}

func (e *delegationBudgetEnvironment) reserve(ctx context.Context, c client.Client, parent *corev1alpha1.Task, turns int32) error {
	tool, err := NewBrokeredDelegateTaskTool(c, BrokeredDelegateTaskTransactionExchangeConfig{})
	if err != nil {
		return err
	}
	ctx = delegationBudgetContext(ctx, c, parent, "reserve")
	dc := &delegationContext{
		args:       DelegateTaskArgs{Agent: e.leaf.Name, Prompt: "Inspect one component", MaxTurns: &turns},
		parentName: parent.Name, namespace: parent.Namespace, agentNS: e.leaf.Namespace,
		parentTask: parent.DeepCopy(), targetAgent: e.leaf.DeepCopy(),
	}
	child, err := tool.buildDelegatedTask(ctx, dc)
	if err != nil {
		return err
	}
	child.Spec.DelegationBudget = envtestDelegationBudget(0, 0)
	return tool.reserveDelegationBudget(ctx, dc, child)
}

func delegateWithBudget(ctx context.Context, c client.Client, parent *corev1alpha1.Task, operation, args string) error {
	tool, err := NewBrokeredDelegateTaskTool(c, BrokeredDelegateTaskTransactionExchangeConfig{})
	if err != nil {
		return err
	}
	_, err = tool.Execute(delegationBudgetContext(ctx, c, parent, operation), json.RawMessage(args))
	return err
}

func delegationBudgetArgs(agent string, turns int32) string {
	return fmt.Sprintf(`{"agent":%q,"prompt":"Inspect one component","maxTurns":%d}`, agent, turns)
}

func raceDelegations(workers int, attempt func(worker int) error) []bool {
	accepted := make([]bool, workers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			<-start
			for range delegationBudgetConflictRetries {
				err := attempt(worker)
				accepted[worker] = err == nil
				if !apierrors.IsConflict(err) {
					return
				}
			}
		})
	}
	close(start)
	group.Wait()
	return accepted
}

func (e *delegationBudgetEnvironment) testSpecValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tasks, turns int32
		valid        bool
	}{
		{"zero pair", 0, 0, true},
		{"smallest", 1, 1, true},
		{"largest", 128, 128000, true},
		{"zero turns", 1, 0, false},
		{"zero tasks", 0, 1, false},
		{"negative pair", -1, -1, false},
		{"fewer turns than tasks", 2, 1, false},
		{"too many tasks", 129, 129, false},
		{"too many turns", 1, 128001, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := delegationBudgetTask(envtestDelegationBudget(tc.tasks, tc.turns))
			err := e.client.Create(t.Context(), task)
			if !tc.valid {
				requireDelegationRejected(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, envtestDelegationBudget(tc.tasks, tc.turns), e.live(t, task).Spec.DelegationBudget)
		})
	}

	for _, field := range []string{"maxChildTasks", "maxChildTurns"} {
		t.Run("only "+field, func(t *testing.T) {
			task := &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{
					"type": "agent", "prompt": "Coordinate the inspection",
					"agentRef":         map[string]any{"name": delegationBudgetCoordinator},
					"delegationBudget": map[string]any{field: int64(0)},
				},
			}}
			task.SetGroupVersionKind(corev1alpha1.GroupVersion.WithKind("Task"))
			task.SetNamespace(delegationBudgetNamespace)
			task.SetGenerateName("budget-")
			requireDelegationRejected(t, e.client.Create(t.Context(), task))
		})
	}

	for name, mutate := range map[string]func(*corev1alpha1.TaskSpec){
		"ai task":        func(spec *corev1alpha1.TaskSpec) { spec.Type = corev1alpha1.TaskTypeAI },
		"container task": func(spec *corev1alpha1.TaskSpec) { spec.Type = corev1alpha1.TaskTypeContainer },
		"scheduled task": func(spec *corev1alpha1.TaskSpec) { spec.Schedule = "0 * * * *" },
	} {
		t.Run(name, func(t *testing.T) {
			task := delegationBudgetTask(envtestDelegationBudget(2, 10))
			mutate(&task.Spec)
			requireDelegationRejected(t, e.client.Create(t.Context(), task))
		})
	}
}

func (e *delegationBudgetEnvironment) testSpecImmutability(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after *corev1alpha1.DelegationBudget
	}{
		{"raise tasks", envtestDelegationBudget(2, 20), envtestDelegationBudget(3, 20)},
		{"raise turns", envtestDelegationBudget(2, 20), envtestDelegationBudget(2, 21)},
		{"lower both", envtestDelegationBudget(2, 20), envtestDelegationBudget(1, 10)},
		{"remove", envtestDelegationBudget(2, 20), nil},
		{"remove zero pair", envtestDelegationBudget(0, 0), nil},
		{"replace zero pair", envtestDelegationBudget(0, 0), envtestDelegationBudget(1, 1)},
		{"add", nil, envtestDelegationBudget(2, 20)},
		{"add zero pair", nil, envtestDelegationBudget(0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := delegationBudgetTask(tc.before)
			require.NoError(t, e.client.Create(t.Context(), task))
			live := e.live(t, task)
			live.Spec.DelegationBudget = tc.after
			requireDelegationRejected(t, e.client.Update(t.Context(), live))
			require.Equal(t, tc.before, e.live(t, task).Spec.DelegationBudget)
		})
	}
}

func (e *delegationBudgetEnvironment) testUsageValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		budget     *corev1alpha1.DelegationBudget
		seed, next *corev1alpha1.DelegationUsage
		valid      bool
	}{
		{"first reservation", envtestDelegationBudget(2, 10), nil, envtestDelegationUsage(1, 5), true},
		{"growth to the limit", envtestDelegationBudget(2, 10), envtestDelegationUsage(1, 5), envtestDelegationUsage(2, 10), true},
		{"zero counters", envtestDelegationBudget(2, 10), nil, envtestDelegationUsage(0, 0), false},
		{"zero tasks", envtestDelegationBudget(2, 10), nil, envtestDelegationUsage(0, 1), false},
		{"zero turns", envtestDelegationBudget(2, 10), nil, envtestDelegationUsage(1, 0), false},
		{"tasks above the limit", envtestDelegationBudget(2, 10), envtestDelegationUsage(2, 9), envtestDelegationUsage(3, 10), false},
		{"turns above the limit", envtestDelegationBudget(2, 10), envtestDelegationUsage(1, 5), envtestDelegationUsage(2, 11), false},
		{"tasks refunded", envtestDelegationBudget(2, 10), envtestDelegationUsage(2, 8), envtestDelegationUsage(1, 8), false},
		{"turns refunded", envtestDelegationBudget(2, 10), envtestDelegationUsage(2, 8), envtestDelegationUsage(2, 7), false},
		{"counters reset", envtestDelegationBudget(2, 10), envtestDelegationUsage(2, 8), envtestDelegationUsage(1, 1), false},
		{"counters removed", envtestDelegationBudget(2, 10), envtestDelegationUsage(2, 8), nil, false},
		{"usage without a budget", nil, nil, envtestDelegationUsage(1, 1), false},
		{"usage of a zero budget", envtestDelegationBudget(0, 0), nil, envtestDelegationUsage(1, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := e.runningParent(t, tc.budget)
			record := func(usage *corev1alpha1.DelegationUsage) error {
				return e.setStatus(t, parent, func(status *corev1alpha1.TaskStatus) { status.DelegationUsage = usage })
			}
			if tc.seed != nil {
				require.NoError(t, record(tc.seed))
			}
			err := record(tc.next)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, tc.next, e.live(t, parent).Status.DelegationUsage)
				return
			}
			requireDelegationRejected(t, err)
			require.Equal(t, tc.seed, e.live(t, parent).Status.DelegationUsage)
		})
	}
}

func (e *delegationBudgetEnvironment) testUsageSurvivesStatusRemoval(t *testing.T) {
	parent := e.runningParent(t, envtestDelegationBudget(2, 10))
	require.NoError(t, e.reserve(t.Context(), e.client, parent, 5))
	for _, patch := range []client.Patch{
		client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"/status"}]`)),
		client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"/status/delegationUsage"}]`)),
		client.RawPatch(types.MergePatchType, []byte(`{"status":{"delegationUsage":null}}`)),
	} {
		requireDelegationRejected(t, e.client.Status().Patch(t.Context(), parent.DeepCopy(), patch))
		require.Equal(t, envtestDelegationUsage(1, 5), e.live(t, parent).Status.DelegationUsage)
	}
	require.NoError(t, e.setStatus(t, parent, func(status *corev1alpha1.TaskStatus) {
		status.Phase = corev1alpha1.TaskPhaseSucceeded
	}))
	require.Equal(t, envtestDelegationUsage(1, 5), e.live(t, parent).Status.DelegationUsage)
}

func (e *delegationBudgetEnvironment) testUsageRequiresStatusSubresource(t *testing.T) {
	task := delegationBudgetTask(envtestDelegationBudget(2, 10))
	task.Status.DelegationUsage = envtestDelegationUsage(1, 5)
	require.NoError(t, e.client.Create(t.Context(), task))
	require.Nil(t, e.live(t, task).Status.DelegationUsage)

	parent := e.runningParent(t, envtestDelegationBudget(2, 10))
	require.NoError(t, e.reserve(t.Context(), e.client, parent, 5))
	live := e.live(t, parent)
	live.Status.DelegationUsage = nil
	live.Annotations = map[string]string{"orka.ai/budget-test": "updated"}
	require.NoError(t, e.client.Update(t.Context(), live))
	require.Equal(t, envtestDelegationUsage(1, 5), e.live(t, parent).Status.DelegationUsage)
}

func (e *delegationBudgetEnvironment) testConcurrentReservations(t *testing.T) {
	const workers = 24
	for _, tc := range []struct {
		name       string
		budget     *corev1alpha1.DelegationBudget
		turns      func(worker int) int32
		drainTurns int32
		wantTurns  int32
	}{
		{"task limit", envtestDelegationBudget(5, 5000), func(int) int32 { return 10 }, 10, 50},
		{"turn limit", envtestDelegationBudget(40, 50), func(int) int32 { return 7 }, 1, 50},
		{"mixed turns", envtestDelegationBudget(60, 60), func(worker int) int32 { return 3 + int32(worker%7) }, 1, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := e.runningParent(t, tc.budget)
			accepted := raceDelegations(workers, func(worker int) error {
				return e.reserve(t.Context(), e.client, parent, tc.turns(worker))
			})
			var tasks, turns int32
			for worker, ok := range accepted {
				if ok {
					tasks++
					turns += tc.turns(worker)
				}
			}
			require.Positive(t, tasks, "no concurrent reservation was accepted")
			require.LessOrEqual(t, tasks, tc.budget.MaxChildTasks)
			require.LessOrEqual(t, turns, tc.budget.MaxChildTurns)
			require.Equal(t, envtestDelegationUsage(tasks, turns), e.live(t, parent).Status.DelegationUsage)

			var err error
			for range tc.budget.MaxChildTasks + 1 {
				if err = e.reserve(t.Context(), e.client, parent, tc.drainTurns); err != nil {
					break
				}
				tasks++
				turns += tc.drainTurns
			}
			require.Error(t, err, "an exhausted budget accepted another reservation")
			require.LessOrEqual(t, tasks, tc.budget.MaxChildTasks)
			require.Equal(t, tc.wantTurns, turns)
			require.Equal(t, envtestDelegationUsage(tasks, turns), e.live(t, parent).Status.DelegationUsage)
		})
	}
}

func (e *delegationBudgetEnvironment) testConcurrentDelegations(t *testing.T) {
	parent := e.runningParent(t, envtestDelegationBudget(3, 30))
	args := delegationBudgetArgs(delegationBudgetLeaf, 10)
	accepted := raceDelegations(12, func(worker int) error {
		return delegateWithBudget(t.Context(), e.client, parent, fmt.Sprintf("race-%d", worker), args)
	})
	created := 0
	for _, ok := range accepted {
		if ok {
			created++
		}
	}
	require.Positive(t, created, "no concurrent delegation was accepted")
	require.LessOrEqual(t, created, 3)
	require.Len(t, e.children(t, parent), created)
	for attempt := created; attempt < 3; attempt++ {
		require.NoError(t, delegateWithBudget(t.Context(), e.client, parent, fmt.Sprintf("drain-%d", attempt), args))
	}
	require.Error(t, delegateWithBudget(t.Context(), e.client, parent, "exhausted", args))

	children := e.children(t, parent)
	require.Len(t, children, 3)
	require.Equal(t, envtestDelegationUsage(3, 30), e.live(t, parent).Status.DelegationUsage)
	for _, child := range children {
		require.Equal(t, corev1alpha1.TaskTypeAgent, child.Spec.Type)
		require.Equal(t, envtestDelegationBudget(0, 0), child.Spec.DelegationBudget)
		require.NotNil(t, child.Spec.AgentRuntime)
		require.NotNil(t, child.Spec.AgentRuntime.MaxTurns)
		require.Equal(t, int32(10), *child.Spec.AgentRuntime.MaxTurns)
	}
}

func (e *delegationBudgetEnvironment) testConflictingReservation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		budget      *corev1alpha1.DelegationBudget
		valid       bool
		wantPatches int
		want        *corev1alpha1.DelegationUsage
	}{
		{"last slot taken", envtestDelegationBudget(1, 10), false, 1, envtestDelegationUsage(1, 5)},
		{"slot remains", envtestDelegationBudget(2, 10), true, 2, envtestDelegationUsage(2, 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := e.runningParent(t, tc.budget)
			patches, conflicts := 0, 0
			var rivalErr error
			contended := interceptor.NewClient(e.client, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patches++
				if patches == 1 {
					rivalErr = e.reserve(ctx, e.client, parent, 5)
				}
				err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				if apierrors.IsConflict(err) {
					conflicts++
				}
				return err
			}})
			err := e.reserve(t.Context(), contended, parent, 5)
			require.NoError(t, rivalErr)
			require.Equal(t, 1, conflicts, "the API server must reject the stale reservation")
			require.Equal(t, tc.wantPatches, patches)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, tc.want, e.live(t, parent).Status.DelegationUsage)
		})
	}
}

func (e *delegationBudgetEnvironment) testFaultsKeepTheCharge(t *testing.T) {
	for _, tc := range []struct {
		name         string
		afterReserve func(*corev1alpha1.Task) error
		create       error
	}{
		{name: "lost reservation response", afterReserve: func(*corev1alpha1.Task) error {
			return errors.New("connection reset by peer")
		}},
		{name: "reservation response without usage", afterReserve: func(task *corev1alpha1.Task) error {
			task.Status.DelegationUsage = nil
			return nil
		}},
		{name: "refused child create", create: apierrors.NewForbidden(
			schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "tasks"}, "child", errors.New("refused"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := e.runningParent(t, envtestDelegationBudget(2, 10))
			patches, creates := 0, 0
			faulty := interceptor.NewClient(e.client, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					if err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					task, ok := obj.(*corev1alpha1.Task)
					if !ok {
						return fmt.Errorf("reservation patched %T", obj)
					}
					if tc.afterReserve == nil {
						return nil
					}
					return tc.afterReserve(task)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					if tc.create != nil {
						return tc.create
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			args := delegationBudgetArgs(delegationBudgetLeaf, 5)
			require.Error(t, delegateWithBudget(t.Context(), faulty, parent, "faulty", args))
			require.Equal(t, 1, patches, "only a conflict may be retried")
			wantCreates := 0
			if tc.create != nil {
				wantCreates = 1
			}
			require.Equal(t, wantCreates, creates)
			require.Empty(t, e.children(t, parent))
			require.Equal(t, envtestDelegationUsage(1, 5), e.live(t, parent).Status.DelegationUsage)

			require.NoError(t, delegateWithBudget(t.Context(), e.client, parent, "next", args))
			require.Error(t, delegateWithBudget(t.Context(), e.client, parent, "exhausted", args))
			require.Len(t, e.children(t, parent), 1)
			require.Equal(t, envtestDelegationUsage(2, 10), e.live(t, parent).Status.DelegationUsage)
		})
	}
}

func (e *delegationBudgetEnvironment) testLiveParentRequired(t *testing.T) {
	for _, phase := range []corev1alpha1.TaskPhase{
		corev1alpha1.TaskPhasePending, corev1alpha1.TaskPhaseFinalizing, corev1alpha1.TaskPhaseSucceeded,
		corev1alpha1.TaskPhaseFailed, corev1alpha1.TaskPhaseCancelled,
	} {
		t.Run(string(phase), func(t *testing.T) {
			parent := e.runningParent(t, envtestDelegationBudget(2, 10))
			require.NoError(t, e.setStatus(t, parent, func(status *corev1alpha1.TaskStatus) { status.Phase = phase }))
			require.Error(t, e.reserve(t.Context(), e.client, parent, 5))
			require.Nil(t, e.live(t, parent).Status.DelegationUsage)
		})
	}

	t.Run("same-name replacement", func(t *testing.T) {
		parent := e.runningParent(t, envtestDelegationBudget(2, 10))
		require.NoError(t, e.client.Delete(t.Context(), parent.DeepCopy()))
		replacement := delegationBudgetTask(envtestDelegationBudget(2, 10))
		replacement.GenerateName, replacement.Name = "", parent.Name
		require.NoError(t, e.client.Create(t.Context(), replacement))
		require.NoError(t, e.setStatus(t, replacement, func(status *corev1alpha1.TaskStatus) {
			status.Phase = corev1alpha1.TaskPhaseRunning
		}))
		require.NotEqual(t, parent.UID, replacement.UID)
		require.Error(t, e.reserve(t.Context(), e.client, parent, 5))
		require.Nil(t, e.live(t, replacement).Status.DelegationUsage)
	})
}

func (e *delegationBudgetEnvironment) testZeroBudget(t *testing.T) {
	parent := e.runningParent(t, envtestDelegationBudget(0, 0))
	require.Error(t, e.reserve(t.Context(), e.client, parent, 1))
	require.Error(t, delegateWithBudget(t.Context(), e.client, parent, "zero", delegationBudgetArgs(delegationBudgetLeaf, 1)))
	require.Empty(t, e.children(t, parent))
	require.Nil(t, e.live(t, parent).Status.DelegationUsage)
}

func (e *delegationBudgetEnvironment) testAbsentBudget(t *testing.T) {
	parent := e.runningParent(t, nil)
	require.NoError(t, e.reserve(t.Context(), e.client, parent, 5))
	require.Equal(t, parent.ResourceVersion, e.live(t, parent).ResourceVersion)
	args := fmt.Sprintf(`{"agent":%q,"prompt":"Inspect one component"}`, delegationBudgetLeaf)
	require.NoError(t, delegateWithBudget(t.Context(), e.client, parent, "unbudgeted", args))
	children := e.children(t, parent)
	require.Len(t, children, 1)
	require.Nil(t, children[0].Spec.DelegationBudget)
	require.Nil(t, e.live(t, parent).Status.DelegationUsage)
}

func (e *delegationBudgetEnvironment) testUnsupportedDelegations(t *testing.T) {
	for name, args := range map[string]string{
		"omitted turns":    fmt.Sprintf(`{"agent":%q,"prompt":"Inspect one component"}`, delegationBudgetLeaf),
		"zero turns":       delegationBudgetArgs(delegationBudgetLeaf, 0),
		"negative turns":   delegationBudgetArgs(delegationBudgetLeaf, -1),
		"too many turns":   delegationBudgetArgs(delegationBudgetLeaf, 1001),
		"automatic retry":  fmt.Sprintf(`{"agent":%q,"prompt":"Inspect one component","maxTurns":5,"auto_retry":true}`, delegationBudgetLeaf),
		"native ai target": delegationBudgetArgs(delegationBudgetNativeLeaf, 5),
		"autonomous child": delegationBudgetArgs(delegationBudgetAutonomousLeaf, 5),
	} {
		t.Run(name, func(t *testing.T) {
			parent := e.runningParent(t, envtestDelegationBudget(2, 2000))
			require.Error(t, delegateWithBudget(t.Context(), e.client, parent, "unsupported", args))
			require.Empty(t, e.children(t, parent))
			require.Nil(t, e.live(t, parent).Status.DelegationUsage)
		})
	}

	t.Run("outside the broker", func(t *testing.T) {
		parent := e.runningParent(t, envtestDelegationBudget(2, 10))
		t.Setenv(envOrkaTaskName, parent.Name)
		t.Setenv(envOrkaTaskNamespace, parent.Namespace)
		t.Setenv(envOrkaCoordinationDepth, "")
		t.Setenv(envOrkaCoordinationAllowedAgents, "")
		t.Setenv(envOrkaCoordinationMaxDepth, "")
		_, err := NewDelegateTaskTool(e.client).Execute(t.Context(), json.RawMessage(delegationBudgetArgs(delegationBudgetLeaf, 5)))
		require.Error(t, err)
		require.Empty(t, e.children(t, parent))
		require.Nil(t, e.live(t, parent).Status.DelegationUsage)
	})
}
