package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/transactiontoken"
)

var budgetTaskResource = schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "tasks"}

type budgetDelegationFixtures struct {
	parent      *corev1alpha1.Task
	coordinator *corev1alpha1.Agent
	target      *corev1alpha1.Agent
}

func newBudgetDelegationFixtures(budget *corev1alpha1.DelegationBudget, transactional bool) budgetDelegationFixtures {
	parent, coordinator, target := brokeredDelegateFixtures(transactional)
	parent.Spec.DelegationBudget = budget
	parent.Status.Phase = corev1alpha1.TaskPhaseRunning
	for _, agent := range []*corev1alpha1.Agent{coordinator, target} {
		agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{
			Type:            corev1alpha1.AgentRuntimeClaude,
			ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
		}
	}
	return budgetDelegationFixtures{parent: parent, coordinator: coordinator, target: target}
}

type budgetDelegationHarness struct {
	t               *testing.T
	base            client.WithWatch
	k8sClient       client.Client
	tool            *DelegateTaskTool
	toolContext     *ToolContext
	exchanger       *recordingBrokeredDelegateExchanger
	parent          *corev1alpha1.Task
	cachedParent    *corev1alpha1.Task
	writes          []string
	statusWrites    int
	usageAtExchange []*corev1alpha1.DelegationUsage
	usageAtCreate   []*corev1alpha1.DelegationUsage
	onStatusWrite   func(attempt int, task *corev1alpha1.Task, commit func() error) error
	onTaskCreate    func(attempt int) error
}

func newBudgetDelegationHarness(t *testing.T, fixtures budgetDelegationFixtures) *budgetDelegationHarness {
	t.Helper()
	_, externalRuntime := externalRuntimePolicyFixtures([]string{"Read"})
	externalRuntime.Namespace = brokerTestNamespace
	base, ok := newFakeClient(fixtures.parent, fixtures.coordinator, fixtures.target, externalRuntime).(client.WithWatch)
	if !ok {
		t.Fatal("fake client does not implement client.WithWatch")
	}
	h := &budgetDelegationHarness{
		t:         t,
		base:      base,
		exchanger: &recordingBrokeredDelegateExchanger{token: "child-transaction-token"},
		parent:    fixtures.parent.DeepCopy(),
		toolContext: &ToolContext{
			Brokered: true, TaskProvenanceProtected: true,
			Namespace: brokerTestNamespace, TaskID: fixtures.parent.Name, TaskUID: string(fixtures.parent.UID),
			SessionID: "runtime-session-uid", OperationID: "delegate-operation",
		},
	}
	h.k8sClient = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if task, isTask := object.(*corev1alpha1.Task); isTask && h.cachedParent != nil && key == client.ObjectKeyFromObject(h.parent) {
				h.cachedParent.DeepCopyInto(task)
				return nil
			}
			return inner.Get(ctx, key, object, options...)
		},
		Create: func(ctx context.Context, inner client.WithWatch, object client.Object, options ...client.CreateOption) error {
			h.record("create", object)
			if _, isTask := object.(*corev1alpha1.Task); isTask {
				h.usageAtCreate = append(h.usageAtCreate, h.usage())
				if h.onTaskCreate != nil {
					if err := h.onTaskCreate(len(h.usageAtCreate)); err != nil {
						return err
					}
				}
			}
			return inner.Create(ctx, object, options...)
		},
		Update: func(ctx context.Context, inner client.WithWatch, object client.Object, options ...client.UpdateOption) error {
			h.record("update", object)
			return inner.Update(ctx, object, options...)
		},
		Patch: func(ctx context.Context, inner client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
			h.record("patch", object)
			return inner.Patch(ctx, object, patch, options...)
		},
		Delete: func(ctx context.Context, inner client.WithWatch, object client.Object, options ...client.DeleteOption) error {
			h.record("delete", object)
			return inner.Delete(ctx, object, options...)
		},
		SubResourceUpdate: func(ctx context.Context, inner client.Client, name string, object client.Object, options ...client.SubResourceUpdateOption) error {
			return h.writeStatus(object, func() error {
				return inner.SubResource(name).Update(ctx, object, options...)
			})
		},
		SubResourcePatch: func(ctx context.Context, inner client.Client, name string, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
			return h.writeStatus(object, func() error {
				return inner.SubResource(name).Patch(ctx, object, patch, options...)
			})
		},
	})
	tool, err := NewBrokeredDelegateTaskTool(h.k8sClient, BrokeredDelegateTaskTransactionExchangeConfig{
		TTS: contexttoken.TTSConfig{
			Endpoint: "https://controller-tts.example.test/oauth/token", TokenSource: contexttoken.TTSTokenSourceIncoming,
			ChildTokenTTL: 2 * time.Minute,
		},
		Exchanger:        h.exchanger,
		SubjectTokenType: transactiontoken.SubjectTokenTypeTransactionToken,
		ChildScope:       childTransactionScope,
		ResolveSubjectToken: func(context.Context, *corev1alpha1.Task, string) (string, error) {
			h.usageAtExchange = append(h.usageAtExchange, h.usage())
			return parentTransactionToken, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.tool = tool
	return h
}

func (h *budgetDelegationHarness) record(verb string, object client.Object) {
	h.writes = append(h.writes, fmt.Sprintf("%s %T", verb, object))
}

func (h *budgetDelegationHarness) writeStatus(object client.Object, commit func() error) error {
	h.record("status", object)
	h.statusWrites++
	task, isTask := object.(*corev1alpha1.Task)
	if !isTask || h.onStatusWrite == nil {
		return commit()
	}
	return h.onStatusWrite(h.statusWrites, task, commit)
}

func (h *budgetDelegationHarness) delegate(args string) (*corev1alpha1.Task, error) {
	h.t.Helper()
	output, err := h.tool.Execute(WithToolContext(h.t.Context(), h.toolContext), json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	var result DelegateTaskResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		h.t.Fatalf("decode delegate result: %v", err)
	}
	child := &corev1alpha1.Task{}
	if err := h.base.Get(h.t.Context(), types.NamespacedName{Namespace: brokerTestNamespace, Name: result.TaskName}, child); err != nil {
		h.t.Fatalf("get child Task: %v", err)
	}
	return child, nil
}

func (h *budgetDelegationHarness) mustDelegate(args string) *corev1alpha1.Task {
	h.t.Helper()
	child, err := h.delegate(args)
	if err != nil {
		h.t.Fatalf("delegate_task Execute() error = %v", err)
	}
	return child
}

func (h *budgetDelegationHarness) liveParent() *corev1alpha1.Task {
	h.t.Helper()
	live := &corev1alpha1.Task{}
	if err := h.base.Get(h.t.Context(), client.ObjectKeyFromObject(h.parent), live); err != nil {
		h.t.Fatalf("get parent Task: %v", err)
	}
	return live
}

func (h *budgetDelegationHarness) usage() *corev1alpha1.DelegationUsage {
	h.t.Helper()
	return h.liveParent().Status.DelegationUsage
}

func (h *budgetDelegationHarness) updateParentStatus(mutate func(*corev1alpha1.TaskStatus)) {
	h.t.Helper()
	live := h.liveParent()
	mutate(&live.Status)
	if err := h.base.Status().Update(h.t.Context(), live); err != nil {
		h.t.Fatalf("update parent Task status: %v", err)
	}
}

func (h *budgetDelegationHarness) replaceParent() {
	h.t.Helper()
	if err := h.base.Delete(h.t.Context(), h.liveParent()); err != nil {
		h.t.Fatalf("delete parent Task: %v", err)
	}
	replacement := h.parent.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = types.UID("replacement-uid")
	if err := h.base.Create(h.t.Context(), replacement); err != nil {
		h.t.Fatalf("create replacement Task: %v", err)
	}
	h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
		status.Phase = corev1alpha1.TaskPhaseRunning
	})
}

func (h *budgetDelegationHarness) requireUsage(want *corev1alpha1.DelegationUsage) {
	h.t.Helper()
	if got := h.usage(); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("parent delegation usage = %+v, want %+v", got, want)
	}
}

func (h *budgetDelegationHarness) requireChildren(want int) {
	h.t.Helper()
	tasks := &corev1alpha1.TaskList{}
	if err := h.base.List(h.t.Context(), tasks); err != nil {
		h.t.Fatal(err)
	}
	if got := len(tasks.Items) - 1; got != want {
		h.t.Fatalf("child Tasks = %d, want %d", got, want)
	}
}

func (h *budgetDelegationHarness) requireSecrets(want int) {
	h.t.Helper()
	secrets := &corev1.SecretList{}
	if err := h.base.List(h.t.Context(), secrets); err != nil {
		h.t.Fatal(err)
	}
	if len(secrets.Items) != want {
		h.t.Fatalf("Secrets = %d, want %d", len(secrets.Items), want)
	}
}

func (h *budgetDelegationHarness) requireDeniedWithoutEffects(args string) {
	h.t.Helper()
	before := h.liveParent()
	writes, exchanges, resolutions := len(h.writes), len(h.exchanger.requests), len(h.usageAtExchange)
	if _, err := h.delegate(args); err == nil {
		h.t.Fatal("delegate_task succeeded, want a denial")
	}
	if added := h.writes[writes:]; len(added) != 0 {
		h.t.Fatalf("denied delegation wrote %v", added)
	}
	if len(h.exchanger.requests) != exchanges || len(h.usageAtExchange) != resolutions {
		h.t.Fatal("denied delegation reached the transaction-token exchange")
	}
	if after := h.liveParent(); !reflect.DeepEqual(after, before) {
		h.t.Fatalf("denied delegation changed the parent Task: before %+v, after %+v", before, after)
	}
}

func budgetDelegateArgs(maxTurns int32) string {
	return fmt.Sprintf(`{"agent":"researcher","prompt":"Investigate","maxTurns":%d}`, maxTurns)
}

func TestBudgetedDelegateTaskChargesParentAndCreatesLeafChildren(t *testing.T) {
	budget := corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 30}
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(budget.DeepCopy(), false))

	for _, step := range []struct {
		turns int32
		want  corev1alpha1.DelegationUsage
	}{
		{turns: 10, want: corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 10}},
		{turns: 20, want: corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 30}},
	} {
		child := h.mustDelegate(budgetDelegateArgs(step.turns))
		if child.Spec.Type != corev1alpha1.TaskTypeAgent {
			t.Fatalf("child type = %q, want agent", child.Spec.Type)
		}
		if child.Spec.AgentRuntime == nil || child.Spec.AgentRuntime.MaxTurns == nil || *child.Spec.AgentRuntime.MaxTurns != step.turns {
			t.Fatalf("child agentRuntime = %+v, want maxTurns %d", child.Spec.AgentRuntime, step.turns)
		}
		if child.Spec.DelegationBudget == nil || *child.Spec.DelegationBudget != (corev1alpha1.DelegationBudget{}) {
			t.Fatalf("child delegation budget = %+v, want an explicit zero pair", child.Spec.DelegationBudget)
		}
		encoded, err := json.Marshal(child.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), `"delegationBudget":{"maxChildTasks":0,"maxChildTurns":0}`) {
			t.Fatalf("child spec does not serialize an explicit zero budget: %s", encoded)
		}
		if child.Status.DelegationUsage != nil {
			t.Fatalf("child delegation usage = %+v, want none", child.Status.DelegationUsage)
		}
		h.requireUsage(&step.want)
		if got := h.usageAtCreate[len(h.usageAtCreate)-1]; !reflect.DeepEqual(got, &step.want) {
			t.Fatalf("usage when the child was created = %+v, want %+v", got, step.want)
		}
	}

	h.requireDeniedWithoutEffects(budgetDelegateArgs(1))
	h.requireChildren(2)
	if live := h.liveParent(); live.Spec.DelegationBudget == nil || *live.Spec.DelegationBudget != budget {
		t.Fatalf("parent delegation budget = %+v, want %+v", live.Spec.DelegationBudget, budget)
	}
}

func TestBudgetedDelegateTaskLeafChildCannotDelegate(t *testing.T) {
	fixtures := newBudgetDelegationFixtures(&corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 50}, false)
	fixtures.target.Spec.Coordination = fixtures.coordinator.Spec.Coordination.DeepCopy()
	h := newBudgetDelegationHarness(t, fixtures)

	leaf := h.mustDelegate(budgetDelegateArgs(10))
	leaf.Status.Phase = corev1alpha1.TaskPhaseRunning
	if err := h.base.Status().Update(t.Context(), leaf); err != nil {
		t.Fatal(err)
	}
	h.parent = leaf
	h.toolContext.TaskID = leaf.Name
	h.toolContext.TaskUID = string(leaf.UID)

	h.requireDeniedWithoutEffects(budgetDelegateArgs(1))
	h.requireUsage(nil)
	h.requireChildren(1)
}

func TestBudgetedDelegateTaskEnforcesUsageBounds(t *testing.T) {
	for _, tt := range []struct {
		name   string
		budget corev1alpha1.DelegationBudget
		used   *corev1alpha1.DelegationUsage
		turns  int32
		want   *corev1alpha1.DelegationUsage
	}{
		{
			name:   "maximum turns are charged in full",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 128, MaxChildTurns: 128000},
			turns:  1000,
			want:   &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 1000},
		},
		{
			name:   "last reservation reaches both limits",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 128, MaxChildTurns: 128000},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: 127, ChildTurns: 127000},
			turns:  1000,
			want:   &corev1alpha1.DelegationUsage{ChildTasks: 128, ChildTurns: 128000},
		},
		{
			name:   "first request larger than the turn budget",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 10},
			turns:  11,
		},
		{
			name:   "one turn over the remainder",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 10},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 5},
			turns:  6,
		},
		{
			name:   "task budget exhausted with turns left",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 1, MaxChildTurns: 10},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 1},
			turns:  1,
		},
		{
			name:  "zero pair prohibits delegation",
			turns: 1,
		},
		{
			name:   "recorded turns near the integer limit",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 128, MaxChildTurns: 128000},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: math.MaxInt32},
			turns:  1000,
		},
		{
			name:   "recorded tasks at the integer limit",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 128, MaxChildTurns: 128000},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: math.MaxInt32, ChildTurns: 1},
			turns:  1,
		},
		{
			name:   "negative recorded usage grants no extra budget",
			budget: corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 10},
			used:   &corev1alpha1.DelegationUsage{ChildTasks: -5, ChildTurns: -50},
			turns:  1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixtures := newBudgetDelegationFixtures(&tt.budget, true)
			fixtures.parent.Status.DelegationUsage = tt.used
			h := newBudgetDelegationHarness(t, fixtures)
			if tt.want == nil {
				h.requireDeniedWithoutEffects(budgetDelegateArgs(tt.turns))
				h.requireChildren(0)
				return
			}
			h.mustDelegate(budgetDelegateArgs(tt.turns))
			h.requireUsage(tt.want)
			h.requireChildren(1)
		})
	}
}

func TestBudgetedDelegateTaskRestrictsRequestsThatLegacyDelegationAllows(t *testing.T) {
	validArgs := budgetDelegateArgs(5)
	for _, tt := range []struct {
		name   string
		args   string
		mutate func(budgetDelegationFixtures)
	}{
		{
			name: "missing maxTurns despite an Agent default",
			args: `{"agent":"researcher","prompt":"Investigate"}`,
			mutate: func(f budgetDelegationFixtures) {
				f.target.Spec.Runtime.DefaultMaxTurns = new(int32(5))
			},
		},
		{name: "zero maxTurns", args: budgetDelegateArgs(0)},
		{name: "negative maxTurns", args: budgetDelegateArgs(-1)},
		{name: "maxTurns above the Agent limit", args: budgetDelegateArgs(1001)},
		{name: "auto retry", args: `{"agent":"researcher","prompt":"Investigate","maxTurns":5,"auto_retry":true}`},
		{name: "native AI target", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.target.Spec.Runtime = nil
		}},
		{name: "runtimeRef target", args: `{"agent":"researcher","prompt":"Investigate"}`, mutate: func(f budgetDelegationFixtures) {
			f.target.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{
				RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "external-runtime"},
			}
		}},
		{name: "autonomous target", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.target.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true, Autonomous: true}
		}},
		{name: "autonomous parent", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.coordinator.Spec.Coordination.Autonomous = true
		}},
		{name: "scheduled parent", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.parent.Spec.Schedule = "0 * * * *"
		}},
		{name: "native AI parent", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.parent.Spec.Type = corev1alpha1.TaskTypeAI
		}},
		{name: "succeeded parent", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.parent.Status.Phase = corev1alpha1.TaskPhaseSucceeded
		}},
		{name: "failed parent", args: validArgs, mutate: func(f budgetDelegationFixtures) {
			f.parent.Status.Phase = corev1alpha1.TaskPhaseFailed
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixturesFor := func(budget *corev1alpha1.DelegationBudget) budgetDelegationFixtures {
				fixtures := newBudgetDelegationFixtures(budget, false)
				if tt.mutate != nil {
					tt.mutate(fixtures)
				}
				return fixtures
			}

			budgeted := newBudgetDelegationHarness(t, fixturesFor(&corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 5000}))
			budgeted.requireDeniedWithoutEffects(tt.args)
			budgeted.requireUsage(nil)
			budgeted.requireChildren(0)

			legacy := newBudgetDelegationHarness(t, fixturesFor(nil))
			if child := legacy.mustDelegate(tt.args); child.Spec.DelegationBudget != nil {
				t.Fatalf("legacy child delegation budget = %+v, want none", child.Spec.DelegationBudget)
			}
			legacy.requireUsage(nil)
			legacy.requireChildren(1)
		})
	}
}

func TestBudgetedDelegateTaskKeepsAllowedAgents(t *testing.T) {
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
		&corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 50}, true,
	))
	h.requireDeniedWithoutEffects(`{"agent":"coordinator","prompt":"Investigate","maxTurns":5}`)
	h.requireUsage(nil)
	h.requireChildren(0)
}

func TestBudgetedDelegateTaskRejectsNonbrokeredDelegation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		budget  *corev1alpha1.DelegationBudget
		allowed bool
	}{
		{name: "positive budget", budget: &corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 50}},
		{name: "zero pair", budget: &corev1alpha1.DelegationBudget{}},
		{name: "no budget", allowed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixtures := newBudgetDelegationFixtures(tt.budget, false)
			t.Setenv(envOrkaTaskName, fixtures.parent.Name)
			t.Setenv(envOrkaTaskNamespace, fixtures.parent.Namespace)
			t.Setenv(envOrkaCoordinationDepth, "0")
			t.Setenv(envOrkaCoordinationAllowedAgents, testResearcherAgentName)
			t.Setenv(envOrkaCoordinationMaxDepth, "3")
			h := newBudgetDelegationHarness(t, fixtures)
			h.tool = NewDelegateTaskTool(h.k8sClient)
			h.toolContext = &ToolContext{}

			if tt.allowed {
				h.mustDelegate(budgetDelegateArgs(5))
				h.requireUsage(nil)
				h.requireChildren(1)
				return
			}
			h.requireDeniedWithoutEffects(budgetDelegateArgs(5))
			h.requireChildren(0)
		})
	}
}

func TestBudgetedDelegateTaskKeepsChargeWhenChildCreateFails(t *testing.T) {
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
		&corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 20}, true,
	))
	h.onTaskCreate = func(attempt int) error {
		if attempt == 1 {
			return apierrors.NewForbidden(budgetTaskResource, "", errors.New("child quota reached"))
		}
		return nil
	}

	if _, err := h.delegate(budgetDelegateArgs(10)); !apierrors.IsForbidden(err) {
		t.Fatalf("delegate_task error = %v, want the child create failure", err)
	}
	first := &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 10}
	h.requireUsage(first)
	h.requireChildren(0)
	h.requireSecrets(0)

	h.mustDelegate(budgetDelegateArgs(10))
	second := &corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 20}
	h.requireUsage(second)
	h.requireChildren(1)
	h.requireSecrets(1)
	want := []*corev1alpha1.DelegationUsage{first, second}
	if !reflect.DeepEqual(h.usageAtExchange, want) {
		t.Fatalf("usage when each token was resolved = %+v, want each reservation recorded first", h.usageAtExchange)
	}
	if !reflect.DeepEqual(h.usageAtCreate, want) {
		t.Fatalf("usage when each child was created = %+v, want each reservation recorded first", h.usageAtCreate)
	}

	h.requireDeniedWithoutEffects(budgetDelegateArgs(1))
	h.requireChildren(1)
}

func TestBudgetedDelegateTaskKeepsChargeWhenTokenExchangeFails(t *testing.T) {
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
		&corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 20}, true,
	))
	h.exchanger.err = errors.New("exchange unavailable")

	if _, err := h.delegate(budgetDelegateArgs(10)); !errors.Is(err, h.exchanger.err) {
		t.Fatalf("delegate_task error = %v, want the exchange failure", err)
	}
	h.requireUsage(&corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 10})
	h.requireChildren(0)
	h.requireSecrets(0)
	if len(h.usageAtCreate) != 0 {
		t.Fatalf("child create attempts = %d, want none", len(h.usageAtCreate))
	}
}

func TestBudgetedDelegateTaskRechecksParentAfterReservationConflict(t *testing.T) {
	for _, tt := range []struct {
		name      string
		interfere func(*budgetDelegationHarness)
		created   bool
		want      *corev1alpha1.DelegationUsage
	}{
		{
			name: "adds to a concurrent reservation",
			interfere: func(h *budgetDelegationHarness) {
				h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
					status.DelegationUsage = &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 5}
				})
			},
			created: true,
			want:    &corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 15},
		},
		{
			name: "concurrent reservations exhaust the budget",
			interfere: func(h *budgetDelegationHarness) {
				h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
					status.DelegationUsage = &corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 11}
				})
			},
			want: &corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 11},
		},
		{
			name: "parent cancelled",
			interfere: func(h *budgetDelegationHarness) {
				h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
					status.Phase = corev1alpha1.TaskPhaseCancelled
				})
			},
		},
		{
			name: "parent finished",
			interfere: func(h *budgetDelegationHarness) {
				h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
					status.Phase = corev1alpha1.TaskPhaseSucceeded
				})
			},
		},
		{
			name:      "parent replaced under the same name",
			interfere: (*budgetDelegationHarness).replaceParent,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
				&corev1alpha1.DelegationBudget{MaxChildTasks: 3, MaxChildTurns: 20}, true,
			))
			h.onStatusWrite = func(attempt int, _ *corev1alpha1.Task, commit func() error) error {
				if attempt == 1 {
					tt.interfere(h)
				}
				return commit()
			}

			_, err := h.delegate(budgetDelegateArgs(10))
			h.requireUsage(tt.want)
			if tt.created {
				if err != nil {
					t.Fatalf("delegate_task error = %v, want a retried reservation", err)
				}
				if h.statusWrites != 2 {
					t.Fatalf("status writes = %d, want one conflict and one retry", h.statusWrites)
				}
				h.requireChildren(1)
				return
			}
			if err == nil {
				t.Fatal("delegate_task succeeded, want a denial after the conflict")
			}
			if h.statusWrites != 1 {
				t.Fatalf("status writes = %d, want none after the parent was rechecked", h.statusWrites)
			}
			h.requireChildren(0)
			h.requireSecrets(0)
			if len(h.usageAtExchange) != 0 || len(h.usageAtCreate) != 0 {
				t.Fatalf("denied reservation reached %d token resolutions and %d creates", len(h.usageAtExchange), len(h.usageAtCreate))
			}
		})
	}
}

func TestBudgetedDelegateTaskStopsWhenReservationIsNotConfirmed(t *testing.T) {
	charged := &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 10}
	for _, tt := range []struct {
		name      string
		write     func(task *corev1alpha1.Task, commit func() error) error
		mayRetry  bool
		wantUsage *corev1alpha1.DelegationUsage
	}{
		{
			name: "timeout before the write is stored",
			write: func(*corev1alpha1.Task, func() error) error {
				return apierrors.NewTimeoutError("status write timed out", 1)
			},
		},
		{
			name: "server timeout after the write is stored",
			write: func(_ *corev1alpha1.Task, commit func() error) error {
				if err := commit(); err != nil {
					return err
				}
				return apierrors.NewServerTimeout(budgetTaskResource, "patch", 1)
			},
			wantUsage: charged,
		},
		{
			name: "connection lost after the write is stored",
			write: func(_ *corev1alpha1.Task, commit func() error) error {
				if err := commit(); err != nil {
					return err
				}
				return errors.New("connection reset by peer")
			},
			wantUsage: charged,
		},
		{
			name: "status write forbidden",
			write: func(*corev1alpha1.Task, func() error) error {
				return apierrors.NewForbidden(budgetTaskResource, "parent-task", errors.New("status is read-only"))
			},
		},
		{
			name: "response omits the usage",
			write: func(task *corev1alpha1.Task, commit func() error) error {
				err := commit()
				task.Status.DelegationUsage = nil
				return err
			},
			wantUsage: charged,
		},
		{
			name: "response reports a smaller charge",
			write: func(task *corev1alpha1.Task, commit func() error) error {
				err := commit()
				task.Status.DelegationUsage = &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 1}
				return err
			},
			wantUsage: charged,
		},
		{
			name: "every attempt conflicts",
			write: func(*corev1alpha1.Task, func() error) error {
				return apierrors.NewConflict(budgetTaskResource, "parent-task", errors.New("object was modified"))
			},
			mayRetry: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
				&corev1alpha1.DelegationBudget{MaxChildTasks: 5, MaxChildTurns: 50}, true,
			))
			h.onStatusWrite = func(_ int, task *corev1alpha1.Task, commit func() error) error {
				return tt.write(task, commit)
			}

			if _, err := h.delegate(budgetDelegateArgs(10)); err == nil {
				t.Fatal("delegate_task succeeded without a confirmed reservation")
			}
			if h.statusWrites == 0 {
				t.Fatal("delegate_task did not attempt a reservation")
			}
			if !tt.mayRetry && h.statusWrites != 1 {
				t.Fatalf("status writes = %d, want no retry without a conflict", h.statusWrites)
			}
			h.requireUsage(tt.wantUsage)
			h.requireChildren(0)
			h.requireSecrets(0)
			if len(h.usageAtExchange) != 0 || len(h.usageAtCreate) != 0 {
				t.Fatalf("unconfirmed reservation reached %d token resolutions and %d creates", len(h.usageAtExchange), len(h.usageAtCreate))
			}
		})
	}
}

func TestBudgetedDelegateTaskReservesAgainstLiveUsage(t *testing.T) {
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(
		&corev1alpha1.DelegationBudget{MaxChildTasks: 2, MaxChildTurns: 20}, false,
	))
	h.toolContext.PolicyReader = h.base
	h.cachedParent = h.liveParent()
	h.updateParentStatus(func(status *corev1alpha1.TaskStatus) {
		status.DelegationUsage = &corev1alpha1.DelegationUsage{ChildTasks: 1, ChildTurns: 10}
	})

	h.mustDelegate(budgetDelegateArgs(10))
	h.requireUsage(&corev1alpha1.DelegationUsage{ChildTasks: 2, ChildTurns: 20})
	h.requireDeniedWithoutEffects(budgetDelegateArgs(1))
	h.requireChildren(1)
}

func TestUnbudgetedDelegateTaskKeepsLegacyBehavior(t *testing.T) {
	h := newBudgetDelegationHarness(t, newBudgetDelegationFixtures(nil, true))

	child := h.mustDelegate(`{"agent":"researcher","prompt":"Investigate"}`)
	if child.Spec.DelegationBudget != nil {
		t.Fatalf("child delegation budget = %+v, want none", child.Spec.DelegationBudget)
	}
	if child.Spec.AgentRuntime == nil || child.Spec.AgentRuntime.MaxTurns != nil {
		t.Fatalf("child agentRuntime = %+v, want no injected maxTurns", child.Spec.AgentRuntime)
	}
	h.requireUsage(nil)
	h.requireChildren(1)
	h.requireSecrets(1)
	if h.statusWrites != 0 {
		t.Fatalf("status writes = %d, want none for an unbudgeted parent", h.statusWrites)
	}
	if len(h.exchanger.requests) != 1 {
		t.Fatalf("token exchanges = %d, want 1", len(h.exchanger.requests))
	}
}
