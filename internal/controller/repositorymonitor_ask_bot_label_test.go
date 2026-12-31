package controller

import (
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func (e *gatedAskTestEnv) updateTask(t *testing.T, task *corev1alpha1.Task, change func(*corev1alpha1.Task)) {
	t.Helper()
	change(task)
	if err := e.reconciler.Update(t.Context(), task); err != nil {
		t.Fatalf("update task: %v", err)
	}
}

func TestRepositoryMonitorAskTasksCarryTheBotLabel(t *testing.T) {
	for name, target := range map[string]struct {
		kind   string
		number int64
	}{
		"issue":        {repositoryMonitorIssueKind, 77},
		"pull request": {repositoryMonitorPullRequestKind, 88},
	} {
		t.Run(name, func(t *testing.T) {
			env := newAskTestEnv(t)
			env.addAsk(t, "cmd-ask-bot", target.kind, target.number, "summarize")
			env.reconcile(t)
			tasks := env.tasks(t)
			if len(tasks) != 1 {
				t.Fatalf("tasks = %d, want one ask Task", len(tasks))
			}
			if got, want := tasks[0].Labels[labels.LabelBot], labels.SelectorValue(env.monitor.Name); got == "" || got != want {
				t.Fatalf("bot label = %q, want %q", got, want)
			}
		})
	}
}

func TestRepositoryMonitorAskRecoversATaskWithoutTheBotLabel(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.strand(t)
	env.updateTask(t, task, func(task *corev1alpha1.Task) { delete(task.Labels, labels.LabelBot) })
	env.reconcile(t)
	if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusRunning || action.TaskName != task.Name {
		t.Fatalf("action status = %q task = %q, want running on the earlier Task", action.Status, action.TaskName)
	}
	if tasks := env.tasks(t); len(tasks) != 1 {
		t.Fatalf("tasks = %d, want the earlier Task only", len(tasks))
	}
	env.answer(t, task, "It keeps the last field.")
	if env.reconcile(t) {
		t.Fatal("an answered ask must not stay pending")
	}
	if replies := env.github.replyBodies(); len(replies) != 1 {
		t.Fatalf("replies = %d, want one", len(replies))
	}
}

func TestRepositoryMonitorAskReplacesATaskWithAnotherBotLabel(t *testing.T) {
	for name, value := range map[string]string{"other": "another-monitor", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			task := env.strand(t)
			env.updateTask(t, task, func(task *corev1alpha1.Task) { task.Labels[labels.LabelBot] = value })
			if !env.reconcile(t) {
				t.Fatal("the ask must stay pending while the mislabelled Task is removed")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want the mislabelled Task deleted", len(tasks))
			}
			env.reconcile(t)
			tasks := env.tasks(t)
			if len(tasks) != 1 || tasks[0].Labels[labels.LabelBot] != labels.SelectorValue(env.monitor.Name) {
				t.Fatalf("tasks = %d, want one fresh Task with the monitor's bot label", len(tasks))
			}
		})
	}
}

func TestRepositoryMonitorGatedAskWithholdsAReplyFromAnotherBotLabel(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.start(t)
	env.updateTask(t, task, func(task *corev1alpha1.Task) { task.Labels[labels.LabelBot] = "another-monitor" })
	env.answer(t, task, "It keeps the last field.")
	env.requireWithheld(t)
}
