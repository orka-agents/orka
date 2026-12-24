/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workerenv"
)

type DeleteAgentTool struct {
	k8sClient client.Client
}

type DeleteAgentArgs struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

type DeleteAgentResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func NewDeleteAgentTool(k8sClient client.Client) *DeleteAgentTool {
	return &DeleteAgentTool{
		k8sClient: k8sClient,
	}
}

const deleteAgentToolName = "delete_agent"

func (t *DeleteAgentTool) Name() string {
	return deleteAgentToolName
}

func (t *DeleteAgentTool) Description() string {
	return "Delete an agent this task created with create_agent. Removes the Agent CR from the cluster."
}

func (t *DeleteAgentTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {
				"type": "string",
				"description": "Name of the agent to delete"
			},
			"namespace": {
				"type": "string",
				"description": "Namespace (defaults to current task namespace)"
			}
		},
		"required": ["name"]
	}`)
}

func (t *DeleteAgentTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var a DeleteAgentArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("failed to parse args: %w", err)
	}

	if a.Name == "" {
		return "", fmt.Errorf("agent name is required")
	}

	namespace := a.Namespace
	if namespace == "" {
		namespace = os.Getenv(envOrkaTaskNamespace)
	}
	if namespace == "" {
		namespace = defaultNamespace
	}

	var agent corev1alpha1.Agent
	if err := t.k8sClient.Get(ctx, types.NamespacedName{
		Name:      a.Name,
		Namespace: namespace,
	}, &agent); err != nil {
		return "", fmt.Errorf("failed to get agent %s/%s: %w", namespace, a.Name, err)
	}

	if currentTask := os.Getenv(envOrkaTaskName); currentTask != "" && !agentCreatedByTask(&agent, currentTask, os.Getenv(workerenv.TaskUID)) {
		return "", fmt.Errorf("cannot delete agent %s/%s: it was not created by the current task %q", namespace, a.Name, currentTask)
	}

	if err := t.k8sClient.Delete(ctx, &agent, client.Preconditions{UID: &agent.UID}); err != nil {
		return "", fmt.Errorf("failed to delete agent %s/%s: %w", namespace, a.Name, err)
	}

	result := DeleteAgentResult{
		Name:   a.Name,
		Status: deletedStatusString,
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("failed to marshal result: %w", err)
	}
	return string(resultJSON), nil
}

func agentCreatedByTask(agent *corev1alpha1.Agent, taskName, taskUID string) bool {
	owner := metav1.GetControllerOf(agent)
	return owner != nil && owner.APIVersion == corev1alpha1.GroupVersion.String() && owner.Kind == taskKindString &&
		owner.Name == taskName && (taskUID == "" || string(owner.UID) == taskUID)
}
