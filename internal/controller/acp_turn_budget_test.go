package controller

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestValidateACPWrapUpAtTurnPercent(t *testing.T) {
	t.Parallel()
	percent := func(value int32) *int32 { return &value }
	for _, tt := range []struct {
		name      string
		runtime   *corev1alpha1.AgentCLIRuntime
		wantError string
	}{
		{name: "unset", runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude}},
		{name: "no runtime", runtime: nil},
		{name: "minimum", runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex, WrapUpAtTurnPercent: percent(1)}},
		{name: "maximum", runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeOpencode, WrapUpAtTurnPercent: percent(99)}},
		{name: "zero", runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex, WrapUpAtTurnPercent: percent(0)}, wantError: "must be in range"},
		{name: "hundred", runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCopilot, WrapUpAtTurnPercent: percent(100)}, wantError: "must be in range"},
		{
			name:      "runtimeRef",
			runtime:   &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "custom"}, WrapUpAtTurnPercent: percent(75)},
			wantError: "only supported by built-in ACP runtimes",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateACPWrapUpAtTurnPercent(tt.runtime)
			if tt.wantError == "" {
				require.NoError(t, err)
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestValidateAgentRejectsInvalidWrapUpAtTurnPercent(t *testing.T) {
	t.Parallel()
	agent := baseAgent("wrap-up")
	value := int32(100)
	agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude, WrapUpAtTurnPercent: &value}
	err := setupAgentReconciler().validateAgent(context.Background(), agent)
	if err == nil || !strings.Contains(err.Error(), "wrapUpAtTurnPercent") {
		t.Fatalf("validateAgent() error = %v, want wrapUpAtTurnPercent rejection", err)
	}
}

func TestBuildACPAgentSessionConfigurationWrapUpTurnPercent(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent}}
	value := int32(75)
	agent := &corev1alpha1.Agent{Spec: corev1alpha1.AgentSpec{
		Model:   &corev1alpha1.ModelConfig{Name: "model"},
		Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude, WrapUpAtTurnPercent: &value},
	}}
	agent.UID = types.UID("agent-uid")
	agent.Generation = 1
	configuration, err := buildACPAgentSessionConfiguration(task, agent, "")
	require.NoError(t, err)
	require.Equal(t, int32(75), configuration.WrapUpTurnPercent)
	withWrapUp, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	require.NoError(t, err)
	agent.Spec.Runtime.WrapUpAtTurnPercent = nil
	configuration, err = buildACPAgentSessionConfiguration(task, agent, "")
	require.NoError(t, err)
	require.Zero(t, configuration.WrapUpTurnPercent)
	withoutWrapUp, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	require.NoError(t, err)
	require.NotEqual(t, withWrapUp, withoutWrapUp)
}

func TestACPDispatcherGatesTurnWrapUpOnSupervisorCapability(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		advertise bool
		taskUID   types.UID
	}{
		{name: "wrap-up-unsupported", advertise: false, taskUID: "77777777-7777-7777-7777-777777777791"},
		{name: "wrap-up-supported", advertise: true, taskUID: "77777777-7777-7777-7777-777777777792"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var creates atomic.Int32
			percent := int32(75)
			fixture := newTaskScopedCreateConflictFixtureForAgent(t, ctx, tt.name, tt.taskUID, corev1alpha1.AgentRuntimeCodex,
				[]func(*corev1alpha1.Agent){func(agent *corev1alpha1.Agent) { agent.Spec.Runtime.WrapUpAtTurnPercent = &percent }},
				func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
					return newDispatcherRuntimeServerWithOptions(t, profile, digest, dispatcherRuntimeServerOptions{
						turnWrapUp: tt.advertise,
					}, func(request harnessv2.CreateRuntimeSessionRequest) {
						creates.Add(1)
						require.NotNil(t, request.AgentConfiguration)
						require.Equal(t, percent, request.AgentConfiguration.WrapUpTurnPercent)
					})
				})
			defer fixture.stop()

			reserved, target, err := fixture.dispatcher.reserveTask(ctx, fixture.task)
			require.NoError(t, err)
			require.NotNil(t, reserved)
			_ = fixture.dispatcher.executeReservedTask(ctx, reserved, target)

			current := fixture.currentTask(t, ctx)
			if tt.advertise {
				require.GreaterOrEqual(t, creates.Load(), int32(1), "a supervisor that advertises the capability must receive the RuntimeSession")
				return
			}
			require.Equal(t, corev1alpha1.TaskExecutionStateReserved, current.Status.Execution.State)
			require.Contains(t, current.Status.Execution.Message, string(acpReservedRetrySessionConfiguration))
			require.Zero(t, creates.Load(), "a gated turn must not create a RuntimeSession")
		})
	}
}

func TestACPDispatcherRecordsTerminalTurnBudget(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		taskUID  types.UID
		terminal harnessv2.EventType
		budget   *harnessv2.TurnBudget
		want     *corev1alpha1.TaskTurnBudget
		state    corev1alpha1.TaskExecutionState
	}{
		{
			name: "turn-budget-completed", taskUID: "77777777-7777-7777-7777-777777777793", terminal: harnessv2.EventCompleted,
			budget: &harnessv2.TurnBudget{Used: 12, Limit: 80}, want: &corev1alpha1.TaskTurnBudget{Used: 12, Limit: 80},
			state: corev1alpha1.TaskExecutionStateSucceeded,
		},
		{
			name: "turn-budget-failed", taskUID: "77777777-7777-7777-7777-777777777794", terminal: harnessv2.EventFailed,
			budget: &harnessv2.TurnBudget{Used: 80, Limit: 80}, want: &corev1alpha1.TaskTurnBudget{Used: 80, Limit: 80},
			state: corev1alpha1.TaskExecutionStateFailed,
		},
		{
			name: "turn-budget-absent", taskUID: "77777777-7777-7777-7777-777777777795", terminal: harnessv2.EventCompleted,
			state: corev1alpha1.TaskExecutionStateSucceeded,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			fixture := newTaskScopedCreateConflictFixture(t, ctx, tt.name, tt.taskUID,
				func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
					return newDispatcherRuntimeServerWithOptions(t, profile, digest, dispatcherRuntimeServerOptions{
						defaultTerminalEvent: tt.terminal,
						turnBudget:           tt.budget,
					})
				}, func(task *corev1alpha1.Task) {
					task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: tt.name, Create: true, Append: true}
				})
			defer fixture.stop()
			persistence := fixture.controlStore
			fixture.dispatcher.EventStore = persistence
			continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
				SessionControls: persistence, Transcripts: persistence, Publications: persistence, BranchClaims: persistence,
				Lineages: persistence,
			})
			require.NoError(t, err)
			fixture.dispatcher.Sessions = continuity

			reserved, target, err := fixture.dispatcher.reserveTask(ctx, fixture.task)
			require.NoError(t, err)
			require.NotNil(t, reserved)
			_ = fixture.dispatcher.executeReservedTask(ctx, reserved, target)

			current := fixture.currentTask(t, ctx)
			require.Equal(t, tt.state, current.Status.Execution.State, "message: %s", current.Status.Execution.Message)
			require.Equal(t, tt.want, current.Status.Execution.TurnBudget)
		})
	}
}

func TestTerminalTurnBudgetIgnoresInvalidReports(t *testing.T) {
	t.Parallel()
	require.Nil(t, terminalTurnBudget(nil))
	require.Nil(t, terminalTurnBudget(&harnessv2.Event{Type: harnessv2.EventCancelled, Cancelled: &harnessv2.CancelledEvent{}}))
	require.Nil(t, terminalTurnBudget(&harnessv2.Event{
		Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{TurnBudget: &harnessv2.TurnBudget{Used: 81, Limit: 80}},
	}))
	require.Equal(t, &corev1alpha1.TaskTurnBudget{Used: 3, Limit: 4}, terminalTurnBudget(&harnessv2.Event{
		Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{TurnBudget: &harnessv2.TurnBudget{Used: 3, Limit: 4}},
	}))
}
