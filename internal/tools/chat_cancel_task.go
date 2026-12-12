/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type TaskCancellation struct {
	Phase     string `json:"phase"`
	Requested bool   `json:"requested"`
	Message   string `json:"message"`
}

type TaskCanceller func(ctx context.Context, task *corev1alpha1.Task, reason string) (TaskCancellation, *ChatToolError)

type ChatCancelTaskTool struct{}

func (t *ChatCancelTaskTool) Name() string { return cancelTaskToolName }

func (t *ChatCancelTaskTool) Description() string {
	return "Cancel a pending or running task. Orka stops it and marks it Cancelled; its result, artifacts and events are kept. " +
		"Use when a task is stuck, no longer needed, or the user asks to cancel it."
}

func (t *ChatCancelTaskTool) Parameters() json.RawMessage {
	return mustMarshalSchema(map[string]any{
		jsonSchemaTypeField: jsonSchemaTypeObject,
		jsonSchemaPropertiesField: map[string]any{
			nameField:      map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: taskNameDescription},
			namespaceField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: namespaceDescription},
			reasonField: map[string]any{
				jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "Why the task is cancelled (optional, shown in the task status)",
				jsonSchemaMaxLengthField: MaxTaskCancelReasonLength,
			},
		},
		jsonSchemaRequiredField: []string{nameField},
	})
}

func (t *ChatCancelTaskTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	tc := GetToolContext(ctx)
	if tc == nil {
		return ChatToolErrorResult(internalErrorType, "missing tool context", "")
	}
	if tc.CancelTask == nil {
		return ChatToolErrorResult("authorization_failed", "task cancellation is not available in this context", "")
	}

	var a map[string]any
	if err := json.Unmarshal(args, &a); err != nil {
		return ChatToolErrorResult(invalidArgumentsErrorType, fmt.Sprintf("failed to parse arguments: %v", err), "Ensure arguments are valid JSON")
	}

	name := chatGetStringArg(a, nameField)
	if name == "" {
		return ChatToolErrorResult(invalidArgumentsErrorType, "name is required", "Provide the task name")
	}
	namespace := chatGetStringArgDefault(a, namespaceField, tc.Namespace)
	reason := chatGetStringArg(a, reasonField)
	if utf8.RuneCountInString(reason) > MaxTaskCancelReasonLength {
		return ChatToolErrorResult(invalidArgumentsErrorType, fmt.Sprintf("reason must be at most %d characters", MaxTaskCancelReasonLength), "Shorten the reason")
	}

	task := &corev1alpha1.Task{}
	if err := tc.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, task); err != nil {
		return classifyChatK8sErr(err)
	}
	cancelled, toolErr := tc.CancelTask(ctx, task, reason)
	if toolErr != nil {
		return ChatToolErrorResult(toolErr.Type, toolErr.Message, toolErr.Suggestion)
	}
	return ChatToolSuccess(map[string]any{
		nameField: task.Name, namespaceField: task.Namespace,
		"phase": cancelled.Phase, "requested": cancelled.Requested, messageField: cancelled.Message,
	})
}
