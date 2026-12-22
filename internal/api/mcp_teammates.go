/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

//nolint:goconst // Keep MCP wire field names and JSON Schema keywords literal to match the protocol.
package api

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/gofiber/fiber/v3"

	"github.com/orka-agents/orka/internal/redact"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	mcpToolGetTeammate          = "get_teammate"
	mcpToolListTeammateMessages = "list_teammate_messages"
	mcpToolSendTeammateMessage  = "send_teammate_message"
)

var (
	mcpTeammateNameProperty = map[string]any{"type": "string", "maxLength": 253, "description": "Teammate name."}
	mcpTeammateUIDProperty  = map[string]any{
		"type": "string", "minLength": 1, "maxLength": teammateUIDLimit,
		"description": "Teammate uid from get_teammate. Keep the same value across retries.",
	}
)

func (m *mcpServer) toolDefinitions() []mcpToolDefinition {
	definitions := mcpToolDefinitions()
	if m.teammates {
		definitions = append(definitions, mcpTeammateToolDefinitions()...)
	}
	return definitions
}

func (m *mcpServer) toolByName(name string) (mcpToolDefinition, bool) {
	for _, tool := range m.toolDefinitions() {
		if tool.Name == name {
			return tool, true
		}
	}
	return mcpToolDefinition{}, false
}

func mcpTeammateToolDefinitions() []mcpToolDefinition {
	return []mcpToolDefinition{
		{
			Name: mcpToolGetTeammate, Title: "Get an Orka Teammate",
			Description: "Show a Teammate's uid, conditions, generations, active entry, queue count and last wake. The other Teammate tools need this uid.",
			InputSchema: objectSchema([]string{"name"}, map[string]any{
				"name": mcpTeammateNameProperty, "namespace": mcpNamespaceProperty,
			}),
			Annotations: readOnlyToolAnnotations("Get an Orka Teammate"),
			REST:        []string{"GET /api/v1/teammates/:name"},
			run:         (*mcpServer).toolGetTeammate,
		},
		{
			Name: mcpToolListTeammateMessages, Title: "Read a Teammate conversation",
			Description: "Read the private conversation with a Teammate you own, oldest message first. Pass next as after to " +
				"continue. Lower limit if a page is too large. Credential-like values are redacted.",
			InputSchema: objectSchema([]string{"name", taskUIDQueryParam}, map[string]any{
				"name": mcpTeammateNameProperty, "namespace": mcpNamespaceProperty, taskUIDQueryParam: mcpTeammateUIDProperty,
				"after": map[string]any{
					"type": "string", "maxLength": teammateCursorLimit,
					"description": "Message id to read after. Omit to start at the oldest retained message.",
				},
				mcpFieldLimit: mcpLimitProperty,
			}),
			Annotations: readOnlyToolAnnotations("Read a Teammate conversation"),
			REST:        []string{"GET /api/v1/teammates/:name/messages"},
			run:         (*mcpServer).toolListTeammateMessages,
		},
		{
			Name: mcpToolSendTeammateMessage, Title: "Send a message to a Teammate",
			Description: "Send a message to a Teammate you own. Returns a receipt; read the reply with list_teammate_messages. " +
				"Retry with the same uid, text, and idempotencyKey to recover the original receipt.",
			InputSchema: objectSchema([]string{"name", taskUIDQueryParam, "text", "idempotencyKey"}, map[string]any{
				"name": mcpTeammateNameProperty, "namespace": mcpNamespaceProperty, taskUIDQueryParam: mcpTeammateUIDProperty,
				"text": map[string]any{"type": "string", "minLength": 1, "maxLength": teammateMessageTextLimit, "description": "Message text."},
				"idempotencyKey": map[string]any{
					"type": "string", "minLength": 1, "maxLength": teammateIdempotencyKeyLimit,
					"description": "Unique key for this message. Reuse it only to retry the same text.",
				},
			}),
			Annotations: mutatingToolAnnotations("Send a message to a Teammate", false, true),
			REST:        []string{"POST /api/v1/teammates/:name/messages"},
			run:         (*mcpServer).toolSendTeammateMessage,
		},
	}
}

func mcpTeammatePath(name string) string { return "/api/v1/teammates/" + name }

func validateMCPTeammateUID(uid string) error {
	if uid == "" {
		return mcpArgumentError("uid is required; read it with get_teammate")
	}
	if !validTeammateToken(uid, teammateUIDLimit) {
		return mcpArgumentError("uid is invalid")
	}
	return nil
}

func (m *mcpServer) toolGetTeammate(call *mcpCall, raw json.RawMessage) (any, error) {
	var args mcpNamedArgs
	if err := decodeMCPArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := args.validate("name"); err != nil {
		return nil, err
	}
	var response teammateStatusResponse
	if err := m.restJSON(call.c, fiber.MethodGet, mcpTeammatePath(args.Name), mcpNamespaceQuery(args.Namespace), nil, &response); err != nil {
		return nil, err
	}
	for i := range response.Status.Conditions {
		condition := &response.Status.Conditions[i]
		condition.Message = mcpSafeText(condition.Message, mcpMaxStatusMessage)
	}
	return response, nil
}

func (m *mcpServer) toolListTeammateMessages(call *mcpCall, raw json.RawMessage) (any, error) {
	var args struct {
		mcpNamedArgs
		UID   string `json:"uid"`
		After string `json:"after"`
		Limit mcpInt `json:"limit"`
	}
	if err := decodeMCPArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := args.validate("name"); err != nil {
		return nil, err
	}
	if err := validateMCPTeammateUID(args.UID); err != nil {
		return nil, err
	}
	if !validTeammateToken(args.After, teammateCursorLimit) {
		return nil, mcpArgumentError("after is invalid")
	}
	limit, err := args.Limit.bounded(mcpFieldLimit, 1, mcpMaxListLimit, mcpDefaultListLimit)
	if err != nil {
		return nil, err
	}
	query := mcpTaskUIDQuery(args.Namespace, args.UID)
	query.Set(mcpFieldLimit, strconv.FormatInt(limit, 10))
	if args.After != "" {
		query.Set("after", args.After)
	}
	var response teammateMessagesResponse
	if err := m.restJSON(call.c, fiber.MethodGet, mcpTeammatePath(args.Name)+"/messages", query, nil, &response); err != nil {
		return nil, err
	}
	for i := range response.Messages {
		response.Messages[i].Text = redact.SensitiveText(response.Messages[i].Text)
	}
	return response, nil
}

func (m *mcpServer) toolSendTeammateMessage(call *mcpCall, raw json.RawMessage) (any, error) {
	var args struct {
		mcpNamedArgs
		teammateMessageRequest
	}
	if err := decodeMCPArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := args.mcpNamedArgs.validate("name"); err != nil {
		return nil, err
	}
	if err := validateMCPTeammateUID(args.UID); err != nil {
		return nil, err
	}
	if len(args.Text) > teammateMessageTextLimit {
		return nil, mcpArgumentError(fmt.Sprintf("text must be at most %d bytes", teammateMessageTextLimit))
	}
	var receipt storagev1.TeammateReceipt
	if err := m.restJSON(call.c, fiber.MethodPost, mcpTeammatePath(args.Name)+"/messages", mcpNamespaceQuery(args.Namespace),
		args.teammateMessageRequest, &receipt); err != nil {
		return nil, err
	}
	return receipt, nil
}
