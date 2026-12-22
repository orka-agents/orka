/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"bufio"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	teammateOwnerKind       = "Teammate"
	teammateEntryAnnotation = "orka.ai/teammate-entry"
	teammateTaskLabel       = "orka.ai/teammate"

	teammateTurnCancelMessage = "cancelled"
	teammateTurnNamePrefix    = "teammate-turn-"
	teammateUsageMaxGets      = 64

	errTeammateTurnAction = "this action is not available for a Teammate turn; read replies from the Teammate messages route"
	errTeammateTurnReason = "a reason cannot be recorded on a Teammate turn"
)

var errTeammateTurnUnverified = errors.New("teammate turn verifier failed")

var teammateTurnOwnerActions = map[string]bool{
	"getTask":            true,
	"getTaskChildren":    true,
	"listTaskApprovals":  true,
	"decideTaskApproval": true,
	"listTaskEvents":     true,
	"streamTaskEvents":   true,
	"cancelTask":         true,
}

type TeammateTurn struct {
	Namespace    string
	TaskName     string
	TaskUID      string
	TeammateName string
	TeammateUID  string
	EntryID      string
}

type TeammateTurnVerifier interface {
	VerifyTeammateTurnOwner(ctx context.Context, caller *UserInfo, turn TeammateTurn) (bool, error)
}

func teammateOwnerReference(ref *metav1.OwnerReference) bool {
	group, _, _ := strings.Cut(ref.APIVersion, "/")
	return ref.Kind == teammateOwnerKind && group == corev1alpha1.GroupVersion.Group
}

func teammateTurnTask(task *corev1alpha1.Task) bool {
	if task == nil {
		return false
	}
	if _, ok := task.Annotations[teammateEntryAnnotation]; ok {
		return true
	}
	if _, ok := task.Labels[teammateTaskLabel]; ok {
		return true
	}
	for i := range task.OwnerReferences {
		if teammateOwnerReference(&task.OwnerReferences[i]) {
			return true
		}
	}
	return false
}

func teammateTurnOf(task *corev1alpha1.Task) (TeammateTurn, bool) {
	turn := TeammateTurn{
		Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID),
		EntryID: strings.TrimSpace(task.Annotations[teammateEntryAnnotation]),
	}
	owners := 0
	for i := range task.OwnerReferences {
		if ref := &task.OwnerReferences[i]; teammateOwnerReference(ref) {
			owners++
			turn.TeammateName, turn.TeammateUID = ref.Name, string(ref.UID)
		}
	}
	return turn, owners == 1 && turn.TaskUID != "" && turn.EntryID != "" && turn.TeammateName != "" && turn.TeammateUID != ""
}

func teammatePersonalCaller(ui *UserInfo) bool {
	return ui != nil && ui.ContextToken == nil &&
		(ui.AuthType == AuthTypeOIDC || ui.AuthType == AuthTypeGitHubSession) &&
		strings.TrimSpace(ui.Issuer) != "" && strings.TrimSpace(ui.Subject) != ""
}

func (h *Handlers) teammateTurnOwned(ctx context.Context, ui *UserInfo, task *corev1alpha1.Task) bool {
	if h.teammateTurns == nil || !teammatePersonalCaller(ui) {
		return false
	}
	turn, ok := teammateTurnOf(task)
	if !ok {
		return false
	}
	owned, err := h.teammateTurns.VerifyTeammateTurnOwner(ctx, ui, turn)
	if err != nil {
		log.Error(errTeammateTurnUnverified, "hiding a Teammate turn whose owner could not be verified")
		return false
	}
	return owned
}

func (h *Handlers) teammateTaskHidden(ctx context.Context, ui *UserInfo, task *corev1alpha1.Task) bool {
	return teammateTurnTask(task) && !h.teammateTurnOwned(ctx, ui, task)
}

func (h *Handlers) authorizeTeammateTurn(ctx context.Context, ui *UserInfo, action string, task *corev1alpha1.Task) error {
	if !teammateTurnTask(task) {
		return nil
	}
	if !h.teammateTurnOwned(ctx, ui, task) {
		return fiber.NewError(fiber.StatusNotFound, "task not found")
	}
	if !teammateTurnOwnerActions[action] {
		return fiber.NewError(fiber.StatusForbidden, errTeammateTurnAction)
	}
	return nil
}

func (h *Handlers) withoutHiddenTeammateTurns(c fiber.Ctx, tasks []*corev1alpha1.Task) []*corev1alpha1.Task {
	ctx, ui := c.Context(), GetUserInfo(c)
	return slices.DeleteFunc(tasks, func(task *corev1alpha1.Task) bool {
		return h.teammateTaskHidden(ctx, ui, task)
	})
}

func (h *Handlers) hideTeammateUsage(c fiber.Ctx, teams []string, data *store.UsageData) error {
	ctx, ui := c.Context(), GetUserInfo(c)
	mayOwn := h.teammateTurns != nil && teammatePersonalCaller(ui)
	hide := func(namespace, uid string) {
		if data.HiddenTasks == nil {
			data.HiddenTasks = map[string]bool{}
		}
		data.HiddenTasks[namespace+"/"+uid] = true
	}
	privateRows := map[string]bool{}
	unresolved := make(map[string]map[string]string, len(teams))
	for i := range data.Tasks {
		row := &data.Tasks[i]
		if data.HiddenTasks[row.Namespace+"/"+row.TaskUID] {
			continue
		}
		private := row.TeammateTurn || strings.HasPrefix(row.TaskName, teammateTurnNamePrefix)
		if private {
			privateRows[row.Namespace+"/"+row.TaskUID] = true
		}
		if !mayOwn && private {
			hide(row.Namespace, row.TaskUID)
			continue
		}
		if unresolved[row.Namespace] == nil {
			unresolved[row.Namespace] = map[string]string{}
		}
		unresolved[row.Namespace][row.TaskUID] = row.TaskName
	}
	owned := map[string]bool{}
	for _, team := range teams {
		names := unresolved[team]
		tasks, err := h.liveUsageTasks(ctx, team, names)
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, "failed to verify usage task access")
		}
		for _, task := range tasks {
			uid := string(task.UID)
			if _, reported := names[uid]; !reported || !teammateTurnTask(task) {
				continue
			}
			if h.teammateTurnOwned(ctx, ui, task) {
				owned[team+"/"+uid] = true
			} else {
				hide(team, uid)
			}
		}
	}
	for namespace, names := range unresolved {
		for uid := range names {
			if privateRows[namespace+"/"+uid] && !owned[namespace+"/"+uid] {
				hide(namespace, uid)
			}
		}
	}
	return nil
}

func (h *Handlers) liveUsageTasks(ctx context.Context, namespace string, names map[string]string) ([]*corev1alpha1.Task, error) {
	if len(names) == 0 {
		return nil, nil
	}
	byName := len(names) <= teammateUsageMaxGets
	for _, name := range names {
		byName = byName && name != ""
	}
	if !byName {
		list, shared := &corev1alpha1.TaskList{}, true
		if err := h.client.List(ctx, list, &client.ListOptions{Namespace: namespace, UnsafeDisableDeepCopy: &shared}); err != nil {
			return nil, err
		}
		tasks := make([]*corev1alpha1.Task, len(list.Items))
		for i := range list.Items {
			tasks[i] = &list.Items[i]
		}
		return tasks, nil
	}
	tasks := make([]*corev1alpha1.Task, 0, len(names))
	for _, name := range names {
		task := &corev1alpha1.Task{}
		err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, task)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err == nil {
			tasks = append(tasks, task)
		}
	}
	return tasks, nil
}

func teammateStreamCaller(ui *UserInfo) *UserInfo {
	if ui == nil {
		return nil
	}
	caller := *ui
	caller.Username = strings.Clone(ui.Username)
	caller.UID = strings.Clone(ui.UID)
	caller.Namespace = strings.Clone(ui.Namespace)
	caller.Subject = strings.Clone(ui.Subject)
	caller.Email = strings.Clone(ui.Email)
	caller.Issuer = strings.Clone(ui.Issuer)
	return &caller
}

func teammateTurnView(task *corev1alpha1.Task) *corev1alpha1.Task {
	view := &corev1alpha1.Task{
		TypeMeta: task.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name: task.Name, Namespace: task.Namespace, UID: task.UID,
			ResourceVersion: task.ResourceVersion, Generation: task.Generation,
			CreationTimestamp: task.CreationTimestamp, DeletionTimestamp: task.DeletionTimestamp.DeepCopy(),
		},
		Spec: corev1alpha1.TaskSpec{Type: task.Spec.Type},
		Status: corev1alpha1.TaskStatus{
			Phase: task.Status.Phase, Attempts: task.Status.Attempts,
			StartTime: task.Status.StartTime.DeepCopy(), CompletionTime: task.Status.CompletionTime.DeepCopy(),
		},
	}
	if ref := task.Spec.AgentRef; ref != nil {
		view.Spec.AgentRef = &corev1alpha1.AgentReference{Name: ref.Name, Namespace: ref.Namespace}
	}
	for i := range task.Status.Conditions {
		condition := &task.Status.Conditions[i]
		view.Status.Conditions = append(view.Status.Conditions, metav1.Condition{
			Type: condition.Type, Status: condition.Status, Reason: condition.Reason,
			ObservedGeneration: condition.ObservedGeneration, LastTransitionTime: condition.LastTransitionTime,
		})
	}
	if wait := task.Status.Wait; wait != nil {
		view.Status.Wait = &corev1alpha1.TaskWaitStatus{
			State: wait.State, Kind: wait.Kind, References: slices.Clone(wait.References),
			Attempt: wait.Attempt, RequestedAt: wait.RequestedAt, Deadline: wait.Deadline,
		}
	}
	return view
}

func visibleTaskView(task *corev1alpha1.Task) *corev1alpha1.Task {
	if teammateTurnTask(task) {
		return teammateTurnView(task)
	}
	return task
}

func teammateTurnEventResponse(event store.ExecutionEvent) ExecutionEventResponse {
	full := NewExecutionEventResponse(event)
	return ExecutionEventResponse{
		ID: full.ID, Namespace: full.Namespace, StreamType: full.StreamType, StreamID: full.StreamID,
		Seq: full.Seq, Type: full.Type, Severity: full.Severity,
		TaskName: full.TaskName, AgentName: full.AgentName, ToolName: full.ToolName, ToolCallID: full.ToolCallID,
		Provider: full.Provider, Model: full.Model,
		InputTokens: full.InputTokens, OutputTokens: full.OutputTokens, CachedInputTokens: full.CachedInputTokens,
		ContextWindowUsed: full.ContextWindowUsed, ContextWindowSize: full.ContextWindowSize,
		CreatedAt: full.CreatedAt,
	}
}

func writeTeammateTurnEventSSEFrame(w *bufio.Writer, event store.ExecutionEvent) bool {
	return writeExecutionEventResponseSSEFrame(w, teammateTurnEventResponse(event))
}
