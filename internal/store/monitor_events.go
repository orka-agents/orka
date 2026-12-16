package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

const (
	RepositoryMonitorDecisionAccepted = "accepted"
	RepositoryMonitorDecisionRefused  = "refused"
	RepositoryMonitorDecisionHeld     = "held"
	RepositoryMonitorDecisionBlocked  = "blocked"
	RepositoryMonitorDecisionActed    = "acted"
	RepositoryMonitorDecisionFailed   = "failed"

	RepositoryMonitorEventDecisionField = "decision"
	RepositoryMonitorEventReasonField   = "reason"
	RepositoryMonitorEventPolicyField   = "policy"

	repositoryMonitorEventCommandIDField = "commandEventID"
	repositoryMonitorEventTaskNameField  = "taskName"
	repositoryMonitorEventOccurredAtKey  = "occurredAt"
)

const (
	RepositoryMonitorEventCommandAccepted              = "command_accepted"
	RepositoryMonitorEventCommandRejected              = "command_rejected"
	RepositoryMonitorEventCommandBlocked               = "command_blocked"
	RepositoryMonitorEventReviewRequestAccepted        = "review_request_accepted"
	RepositoryMonitorCommandRecordingInterrupted       = "command intake was interrupted before its context was stored"
	RepositoryMonitorCommandRecordingInterruptedReason = "command_recording_interrupted"
)

var repositoryMonitorEventDecisions = map[string]string{
	RepositoryMonitorEventCommandAccepted:       RepositoryMonitorDecisionAccepted,
	RepositoryMonitorEventReviewRequestAccepted: RepositoryMonitorDecisionAccepted,
	"command_run_queued":                        RepositoryMonitorDecisionAccepted,
	"exact_event_run_queued":                    RepositoryMonitorDecisionAccepted,
	"pause_label_changed":                       RepositoryMonitorDecisionAccepted,
	"review_task_created":                       RepositoryMonitorDecisionAccepted,
	"repair_task_created":                       RepositoryMonitorDecisionAccepted,
	"issue_action_task_created":                 RepositoryMonitorDecisionAccepted,
	"update_branch_started":                     RepositoryMonitorDecisionAccepted,

	RepositoryMonitorEventCommandRejected: RepositoryMonitorDecisionRefused,
	"issue_action_refused":                RepositoryMonitorDecisionRefused,
	"pause_label_rejected":                RepositoryMonitorDecisionRefused,
	"repair_refused":                      RepositoryMonitorDecisionRefused,
	"review_result_rejected":              RepositoryMonitorDecisionRefused,

	"item_skipped":              RepositoryMonitorDecisionHeld,
	"issue_action_skipped":      RepositoryMonitorDecisionHeld,
	"review_publish_skipped":    RepositoryMonitorDecisionHeld,
	"review_verdict_downgraded": RepositoryMonitorDecisionHeld,
	"review_verdict_escalated":  RepositoryMonitorDecisionHeld,
	"review_failed_repeatedly":  RepositoryMonitorDecisionHeld,

	RepositoryMonitorEventCommandBlocked: RepositoryMonitorDecisionBlocked,
	"command_target_blocked":             RepositoryMonitorDecisionBlocked,
	"issue_action_blocked":               RepositoryMonitorDecisionBlocked,
	"repair_blocked":                     RepositoryMonitorDecisionBlocked,
	"repair_withdrawn":                   RepositoryMonitorDecisionBlocked,

	"issue_action_recorded":    RepositoryMonitorDecisionActed,
	"repair_succeeded":         RepositoryMonitorDecisionActed,
	"review_publish_succeeded": RepositoryMonitorDecisionActed,
	"review_publish_updated":   RepositoryMonitorDecisionActed,
	"update_branch_succeeded":  RepositoryMonitorDecisionActed,

	"repair_failed":         RepositoryMonitorDecisionFailed,
	"review_publish_failed": RepositoryMonitorDecisionFailed,
	"run_failed":            RepositoryMonitorDecisionFailed,
	"update_branch_failed":  RepositoryMonitorDecisionFailed,
}

func RepositoryMonitorEventDecision(eventType string) string {
	return repositoryMonitorEventDecisions[strings.TrimSpace(eventType)]
}

type RepositoryMonitorEventInput struct {
	ID               string
	MonitorNamespace string
	MonitorName      string
	RunID            string
	ItemKind         string
	ItemNumber       int64
	ItemSHA          string
	EventType        string
	Actor            string
	Summary          string
	Metadata         map[string]any
	Policy           string
}

func NewRepositoryMonitorCommandDecision(command *CommandEvent, eventType, outcome, reason, policy string) (*MonitorEvent, error) {
	metadata := map[string]any{
		repositoryMonitorEventCommandIDField: command.ID,
		"intent":                             command.Intent,
		"source":                             command.Source,
		"sender":                             command.Author,
	}
	if reason != "" {
		metadata[RepositoryMonitorEventReasonField] = reason
		metadata["permission"] = command.Permission
	}
	itemSHA := strings.TrimSpace(command.HeadSHA)
	if itemSHA == "" {
		itemSHA = strings.TrimSpace(command.IssueSnapshotDigest)
	}
	actor := "github-webhook"
	if command.Source == "api" {
		actor = "orka-api"
	}
	return NewRepositoryMonitorEvent(RepositoryMonitorEventInput{
		ID:               RepositoryMonitorEventID(command.MonitorNamespace, command.MonitorName, command.Kind, command.Number, itemSHA, eventType, command.ID),
		MonitorNamespace: command.MonitorNamespace,
		MonitorName:      command.MonitorName,
		ItemKind:         command.Kind,
		ItemNumber:       command.Number,
		ItemSHA:          itemSHA,
		EventType:        eventType,
		Actor:            actor,
		Summary:          fmt.Sprintf("Command %s %s %s", command.ID, command.Intent, outcome),
		Metadata:         metadata,
		Policy:           policy,
	})
}

func NewRepositoryMonitorEvent(input RepositoryMonitorEventInput) (*MonitorEvent, error) {
	metadata := maps.Clone(input.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	decision := RepositoryMonitorEventDecision(input.EventType)
	if decision != "" {
		metadata[RepositoryMonitorEventDecisionField] = decision
	}
	policy := strings.TrimSpace(input.Policy)
	if policy != "" {
		metadata[RepositoryMonitorEventPolicyField] = policy
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(input.ID)
	if id == "" {
		var occurrence []string
		taskName := repositoryMonitorEventMetadataString(metadata, repositoryMonitorEventTaskNameField)
		switch {
		case decision == RepositoryMonitorDecisionHeld || decision == RepositoryMonitorDecisionRefused:
			occurrence = []string{
				repositoryMonitorEventMetadataString(metadata, RepositoryMonitorEventReasonField),
				policy,
				repositoryMonitorEventMetadataString(metadata, repositoryMonitorEventCommandIDField),
				taskName,
			}
			if occurredAt := repositoryMonitorEventMetadataString(metadata, repositoryMonitorEventOccurredAtKey); occurredAt != "" {
				occurrence = append(occurrence, occurredAt)
			}
		case decision == RepositoryMonitorDecisionAccepted && taskName != "":
			occurrence = []string{input.RunID, taskName}
		default:
			occurrence = []string{input.RunID, input.Summary, string(metadataJSON)}
		}
		id = RepositoryMonitorEventID(input.MonitorNamespace, input.MonitorName, input.ItemKind, input.ItemNumber, input.ItemSHA, input.EventType, occurrence...)
	}
	return &MonitorEvent{
		ID:               id,
		MonitorNamespace: input.MonitorNamespace,
		MonitorName:      input.MonitorName,
		RunID:            input.RunID,
		ItemKind:         input.ItemKind,
		ItemNumber:       input.ItemNumber,
		ItemSHA:          input.ItemSHA,
		EventType:        input.EventType,
		Actor:            input.Actor,
		Summary:          input.Summary,
		MetadataJSON:     string(metadataJSON),
	}, nil
}

func RepositoryMonitorEventID(namespace, monitorName, itemKind string, itemNumber int64, itemSHA, eventType string, occurrence ...string) string {
	hash := sha256.New()
	parts := append([]string{namespace, monitorName, itemKind, strconv.FormatInt(itemNumber, 10), itemSHA, eventType}, occurrence...)
	for _, part := range parts {
		_, _ = fmt.Fprintf(hash, "%d:%s|", len(part), part)
	}
	return "mevt-" + hex.EncodeToString(hash.Sum(nil))[:32]
}

type RepositoryMonitorEventWriter interface {
	CreateMonitorEvent(ctx context.Context, event *MonitorEvent) error
}

func RecordRepositoryMonitorEvent(ctx context.Context, writer RepositoryMonitorEventWriter, event *MonitorEvent) error {
	if err := writer.CreateMonitorEvent(ctx, event); err != nil && !IsDuplicateCreate(err) {
		return err
	}
	return nil
}

func repositoryMonitorEventMetadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}
