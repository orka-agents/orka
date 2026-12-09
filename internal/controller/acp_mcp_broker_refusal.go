/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/tools"
	workerexecutor "github.com/orka-agents/orka/internal/worker"
)

const (
	acpMCPValidationRefusalRecordTimeout = 10 * time.Second
	acpMCPLogKeyCode                     = "code"
)

type acpMCPTaskStateError struct {
	code      harnessv2.MCPBrokerErrorCode
	task      *corev1alpha1.Task
	execution *corev1alpha1.TaskExecutionStatus
	cause     error
}

func newACPMCPTaskStateError(code harnessv2.MCPBrokerErrorCode, task *corev1alpha1.Task, execution *corev1alpha1.TaskExecutionStatus, cause error) error {
	return &acpMCPTaskStateError{code: code, task: task, execution: execution, cause: cause}
}

func (e *acpMCPTaskStateError) Error() string { return e.cause.Error() }

func (e *acpMCPTaskStateError) Unwrap() error { return e.cause }

func (e *acpMCPTaskStateError) attributedTask(request harnessv2.MCPBrokerCallRequest, authenticatedPoolUID string) *ACPMCPAuthenticatedTask {
	if e == nil || e.task == nil || e.execution == nil || authenticatedPoolUID == "" ||
		e.task.Namespace != request.Namespace || string(e.task.UID) != string(request.Metadata.TaskUID) ||
		e.execution.RuntimePoolUID != authenticatedPoolUID {
		return nil
	}
	return &ACPMCPAuthenticatedTask{Name: e.task.Name, Namespace: e.task.Namespace, UID: string(e.task.UID)}
}

type acpMCPBrokerOutcome struct {
	http.ResponseWriter
	status   int
	code     harnessv2.MCPBrokerErrorCode
	cause    error
	task     *ACPMCPAuthenticatedTask
	response *harnessv2.MCPBrokerCallResponse
}

func (o *acpMCPBrokerOutcome) refuse(status int, code harnessv2.MCPBrokerErrorCode, message string, cause error) {
	o.cause = cause
	writeACPMCPError(o, status, code, message)
}

func acpMCPRefusalLogCause(err error) string {
	return acpApprovalFailureDetail(workerexecutor.ToolErrorDiagnostic(err))
}

func (b *ACPMCPBroker) observeOutcome(ctx context.Context, outcome *acpMCPBrokerOutcome, request *harnessv2.MCPBrokerCallRequest) {
	if outcome == nil || request == nil {
		return
	}
	logger := log.FromContext(ctx)
	taskName := ""
	if outcome.task != nil {
		taskName = outcome.task.Name
	}
	if outcome.code != "" {
		keysAndValues := []any{
			acpMCPLogKeyCode, string(outcome.code), acpCancelLogKeyStatus, outcome.status, "tool", request.Call.ToolName,
			"namespace", request.Namespace, acpCancelLogKeyTask, taskName, "taskUID", string(request.Metadata.TaskUID),
		}
		if outcome.cause != nil {
			keysAndValues = append(keysAndValues, "cause", acpMCPRefusalLogCause(outcome.cause))
		}
		if outcome.code.BeforeExecution() {
			logger.Info("ACP MCP broker refused a tool call", keysAndValues...)
		} else {
			logger.Info("ACP MCP broker tool call failed after it may have run", keysAndValues...)
		}
	}
	if request.Call.ToolName != tools.RunValidationToolName || outcome.task == nil || b.ValidationRefusals == nil || b.ValidationReader == nil {
		return
	}
	var code, reason string
	switch {
	case outcome.code != "" && outcome.code.BeforeExecution():
		code, reason = string(outcome.code), outcome.code.Reason()
	case outcome.code != "":
		return
	case outcome.response != nil && outcome.response.IsError:
		var refused bool
		if code, reason, refused = tools.RunValidationRefusalFromResult(outcome.response.Result); !refused {
			return
		}
	default:
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpMCPValidationRefusalRecordTimeout)
	defer cancel()
	if err := tools.RecordRepositoryValidationRefusal(recordCtx, b.ValidationRefusals, b.ValidationReader,
		outcome.task.Namespace, outcome.task.Name, outcome.task.UID, code, reason); err != nil {
		logger.Error(err, "failed to record the run_validation refusal", acpCancelLogKeyTask, outcome.task.Name, acpMCPLogKeyCode, code)
	}
}
