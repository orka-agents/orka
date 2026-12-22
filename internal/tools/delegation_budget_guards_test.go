/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/approvals"
)

const (
	budgetGuardForeignNamespace = "budget-guard-foreign"
	budgetGuardFieldName        = "spec.delegationBudget"
	budgetGuardContainerArgs    = `{"image":"busybox","command":["echo"],"args":["hello"]}`
	budgetGuardForeignArgs      = `{"image":"busybox","command":["echo"],"args":["hello"],"namespace":"` + budgetGuardForeignNamespace + `"}`
)

func budgetGuardCases() map[string]*corev1alpha1.DelegationBudget {
	return map[string]*corev1alpha1.DelegationBudget{
		"positive budget": {MaxChildTasks: 2, MaxChildTurns: 20},
		"zero budget":     {},
	}
}

func budgetGuardCoordinator(namespace string, budget *corev1alpha1.DelegationBudget) *corev1alpha1.Task {
	task := parentTask()
	task.Namespace = namespace
	task.Spec.Transaction = nil
	task.Spec.DelegationBudget = budget
	return task
}

func budgetGuardTaskCount(t *testing.T, c client.Client) int {
	t.Helper()
	tasks := &corev1alpha1.TaskList{}
	if err := c.List(context.Background(), tasks); err != nil {
		t.Fatalf("list Tasks: %v", err)
	}
	return len(tasks.Items)
}

func TestParkUntilRefusesBudgetedTasks(t *testing.T) {
	for name, budget := range budgetGuardCases() {
		t.Run(name, func(t *testing.T) {
			for _, args := range []string{
				`{"kind":"timer","reason":"rate limited","duration":"10m"}`,
				`{"kind":"approval","reason":"May I continue?"}`,
				`{"kind":"tasks","reason":"waiting for review","tasks":["child"]}`,
			} {
				task := parkTestTask()
				task.Spec.DelegationBudget = budget
				c := newFakeClient(task)
				toolCtx := parkToolContext(c, "op-1")
				if _, err := executePark(t, toolCtx, args); err == nil || !strings.Contains(err.Error(), budgetGuardFieldName) {
					t.Fatalf("park_until %s error = %v, want a delegation budget refusal", args, err)
				}
				if wait := loadParkTask(t, c).Status.Wait; wait != nil {
					t.Fatalf("park_until %s recorded a wait %+v", args, wait)
				}
				events, err := approvals.ListEvents(context.Background(), toolCtx.ExecutionEvents, defaultNamespace, task.Name)
				if err != nil {
					t.Fatal(err)
				}
				if len(events) != 0 {
					t.Fatalf("park_until %s recorded approval events %+v", args, events)
				}
			}
		})
	}
}

func TestRunValidationRefusesBudgetedReviewTasks(t *testing.T) {
	for name, budget := range budgetGuardCases() {
		t.Run(name, func(t *testing.T) {
			monitor, parent := runValidationFixtures()
			parent.Spec.DelegationBudget = budget
			c := newFakeClient(monitor, parent)
			bindings := newRunValidationBindingStore()
			ctx := WithToolContext(context.Background(), &ToolContext{
				Brokered: true, Namespace: parent.Namespace, TaskID: parent.Name, TaskUID: string(parent.UID),
				RepositoryValidationBindings: bindings,
			})
			seedRepositoryValidationReviewBindingForTest(t, ctx, bindings, parent, monitor)
			seeded := len(bindings.events)

			out, err := NewRunValidationTool(c).Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			result := parseRunValidationResult(t, out)
			if result.Success || result.ErrorType != "validation_not_authorized" || !strings.Contains(result.Error, budgetGuardFieldName) {
				t.Fatalf("Execute() = %#v, want a delegation budget refusal", result)
			}
			if len(bindings.events) != seeded {
				t.Fatalf("binding event count = %d, want %d", len(bindings.events), seeded)
			}
			if count := budgetGuardTaskCount(t, c); count != 1 {
				t.Fatalf("Task count = %d, want only the review Task", count)
			}
			secrets := &corev1.SecretList{}
			if err := c.List(ctx, secrets); err != nil {
				t.Fatal(err)
			}
			if len(secrets.Items) != 0 {
				t.Fatalf("refused validation persisted %d Secrets", len(secrets.Items))
			}
		})
	}
}

func TestCreateContainerTaskRefusesBudgetedCoordinators(t *testing.T) {
	for name, budget := range budgetGuardCases() {
		for _, tt := range []struct {
			name    string
			args    string
			objects []client.Object
		}{
			{
				name:    "own namespace",
				args:    budgetGuardContainerArgs,
				objects: []client.Object{budgetGuardCoordinator(defaultNamespace, budget)},
			},
			{
				name: "same name in another namespace",
				args: budgetGuardForeignArgs,
				objects: []client.Object{
					budgetGuardCoordinator(defaultNamespace, budget),
					budgetGuardCoordinator(budgetGuardForeignNamespace, nil),
				},
			},
			{
				name: "budgeted owner in another namespace",
				args: budgetGuardForeignArgs,
				objects: []client.Object{
					budgetGuardCoordinator(defaultNamespace, nil),
					budgetGuardCoordinator(budgetGuardForeignNamespace, budget),
				},
			},
		} {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Setenv(envOrkaTaskName, parentTaskName)
				t.Setenv(envOrkaTaskNamespace, defaultNamespace)
				c := newFakeClient(tt.objects...)
				out, err := NewCreateContainerTaskTool(c).Execute(context.Background(), json.RawMessage(tt.args))
				if err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				expectContainerTaskError(t, out, delegationBudgetRefusedErrorType)
				if count := budgetGuardTaskCount(t, c); count != len(tt.objects) {
					t.Fatalf("Task count = %d, want %d", count, len(tt.objects))
				}
			})
		}
	}
}

func TestCreateContainerTaskFailsClosedWithoutTheCallingTask(t *testing.T) {
	t.Setenv(envOrkaTaskName, parentTaskName)
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)
	c := newFakeClient(budgetGuardCoordinator(budgetGuardForeignNamespace, nil))
	if _, err := NewCreateContainerTaskTool(c).Execute(context.Background(), json.RawMessage(budgetGuardForeignArgs)); err == nil {
		t.Fatal("an unreadable calling Task must refuse the request")
	}
	if count := budgetGuardTaskCount(t, c); count != 1 {
		t.Fatalf("Task count = %d, want no created Task", count)
	}
}

func TestCreateContainerTaskKeepsUnbudgetedCoordinatorBehavior(t *testing.T) {
	for _, tt := range []struct {
		name     string
		args     string
		wantGets int
	}{
		{name: "own namespace", args: budgetGuardContainerArgs, wantGets: 1},
		{name: "another namespace", args: budgetGuardForeignArgs, wantGets: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envOrkaTaskName, parentTaskName)
			t.Setenv(envOrkaTaskNamespace, defaultNamespace)
			gets := 0
			c := newFakeClientWithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
					if _, ok := object.(*corev1alpha1.Task); ok {
						gets++
					}
					return delegate.Get(ctx, key, object, options...)
				},
			}, budgetGuardCoordinator(defaultNamespace, nil), budgetGuardCoordinator(budgetGuardForeignNamespace, nil))
			out, err := NewCreateContainerTaskTool(c).Execute(context.Background(), json.RawMessage(tt.args))
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			expectContainerTaskSuccess(t, out)
			if gets != tt.wantGets {
				t.Fatalf("Task reads = %d, want %d", gets, tt.wantGets)
			}
			if count := budgetGuardTaskCount(t, c); count != 3 {
				t.Fatalf("Task count = %d, want both parents and one child", count)
			}
		})
	}
}
