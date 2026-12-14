/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryValidationRefusalEventType = "validation_refused"
	repositoryValidationRefusalSummary   = "Repository validation was refused before a validation task was created"
	RepositoryValidationRefusalMaxReason = 512
	repositoryValidationRefusalMaxCode   = 64
	repositoryValidationRefusalFallback  = "validation_refused"
)

var repositoryValidationRefusalCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

type RepositoryValidationRefusal struct {
	ReviewTaskName     string `json:"reviewTaskName"`
	ReviewTaskUID      string `json:"reviewTaskUID"`
	ValidationTaskName string `json:"validationTaskName"`
	Code               string `json:"code"`
	Reason             string `json:"reason"`
}

func BoundRepositoryValidationRefusalCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) == 0 || len(code) > repositoryValidationRefusalMaxCode || !repositoryValidationRefusalCodePattern.MatchString(code) {
		return repositoryValidationRefusalFallback
	}
	return code
}

func BoundRepositoryValidationRefusalReason(reason string) string {
	reason = strings.Join(strings.Fields(redact.SensitiveText(strings.ToValidUTF8(reason, ""))), " ")
	if len(reason) <= RepositoryValidationRefusalMaxReason {
		return reason
	}
	cut := RepositoryValidationRefusalMaxReason
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

var runValidationRefusalReasons = map[string]string{
	"invalid_arguments":          "The validation command was rejected before a validation task was created.",
	"validation_not_authorized":  "This review task is not authorized to run repository validation, or its binding no longer matches the RepositoryMonitor.",
	"validation_task_conflict":   "A different validation command or task is already bound to this review.",
	runValidationWindowErrorType: "The review task did not have enough time left to run validation and report the result.",
	errTypeNotFound:              "The controller could not load the review task or its RepositoryMonitor.",
	"already_exists":             "The controller could not create the validation task.",
	"permission_denied":          "The controller was not permitted to create the validation task.",
	internalErrorType:            "The controller could not create the validation task.",
}

func RunValidationRefusalFromResult(result json.RawMessage) (string, string, bool) {
	var decoded struct {
		ErrorType string `json:"errorType"`
		Code      string `json:"code"`
	}
	if json.Unmarshal(result, &decoded) != nil {
		return "", "", false
	}
	errorType := decoded.ErrorType
	if strings.TrimSpace(errorType) == "" {
		errorType = decoded.Code
	}
	code := BoundRepositoryValidationRefusalCode(errorType)
	reason, ok := runValidationRefusalReasons[code]
	return code, reason, ok
}

func RecordRepositoryValidationRefusal(
	ctx context.Context, refusalStore RepositoryValidationBindingStore, reader client.Reader,
	namespace, reviewTaskName, reviewTaskUID, code, reason string,
) error {
	if refusalStore == nil || reader == nil {
		return fmt.Errorf("repository validation refusal store is unavailable")
	}
	parent := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: reviewTaskName}, parent); err != nil {
		return fmt.Errorf("load repository validation review task: %w", err)
	}
	event, ok := repositoryValidationRefusalEvent(parent, reviewTaskUID, code, reason)
	if !ok {
		return nil
	}
	if err := refusalStore.CreateMonitorEvent(ctx, event); err != nil {
		existing, findErr := FindRepositoryValidationRefusal(ctx, refusalStore, namespace, RepositoryValidationTaskName(parent), reviewTaskUID)
		if findErr == nil && existing != nil {
			return nil
		}
		return fmt.Errorf("persist repository validation refusal: %w", err)
	}
	return nil
}

func repositoryValidationRefusalEvent(parent *corev1alpha1.Task, reviewTaskUID, code, reason string) (*store.MonitorEvent, bool) {
	if parent == nil || parent.Namespace == "" || parent.Name == "" || string(parent.UID) == "" || string(parent.UID) != reviewTaskUID ||
		parent.Labels[labels.LabelCreatedBy] != repositoryValidationCreatedBy {
		return nil, false
	}
	monitorName := strings.TrimSpace(parent.Annotations[labels.AnnotationRepositoryMonitorName])
	runID := strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorRunID])
	itemKind := strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemKind])
	itemNumber, err := strconv.ParseInt(strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemNumber]), 10, 64)
	validationTaskName := RepositoryValidationTaskName(parent)
	if monitorName == "" || runID == "" || itemKind == "" || err != nil || itemNumber <= 0 || validationTaskName == "" {
		return nil, false
	}
	refusal := RepositoryValidationRefusal{
		ReviewTaskName: parent.Name, ReviewTaskUID: string(parent.UID), ValidationTaskName: validationTaskName,
		Code: BoundRepositoryValidationRefusalCode(code), Reason: BoundRepositoryValidationRefusalReason(reason),
	}
	metadata, err := json.Marshal(refusal)
	if err != nil {
		return nil, false
	}
	return &store.MonitorEvent{
		ID:               repositoryValidationRefusalEventID(parent.Namespace, validationTaskName),
		MonitorNamespace: parent.Namespace,
		MonitorName:      monitorName,
		RunID:            runID,
		ItemKind:         itemKind,
		ItemNumber:       itemNumber,
		ItemSHA:          strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorHeadSHA]),
		EventType:        repositoryValidationRefusalEventType,
		Actor:            repositoryValidationBindingActor,
		Summary:          repositoryValidationRefusalSummary,
		MetadataJSON:     string(metadata),
	}, true
}

func FindRepositoryValidationRefusal(
	ctx context.Context, refusalStore RepositoryValidationBindingStore, namespace, validationTaskName, reviewTaskUID string,
) (*RepositoryValidationRefusal, error) {
	if refusalStore == nil {
		return nil, fmt.Errorf("repository validation refusal store is unavailable")
	}
	namespace = strings.TrimSpace(namespace)
	validationTaskName = strings.TrimSpace(validationTaskName)
	if namespace == "" || validationTaskName == "" || strings.TrimSpace(reviewTaskUID) == "" {
		return nil, fmt.Errorf("repository validation task identity is incomplete")
	}
	filter := store.MonitorEventFilter{
		Namespace: namespace,
		ID:        repositoryValidationRefusalEventID(namespace, validationTaskName),
		EventType: repositoryValidationRefusalEventType,
		Limit:     1,
	}
	for {
		events, cursor, err := refusalStore.ListMonitorEvents(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("load repository validation refusal: %w", err)
		}
		for i := range events {
			if events[i].ID != filter.ID || events[i].EventType != repositoryValidationRefusalEventType {
				continue
			}
			var refusal RepositoryValidationRefusal
			if json.Unmarshal([]byte(events[i].MetadataJSON), &refusal) != nil ||
				refusal.ValidationTaskName != validationTaskName || refusal.ReviewTaskUID != reviewTaskUID {
				continue
			}
			refusal.Code = BoundRepositoryValidationRefusalCode(refusal.Code)
			refusal.Reason = BoundRepositoryValidationRefusalReason(refusal.Reason)
			return &refusal, nil
		}
		if cursor == "" {
			return nil, nil
		}
		filter.Cursor = cursor
	}
}

func repositoryValidationRefusalEventID(namespace, validationTaskName string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(namespace) + "\x00" + strings.TrimSpace(validationTaskName) + "\x00refused"))
	return "mevt-validation-refused-" + hex.EncodeToString(digest[:16])
}
