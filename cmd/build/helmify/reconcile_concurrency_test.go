package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/controller"
)

func TestStaticChartSetsControllerReconcileConcurrency(t *testing.T) {
	t.Parallel()
	const (
		taskFlag = "--task-max-concurrent-reconciles"
		poolFlag = "--runtime-pool-max-concurrent-reconciles"
	)
	args := renderedControllerDeployment(t).Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{
		fmt.Sprintf("%s=%d", taskFlag, controller.DefaultTaskMaxConcurrentReconciles),
		fmt.Sprintf("%s=%d", poolFlag, controller.DefaultRuntimePoolMaxConcurrentReconciles),
	} {
		if !containsString(args, want) {
			t.Errorf("default controller args are missing %s:\n%s", want, strings.Join(args, "\n"))
		}
	}

	raised := renderedControllerDeployment(t,
		"--set", "controller.taskMaxConcurrentReconciles=32",
		"--set", "controller.runtimePoolMaxConcurrentReconciles=8")
	args = raised.Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{taskFlag + "=32", poolFlag + "=8"} {
		if !containsString(args, want) {
			t.Errorf("controller args are missing %s:\n%s", want, strings.Join(args, "\n"))
		}
	}
}
