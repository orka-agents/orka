package v2

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

type MCPBrokerErrorCode string

const (
	MCPBrokerErrorUnavailable                  MCPBrokerErrorCode = "broker_unavailable"
	MCPBrokerErrorAuthenticationFailed         MCPBrokerErrorCode = "broker_authentication_failed"
	MCPBrokerErrorInvalidRequest               MCPBrokerErrorCode = "broker_invalid_request"
	MCPBrokerErrorPoolIdentityMismatch         MCPBrokerErrorCode = "broker_pool_identity_mismatch"
	MCPBrokerErrorFenceStale                   MCPBrokerErrorCode = "broker_fence_stale"
	MCPBrokerErrorPolicyStale                  MCPBrokerErrorCode = "broker_policy_stale"
	MCPBrokerErrorOperationNotAuthorized       MCPBrokerErrorCode = "broker_operation_not_authorized"
	MCPBrokerErrorPromptInactive               MCPBrokerErrorCode = "broker_prompt_inactive"
	MCPBrokerErrorTaskInactive                 MCPBrokerErrorCode = "broker_task_inactive"
	MCPBrokerErrorTaskIdentityChanged          MCPBrokerErrorCode = "broker_task_identity_changed"
	MCPBrokerErrorConnectionBindingUnavailable MCPBrokerErrorCode = "broker_connection_binding_unavailable"
	MCPBrokerErrorToolExecutionFailed          MCPBrokerErrorCode = "broker_tool_execution_failed"
	MCPBrokerErrorInvalidToolResult            MCPBrokerErrorCode = "broker_invalid_tool_result"
	MCPBrokerErrorApprovalStorageUnavailable   MCPBrokerErrorCode = "broker_approval_storage_unavailable"
	MCPBrokerErrorApprovalConflict             MCPBrokerErrorCode = "broker_approval_conflict"
	MCPBrokerErrorApprovalContinuationLost     MCPBrokerErrorCode = "broker_approval_continuation_unavailable"
	MCPBrokerErrorRejected                     MCPBrokerErrorCode = "broker_rejected"
	MCPBrokerErrorUnreachable                  MCPBrokerErrorCode = "broker_unreachable"
	MCPBrokerErrorInvalidResponse              MCPBrokerErrorCode = "broker_invalid_response"
)

var mcpBrokerErrorReasons = map[MCPBrokerErrorCode]string{
	MCPBrokerErrorUnavailable:                  "The controller MCP broker is not configured or not ready.",
	MCPBrokerErrorAuthenticationFailed:         "The controller could not authenticate this runtime session for the tool call.",
	MCPBrokerErrorInvalidRequest:               "The controller rejected the tool call request as malformed or expired.",
	MCPBrokerErrorPoolIdentityMismatch:         "The tool call did not match the runtime pool identity it authenticated as.",
	MCPBrokerErrorFenceStale:                   "The runtime session fence no longer matches the controller's record for this Task.",
	MCPBrokerErrorPolicyStale:                  "The Task's tool policy changed after this prompt started.",
	MCPBrokerErrorOperationNotAuthorized:       "The controller did not accept this call's operation authorization.",
	MCPBrokerErrorPromptInactive:               "The prompt that made this call is no longer active for the Task.",
	MCPBrokerErrorTaskInactive:                 "The Task is no longer running, so it may not call tools.",
	MCPBrokerErrorTaskIdentityChanged:          "The Task's execution identity changed, so this runtime session may no longer call tools for it.",
	MCPBrokerErrorConnectionBindingUnavailable: "The tool's connection binding could not be resolved.",
	MCPBrokerErrorToolExecutionFailed:          "The controller failed to execute the tool, and the tool returned no result.",
	MCPBrokerErrorInvalidToolResult:            "The tool returned a result the controller could not accept.",
	MCPBrokerErrorApprovalStorageUnavailable:   "The approval record for this call could not be stored or read.",
	MCPBrokerErrorApprovalConflict:             "This call conflicts with a previously approved call.",
	MCPBrokerErrorApprovalContinuationLost:     "The approved call could not be continued and must not be repeated.",
	MCPBrokerErrorRejected:                     "The controller rejected the tool call without a recognized reason.",
	MCPBrokerErrorUnreachable:                  "The controller MCP broker could not be reached.",
	MCPBrokerErrorInvalidResponse:              "The controller MCP broker returned an invalid response.",
}

func (c MCPBrokerErrorCode) Known() bool {
	_, ok := mcpBrokerErrorReasons[c]
	return ok
}

func (c MCPBrokerErrorCode) Reason() string {
	if reason, ok := mcpBrokerErrorReasons[c]; ok {
		return reason
	}
	return mcpBrokerErrorReasons[MCPBrokerErrorRejected]
}

func (c MCPBrokerErrorCode) Retryable() bool {
	switch c {
	case MCPBrokerErrorUnavailable, MCPBrokerErrorFenceStale,
		MCPBrokerErrorPromptInactive, MCPBrokerErrorPolicyStale, MCPBrokerErrorTaskIdentityChanged, MCPBrokerErrorApprovalStorageUnavailable:
		return true
	case MCPBrokerErrorAuthenticationFailed, MCPBrokerErrorInvalidRequest,
		MCPBrokerErrorPoolIdentityMismatch, MCPBrokerErrorOperationNotAuthorized,
		MCPBrokerErrorTaskInactive, MCPBrokerErrorConnectionBindingUnavailable,
		MCPBrokerErrorToolExecutionFailed, MCPBrokerErrorInvalidToolResult, MCPBrokerErrorApprovalConflict,
		MCPBrokerErrorApprovalContinuationLost, MCPBrokerErrorRejected, MCPBrokerErrorUnreachable,
		MCPBrokerErrorInvalidResponse:
	}
	return false
}

func NormalizeMCPBrokerErrorCode(raw string) MCPBrokerErrorCode {
	code := MCPBrokerErrorCode(raw)
	if code.Known() {
		return code
	}
	return MCPBrokerErrorRejected
}

type MCPBrokerErrorBody struct {
	Error string             `json:"error"`
	Code  MCPBrokerErrorCode `json:"code,omitempty"`
}

func DecodeMCPBrokerErrorCode(body []byte) MCPBrokerErrorCode {
	var decoded MCPBrokerErrorBody
	if json.Unmarshal(body, &decoded) != nil {
		return MCPBrokerErrorRejected
	}
	return NormalizeMCPBrokerErrorCode(string(decoded.Code))
}

type MCPBrokerError struct {
	Status int
	Code   MCPBrokerErrorCode
}

func (e *MCPBrokerError) Error() string {
	if e == nil {
		return "MCP broker call failed"
	}
	return fmt.Sprintf("MCP broker call failed (%s)", NormalizeMCPBrokerErrorCode(string(e.Code)))
}

func (c MCPBrokerErrorCode) BeforeExecution() bool {
	switch c {
	case MCPBrokerErrorUnavailable, MCPBrokerErrorAuthenticationFailed, MCPBrokerErrorInvalidRequest,
		MCPBrokerErrorPoolIdentityMismatch, MCPBrokerErrorFenceStale, MCPBrokerErrorPolicyStale,
		MCPBrokerErrorOperationNotAuthorized, MCPBrokerErrorPromptInactive, MCPBrokerErrorTaskInactive,
		MCPBrokerErrorTaskIdentityChanged, MCPBrokerErrorConnectionBindingUnavailable,
		MCPBrokerErrorApprovalStorageUnavailable, MCPBrokerErrorApprovalConflict:
		return true
	case MCPBrokerErrorToolExecutionFailed, MCPBrokerErrorInvalidToolResult,
		MCPBrokerErrorApprovalContinuationLost, MCPBrokerErrorRejected, MCPBrokerErrorUnreachable,
		MCPBrokerErrorInvalidResponse:
	}
	return false
}

func (e *MCPBrokerError) Declared() bool {
	return e != nil && e.Status != 0 && e.Status != http.StatusOK &&
		NormalizeMCPBrokerErrorCode(string(e.Code)).BeforeExecution()
}

func MCPBrokerRefusalOf(err error) (MCPBrokerErrorCode, bool) {
	brokerErr, ok := errors.AsType[*MCPBrokerError](err)
	if !ok || !brokerErr.Declared() {
		return "", false
	}
	return NormalizeMCPBrokerErrorCode(string(brokerErr.Code)), true
}

func MCPBrokerErrorCodeOf(err error) (MCPBrokerErrorCode, bool) {
	brokerErr, ok := errors.AsType[*MCPBrokerError](err)
	if !ok || brokerErr == nil {
		return "", false
	}
	return NormalizeMCPBrokerErrorCode(string(brokerErr.Code)), true
}
