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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	repositoryValidationReviewBindingEventType = "validation_review_bound"
	repositoryValidationReviewBindingSummary   = "Repository validation review bound"
	repositoryValidationBindingEventType       = "validation_command_bound"
	repositoryValidationBindingSummary         = "Repository validation command bound"
	repositoryValidationBindingActor           = "controller"
	repositoryValidationDefaultCredentialKey   = "token"
	RepositoryValidationCommandSecretKey       = "command"
)

var errRepositoryValidationBindingConflict = errors.New("repository validation command binding conflict")

var errRepositoryValidationBindingMissing = errors.New("repository validation command binding is missing")

type repositoryValidationReviewBinding struct {
	MonitorUID           string `json:"monitorUID"`
	ReviewTaskName       string `json:"reviewTaskName"`
	Image                string `json:"image"`
	HeadSHA              string `json:"headSHA"`
	WorkspaceDigest      string `json:"workspaceDigest"`
	ReviewTaskSpecDigest string `json:"reviewTaskSpecDigest"`
	ValidationSettings   string `json:"validationSettings,omitempty"`
	ReviewTaskUID        string `json:"reviewTaskUID,omitempty"`
}

type repositoryValidationReviewReservation struct {
	repositoryValidationReviewBinding
	Task *repositoryValidationReservedReviewTask `json:"reservedTask,omitempty"`
}

type repositoryValidationReservedReviewTask struct {
	Spec        corev1alpha1.TaskSpec `json:"spec"`
	Annotations map[string]string     `json:"annotations"`
}

type repositoryValidationWorkspaceIdentity struct {
	Intent            corev1alpha1.WorkspaceIntent               `json:"intent"`
	GitRepo           string                                     `json:"gitRepo"`
	SourceRepository  *corev1alpha1.RepositoryIdentity           `json:"sourceRepository,omitempty"`
	Ref               string                                     `json:"ref"`
	SubPath           string                                     `json:"subPath,omitempty"`
	ReadCredentialRef *corev1alpha1.WorkspaceCredentialReference `json:"readCredentialRef,omitempty"`
}

func IsRepositoryValidationCommandBindingInvalid(err error) bool {
	return errors.Is(err, errRepositoryValidationBindingMissing) ||
		errors.Is(err, errRepositoryValidationBindingConflict)
}

type RepositoryValidationBindingStore interface {
	CreateMonitorEvent(context.Context, *store.MonitorEvent) error
	ListMonitorEvents(context.Context, store.MonitorEventFilter) ([]store.MonitorEvent, string, error)
}

func RepositoryValidationReviewBindingEvent(reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) (*store.MonitorEvent, error) {
	return repositoryValidationReviewBindingEvent(reviewTask, monitor, false)
}

func repositoryValidationReviewBindingEvent(reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, reserveTask bool) (*store.MonitorEvent, error) {
	if reviewTask == nil || monitor == nil || reviewTask.Spec.Workspace == nil {
		return nil, fmt.Errorf("review task, repository monitor, and review workspace are required")
	}
	image := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationRepositoryValidationImage])
	headSHA := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA])
	runID := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorRunID])
	itemKind := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorItemKind])
	itemNumber, err := strconv.ParseInt(strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorItemNumber]), 10, 64)
	workspaceDigest, digestErr := repositoryValidationWorkspaceDigest(reviewTask.Spec.Workspace)
	reviewTaskSpecDigest, specDigestErr := repositoryValidationReviewTaskSpecDigest(reviewTask.Spec)
	if reviewTask.Namespace == "" || reviewTask.Name == "" || monitor.Namespace != reviewTask.Namespace ||
		monitor.Name == "" || monitor.UID == "" || image == "" || headSHA == "" || runID == "" ||
		itemKind == "" || itemNumber <= 0 || err != nil || digestErr != nil || specDigestErr != nil {
		return nil, fmt.Errorf("repository validation review binding identity is incomplete")
	}
	binding := repositoryValidationReviewBinding{
		MonitorUID:           string(monitor.UID),
		ReviewTaskName:       reviewTask.Name,
		Image:                image,
		HeadSHA:              headSHA,
		WorkspaceDigest:      workspaceDigest,
		ReviewTaskSpecDigest: reviewTaskSpecDigest,
		ValidationSettings:   reviewTask.Annotations[labels.AnnotationRepositoryValidationSettings],
	}
	reservation := repositoryValidationReviewReservation{repositoryValidationReviewBinding: binding}
	if reserveTask && binding.ValidationSettings != "" && reviewTask.Annotations[labels.AnnotationMonitorReviewLabelRequest] != "" {
		reservation.Task = &repositoryValidationReservedReviewTask{Spec: reviewTask.Spec, Annotations: reviewTask.Annotations}
	}
	metadata, err := json.Marshal(reservation)
	if err != nil {
		return nil, fmt.Errorf("encode repository validation review binding: %w", err)
	}
	id := repositoryValidationReviewBindingEventID(reviewTask.Namespace, reviewTask.Name)
	if _, frozen := reviewTask.Annotations[labels.AnnotationRepositoryValidationSettings]; !frozen {
		id = legacyRepositoryValidationReviewBindingEventID(reviewTask.Namespace, reviewTask.Name, string(metadata))
	}
	return &store.MonitorEvent{
		ID:               id,
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		RunID:            runID,
		ItemKind:         itemKind,
		ItemNumber:       itemNumber,
		ItemSHA:          headSHA,
		EventType:        repositoryValidationReviewBindingEventType,
		Actor:            repositoryValidationBindingActor,
		Summary:          repositoryValidationReviewBindingSummary,
		MetadataJSON:     string(metadata),
	}, nil
}

func EnsureRepositoryValidationReviewBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, expected *store.MonitorEvent) error {
	if bindingStore == nil || expected == nil {
		return fmt.Errorf("repository validation review binding store is unavailable")
	}
	createErr := bindingStore.CreateMonitorEvent(ctx, expected)
	if createErr == nil {
		return nil
	}
	verifyErr := validateRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected)
	if verifyErr == nil || errors.Is(verifyErr, errRepositoryValidationBindingConflict) {
		return verifyErr
	}
	return fmt.Errorf("persist repository validation review binding: %v; verification failed: %w", createErr, verifyErr)
}

func FreezeRepositoryValidationReviewBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) error {
	expected, err := repositoryValidationReviewBindingEvent(reviewTask, monitor, true)
	if err != nil {
		return err
	}
	err = EnsureRepositoryValidationReviewBinding(ctx, bindingStore, expected)
	if !errors.Is(err, errRepositoryValidationBindingConflict) {
		return err
	}
	event, err := findRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected.MonitorNamespace, expected.ID)
	if err != nil {
		return err
	}
	var binding repositoryValidationReviewReservation
	if json.Unmarshal([]byte(event.MetadataJSON), &binding) != nil || binding.ValidationSettings == "" {
		return errRepositoryValidationBindingConflict
	}
	if _, err := DecodeRepositoryValidationSettings(binding.ValidationSettings); err != nil {
		return errRepositoryValidationBindingConflict
	}
	retry := reviewTask.DeepCopy()
	if reserved := binding.Task; reserved != nil {
		request := retry.Annotations[labels.AnnotationMonitorReviewLabelRequest]
		if request == "" || request != reserved.Annotations[labels.AnnotationMonitorReviewLabelRequest] ||
			!strings.EqualFold(reserved.Annotations[labels.AnnotationGitHubRepository], retry.Annotations[labels.AnnotationGitHubRepository]) ||
			reserved.Annotations[labels.AnnotationRepositoryValidationImage] != retry.Annotations[labels.AnnotationRepositoryValidationImage] {
			return errRepositoryValidationBindingConflict
		}
		retry.Spec = reserved.Spec
		retry.Annotations = reserved.Annotations
		if retry.Labels == nil {
			retry.Labels = make(map[string]string)
		}
		retry.Labels[labels.LabelMonitorRun] = labels.SelectorValue(event.RunID)
	}
	retry.Annotations[labels.AnnotationRepositoryValidationSettings] = binding.ValidationSettings
	retryEvent, err := RepositoryValidationReviewBindingEvent(retry, monitor)
	if err != nil || !repositoryValidationReviewBindingMatches(event, retryEvent) || retryEvent.ItemSHA != expected.ItemSHA ||
		retryEvent.ItemKind != expected.ItemKind || retryEvent.ItemNumber != expected.ItemNumber {
		return errRepositoryValidationBindingConflict
	}
	if binding.Task != nil && (!apiequality.Semantic.DeepEqual(retry.Spec.AgentRef, reviewTask.Spec.AgentRef) ||
		!apiequality.Semantic.DeepEqual(retry.Spec.Workspace, reviewTask.Spec.Workspace)) {
		retry.Spec.AgentRef = reviewTask.Spec.AgentRef
		retry.Spec.Workspace = reviewTask.Spec.Workspace
		replacement, err := repositoryValidationReviewBindingEvent(retry, monitor, false)
		if err != nil {
			return err
		}
		replacement.ID, err = repositoryValidationReviewReplacementEventID(replacement.ID, retry.Spec)
		if err != nil {
			return err
		}
		if err := EnsureRepositoryValidationReviewBinding(ctx, bindingStore, replacement); err != nil {
			return err
		}
	}
	*reviewTask = *retry
	return nil
}

func PublicRepositoryMonitorEventMetadata(event store.MonitorEvent) string {
	if event.EventType != repositoryValidationReviewBindingEventType {
		return event.MetadataJSON
	}
	var binding repositoryValidationReviewBinding
	if err := json.Unmarshal([]byte(event.MetadataJSON), &binding); err != nil {
		return "{}"
	}
	metadata, err := json.Marshal(binding)
	if err != nil {
		return "{}"
	}
	return string(metadata)
}

func ValidateRepositoryValidationReviewBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) error {
	expected, err := RepositoryValidationReviewBindingEvent(reviewTask, monitor)
	if err != nil {
		return errRepositoryValidationBindingConflict
	}
	if id := repositoryValidationReviewBindingEventID(reviewTask.Namespace, reviewTask.Name); expected.ID != id {
		return validateLegacyRepositoryValidationReviewBinding(ctx, bindingStore, expected, id)
	}
	final, err := repositoryValidationReviewFinalBindingEvent(reviewTask, monitor)
	if err != nil {
		return errRepositoryValidationBindingConflict
	}
	return validateRepositoryValidationReviewBindingEvent(ctx, bindingStore, final)
}

func FinalizeRepositoryValidationReviewBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, authorized corev1alpha1.TaskSpec) error {
	expected, err := RepositoryValidationReviewBindingEvent(reviewTask, monitor)
	if err != nil {
		return errRepositoryValidationBindingConflict
	}
	if id := repositoryValidationReviewBindingEventID(reviewTask.Namespace, reviewTask.Name); expected.ID != id {
		return validateLegacyRepositoryValidationReviewBinding(ctx, bindingStore, expected, id)
	}
	final, err := repositoryValidationReviewFinalBindingEvent(reviewTask, monitor)
	if err != nil {
		return errRepositoryValidationBindingConflict
	}
	if err := validateRepositoryValidationReviewBindingEvent(ctx, bindingStore, final); !errors.Is(err, errRepositoryValidationBindingMissing) {
		return err
	}
	if !repositoryValidationReviewAuthorizationMatches(reviewTask.Spec, authorized) {
		return errRepositoryValidationBindingConflict
	}
	if err := validateRepositoryValidationReviewReservation(ctx, bindingStore, reviewTask, expected); err != nil {
		return err
	}
	return EnsureRepositoryValidationReviewBinding(ctx, bindingStore, final)
}

func repositoryValidationReviewAuthorizationMatches(spec, authorized corev1alpha1.TaskSpec) bool {
	got, err := repositoryValidationReviewAuthorization(spec)
	if err != nil {
		return false
	}
	want, err := repositoryValidationReviewAuthorization(authorized)
	return err == nil && authorized.AgentRef != nil && authorized.Workspace != nil && got == want
}

func validateLegacyRepositoryValidationReviewBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, expected *store.MonitorEvent, anchorID string) error {
	_, err := findRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected.MonitorNamespace, anchorID)
	if err == nil {
		return errRepositoryValidationBindingConflict
	}
	if !errors.Is(err, errRepositoryValidationBindingMissing) {
		return err
	}
	return validateRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected)
}

func validateRepositoryValidationReviewReservation(ctx context.Context, bindingStore RepositoryValidationBindingStore, reviewTask *corev1alpha1.Task, expected *store.MonitorEvent) error {
	anchor, err := findRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected.MonitorNamespace, expected.ID)
	if err != nil {
		return err
	}
	if repositoryValidationReviewBindingMatches(anchor, expected) {
		return nil
	}
	var reservation repositoryValidationReviewReservation
	if json.Unmarshal([]byte(anchor.MetadataJSON), &reservation) != nil || reservation.Task == nil ||
		reservation.ValidationSettings != reviewTask.Annotations[labels.AnnotationRepositoryValidationSettings] || anchor.RunID != expected.RunID {
		return errRepositoryValidationBindingConflict
	}
	replacement := *expected
	replacement.ID, err = repositoryValidationReviewReplacementEventID(expected.ID, reviewTask.Spec)
	if err != nil {
		return err
	}
	return validateRepositoryValidationReviewBindingEvent(ctx, bindingStore, &replacement)
}

func repositoryValidationReviewFinalBindingEvent(reviewTask *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) (*store.MonitorEvent, error) {
	event, err := RepositoryValidationReviewBindingEvent(reviewTask, monitor)
	if err != nil {
		return nil, err
	}
	var binding repositoryValidationReviewBinding
	if err := json.Unmarshal([]byte(event.MetadataJSON), &binding); err != nil || reviewTask.UID == "" {
		return nil, fmt.Errorf("repository validation review binding identity is incomplete")
	}
	binding.ReviewTaskUID = string(reviewTask.UID)
	metadata, err := json.Marshal(binding)
	if err != nil {
		return nil, fmt.Errorf("encode repository validation review binding: %w", err)
	}
	event.ID = repositoryValidationReviewFinalBindingEventID(reviewTask.Namespace, reviewTask.Name, binding.ReviewTaskUID)
	event.MetadataJSON = string(metadata)
	return event, nil
}

func RepositoryValidationReviewSettingsMatch(ctx context.Context, bindingStore RepositoryValidationBindingStore, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (bool, error) {
	current := EffectiveRepositoryValidationSettings(monitor.Spec.Validation)
	event, err := findRepositoryValidationReviewBindingEvent(ctx, bindingStore, monitor.Namespace, repositoryValidationReviewBindingEventID(monitor.Namespace, record.TaskName))
	if errors.Is(err, errRepositoryValidationBindingMissing) {
		return apiequality.Semantic.DeepEqual(current, DefaultRepositoryValidationSettings()), nil
	}
	if err != nil {
		return false, err
	}
	var binding repositoryValidationReviewBinding
	if json.Unmarshal([]byte(event.MetadataJSON), &binding) != nil ||
		event.MonitorName != monitor.Name || event.ItemNumber != record.Number ||
		binding.MonitorUID != string(monitor.UID) || binding.ReviewTaskName != record.TaskName ||
		binding.HeadSHA != record.HeadSHA || binding.Image != record.ValidationImage {
		return false, nil
	}
	frozen, err := DecodeRepositoryValidationSettings(binding.ValidationSettings)
	return err == nil && apiequality.Semantic.DeepEqual(current, frozen), nil
}

func validateRepositoryValidationReviewBindingEvent(ctx context.Context, bindingStore RepositoryValidationBindingStore, expected *store.MonitorEvent) error {
	event, err := findRepositoryValidationReviewBindingEvent(ctx, bindingStore, expected.MonitorNamespace, expected.ID)
	if err != nil {
		return err
	}
	if !repositoryValidationReviewBindingMatches(event, expected) {
		return errRepositoryValidationBindingConflict
	}
	return nil
}

func findRepositoryValidationReviewBindingEvent(ctx context.Context, bindingStore RepositoryValidationBindingStore, namespace, id string) (*store.MonitorEvent, error) {
	if bindingStore == nil {
		return nil, errRepositoryValidationBindingMissing
	}
	filter := store.MonitorEventFilter{
		Namespace: namespace,
		ID:        id,
		EventType: repositoryValidationReviewBindingEventType,
		Limit:     1,
	}
	for {
		events, cursor, err := bindingStore.ListMonitorEvents(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("load repository validation review binding: %w", err)
		}
		for i := range events {
			if events[i].ID == id {
				return &events[i], nil
			}
		}
		if cursor == "" {
			return nil, errRepositoryValidationBindingMissing
		}
		filter.Cursor = cursor
	}
}

func repositoryValidationReviewBindingMatches(existing, expected *store.MonitorEvent) bool {
	if existing == nil || expected == nil || existing.ID != expected.ID ||
		existing.MonitorNamespace != expected.MonitorNamespace || existing.MonitorName != expected.MonitorName ||
		existing.RunID != expected.RunID || existing.ItemKind != expected.ItemKind || existing.ItemNumber != expected.ItemNumber ||
		existing.ItemSHA != expected.ItemSHA || existing.EventType != expected.EventType || existing.Actor != expected.Actor ||
		existing.Summary != expected.Summary {
		return false
	}
	var existingBinding, expectedBinding repositoryValidationReviewBinding
	if json.Unmarshal([]byte(existing.MetadataJSON), &existingBinding) != nil || json.Unmarshal([]byte(expected.MetadataJSON), &expectedBinding) != nil {
		return false
	}
	return existingBinding == expectedBinding
}

func repositoryValidationWorkspaceDigest(workspace *corev1alpha1.WorkspaceConfig) (string, error) {
	if workspace == nil {
		return "", fmt.Errorf("review workspace is required")
	}
	var sourceRepository *corev1alpha1.RepositoryIdentity
	if workspace.SourceRepository != nil {
		sourceCopy := *workspace.SourceRepository
		sourceRepository = &sourceCopy
	}
	var readCredentialRef *corev1alpha1.WorkspaceCredentialReference
	if workspace.ReadCredentialRef != nil {
		credentialCopy := *workspace.ReadCredentialRef
		if credentialCopy.Key == "" {
			credentialCopy.Key = repositoryValidationDefaultCredentialKey
		}
		readCredentialRef = &credentialCopy
	}
	identity := repositoryValidationWorkspaceIdentity{
		Intent:            workspace.Intent,
		GitRepo:           workspace.GitRepo,
		SourceRepository:  sourceRepository,
		Ref:               workspace.Ref,
		SubPath:           workspace.SubPath,
		ReadCredentialRef: readCredentialRef,
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode repository validation workspace identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func repositoryValidationReviewTaskSpecDigest(spec corev1alpha1.TaskSpec) (string, error) {
	normalized := spec.DeepCopy()
	normalized.ConcurrencyPolicy = ""
	normalized.StartingDeadlineSeconds = nil
	normalized.SuccessfulRunsHistoryLimit = nil
	normalized.FailedRunsHistoryLimit = nil
	if normalized.Workspace != nil && normalized.Workspace.ReadCredentialRef != nil && normalized.Workspace.ReadCredentialRef.Key == "" {
		normalized.Workspace.ReadCredentialRef.Key = repositoryValidationDefaultCredentialKey
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("encode repository validation review task spec: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func repositoryValidationReviewBindingEventID(namespace, reviewTaskName string) string {
	digest := sha256.Sum256([]byte(namespace + "\x00" + reviewTaskName))
	return "mevt-validation-review-task-" + hex.EncodeToString(digest[:16])
}

func repositoryValidationReviewReplacementEventID(bindingID string, spec corev1alpha1.TaskSpec) (string, error) {
	authorization, err := repositoryValidationReviewAuthorization(spec)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(bindingID + "\x00" + authorization))
	return "mevt-validation-review-retry-" + hex.EncodeToString(digest[:16]), nil
}

func repositoryValidationReviewAuthorization(spec corev1alpha1.TaskSpec) (string, error) {
	workspace := spec.Workspace.DeepCopy()
	if workspace != nil && workspace.ReadCredentialRef != nil && workspace.ReadCredentialRef.Key == "" {
		workspace.ReadCredentialRef.Key = repositoryValidationDefaultCredentialKey
	}
	authorization, err := json.Marshal(struct {
		AgentRef  *corev1alpha1.AgentReference
		Workspace *corev1alpha1.WorkspaceConfig
	}{spec.AgentRef, workspace})
	if err != nil {
		return "", fmt.Errorf("encode repository review authorization: %w", err)
	}
	return string(authorization), nil
}

func repositoryValidationReviewFinalBindingEventID(namespace, reviewTaskName, reviewTaskUID string) string {
	digest := sha256.Sum256([]byte(namespace + "\x00" + reviewTaskName + "\x00" + reviewTaskUID))
	return "mevt-validation-review-uid-" + hex.EncodeToString(digest[:16])
}

func legacyRepositoryValidationReviewBindingEventID(namespace, reviewTaskName, bindingMetadata string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(namespace) + "\x00" + strings.TrimSpace(reviewTaskName) + "\x00" + bindingMetadata))
	return "mevt-validation-review-" + hex.EncodeToString(digest[:16])
}

type repositoryValidationCommandBinding struct {
	MonitorUID         string `json:"monitorUID"`
	ReviewTaskName     string `json:"reviewTaskName"`
	ReviewTaskUID      string `json:"reviewTaskUID"`
	ValidationTaskName string `json:"validationTaskName"`
	Image              string `json:"image"`
	HeadSHA            string `json:"headSHA"`
	CommandDigest      string `json:"commandDigest"`
	OutputTailBytes    int32  `json:"outputTailBytes,omitempty"`
}

type RepositoryValidationCommandBinding struct {
	MonitorNamespace   string
	MonitorName        string
	RunID              string
	ItemKind           string
	ItemNumber         int64
	MonitorUID         string
	ReviewTaskName     string
	ReviewTaskUID      string
	ValidationTaskName string
	Image              string
	HeadSHA            string
	CommandDigest      string
	OutputTailBytes    int32
}

func FindRepositoryValidationCommandBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, namespace, validationTaskName string) (*RepositoryValidationCommandBinding, error) {
	if bindingStore == nil {
		return nil, fmt.Errorf("repository validation command binding store is unavailable")
	}
	namespace = strings.TrimSpace(namespace)
	validationTaskName = strings.TrimSpace(validationTaskName)
	if namespace == "" || validationTaskName == "" {
		return nil, fmt.Errorf("repository validation task identity is incomplete")
	}

	filter := store.MonitorEventFilter{
		Namespace: namespace,
		ID:        repositoryValidationCommandBindingEventID(namespace, validationTaskName),
		EventType: repositoryValidationBindingEventType,
		Limit:     1,
	}
	var found *RepositoryValidationCommandBinding
	for {
		events, cursor, err := bindingStore.ListMonitorEvents(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("load repository validation command binding: %w", err)
		}
		for i := range events {
			event := &events[i]
			if event.ID != filter.ID {
				continue
			}
			var binding repositoryValidationCommandBinding
			if json.Unmarshal([]byte(event.MetadataJSON), &binding) != nil || binding.ValidationTaskName != validationTaskName {
				continue
			}
			candidate := &RepositoryValidationCommandBinding{
				MonitorNamespace:   event.MonitorNamespace,
				MonitorName:        event.MonitorName,
				RunID:              event.RunID,
				ItemKind:           event.ItemKind,
				ItemNumber:         event.ItemNumber,
				MonitorUID:         binding.MonitorUID,
				ReviewTaskName:     binding.ReviewTaskName,
				ReviewTaskUID:      binding.ReviewTaskUID,
				ValidationTaskName: binding.ValidationTaskName,
				Image:              binding.Image,
				HeadSHA:            binding.HeadSHA,
				CommandDigest:      binding.CommandDigest,
				OutputTailBytes:    binding.OutputTailBytes,
			}
			if event.Actor != repositoryValidationBindingActor || event.Summary != repositoryValidationBindingSummary ||
				candidate.MonitorNamespace != namespace || candidate.MonitorName == "" || candidate.MonitorUID == "" ||
				candidate.ReviewTaskName == "" || candidate.ReviewTaskUID == "" || candidate.Image == "" ||
				candidate.HeadSHA == "" || candidate.CommandDigest == "" || event.ItemSHA != candidate.HeadSHA ||
				!validRepositoryValidationOutputTailBytes(candidate.OutputTailBytes) {
				return nil, errRepositoryValidationBindingConflict
			}
			if found != nil && *found != *candidate {
				return nil, errRepositoryValidationBindingConflict
			}
			found = candidate
		}
		if cursor == "" {
			return found, nil
		}
		filter.Cursor = cursor
	}
}

func (b *RepositoryValidationCommandBinding) MatchesReview(parent *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, image, headSHA string) bool {
	if b == nil || parent == nil || monitor == nil {
		return false
	}
	itemNumber, err := strconv.ParseInt(strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemNumber]), 10, 64)
	return err == nil && itemNumber > 0 &&
		b.MonitorNamespace == parent.Namespace && b.MonitorNamespace == monitor.Namespace &&
		b.MonitorName == monitor.Name && b.MonitorUID == string(monitor.UID) &&
		b.ReviewTaskName == parent.Name && b.ReviewTaskUID == string(parent.UID) &&
		b.ValidationTaskName == RepositoryValidationTaskName(parent) &&
		b.RunID == strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorRunID]) &&
		b.ItemKind == strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemKind]) &&
		b.ItemNumber == itemNumber && b.Image == strings.TrimSpace(image) &&
		b.HeadSHA == strings.TrimSpace(headSHA)
}

func (b *RepositoryValidationCommandBinding) MatchesCommand(command string) bool {
	return b != nil && b.CommandDigest == RepositoryValidationCommandDigest(command)
}

func RepositoryValidationCommandSecretName(validationTaskName string) string {
	return strings.TrimSpace(validationTaskName)
}

func ValidateRepositoryValidationCommandSecret(parent, validationTask *corev1alpha1.Task, secret *corev1.Secret, binding *RepositoryValidationCommandBinding) error {
	if parent == nil || validationTask == nil || secret == nil || binding == nil {
		return errRepositoryValidationBindingConflict
	}
	if !repositoryValidationCommandBindingMatchesParent(parent, binding) ||
		validationTask.Namespace != binding.MonitorNamespace || validationTask.Name != binding.ValidationTaskName ||
		validationTask.Annotations[labels.AnnotationRepositoryMonitorName] != binding.MonitorName ||
		validationTask.Annotations[labels.AnnotationMonitorHeadSHA] != binding.HeadSHA ||
		validationTask.Annotations[labels.AnnotationRepositoryValidationImage] != binding.Image ||
		validationTask.Annotations[labels.AnnotationRepositoryValidationCommandDigest] != binding.CommandDigest ||
		!repositoryValidationCommandSecretObjectMatches(parent, secret, binding) ||
		!repositoryValidationCommandSecretMetadataMatches(parent, secret, binding) ||
		!repositoryValidationCommandSecretDataMatches(secret, binding) {
		return errRepositoryValidationBindingConflict
	}
	return nil
}

func ValidateRepositoryValidationOrphanCommandSecret(parent *corev1alpha1.Task, secret *corev1.Secret, binding *RepositoryValidationCommandBinding) error {
	if parent == nil || secret == nil || binding == nil ||
		!repositoryValidationCommandBindingMatchesParent(parent, binding) ||
		!repositoryValidationCommandSecretObjectMatches(parent, secret, binding) ||
		!repositoryValidationCommandSecretMetadataMatches(parent, secret, binding) ||
		!repositoryValidationCommandSecretDataMatches(secret, binding) {
		return errRepositoryValidationBindingConflict
	}
	return nil
}

func repositoryValidationCommandBindingMatchesParent(parent *corev1alpha1.Task, binding *RepositoryValidationCommandBinding) bool {
	return parent != nil && binding != nil && binding.MonitorNamespace == parent.Namespace &&
		binding.ReviewTaskName == parent.Name && binding.ReviewTaskUID == string(parent.UID) &&
		binding.ValidationTaskName == RepositoryValidationTaskName(parent)
}

func repositoryValidationCommandSecretObjectMatches(parent *corev1alpha1.Task, secret *corev1.Secret, binding *RepositoryValidationCommandBinding) bool {
	owner := metav1.GetControllerOf(secret)
	return secret.Namespace == binding.MonitorNamespace &&
		secret.Name == RepositoryValidationCommandSecretName(binding.ValidationTaskName) &&
		secret.Type == corev1.SecretTypeOpaque && secret.Immutable != nil && *secret.Immutable &&
		owner != nil && owner.APIVersion == corev1alpha1.GroupVersion.String() && owner.Kind == taskKindString &&
		owner.Name == parent.Name && owner.UID == parent.UID
}

func repositoryValidationCommandSecretMetadataMatches(parent *corev1alpha1.Task, secret *corev1.Secret, binding *RepositoryValidationCommandBinding) bool {
	return secret.Labels[labels.LabelManaged] == trueStr &&
		secret.Labels[labels.LabelCreatedBy] == repositoryValidationCreatedBy &&
		secret.Labels[labels.LabelPurpose] == repositoryValidationPurpose &&
		secret.Labels[labels.LabelParentTask] == labels.SelectorValue(parent.Name) &&
		secret.Annotations[labels.AnnotationParentTaskName] == parent.Name &&
		secret.Annotations[labels.AnnotationParentTaskUID] == string(parent.UID) &&
		secret.Annotations[labels.AnnotationRepositoryMonitorName] == binding.MonitorName &&
		secret.Annotations[labels.AnnotationMonitorHeadSHA] == binding.HeadSHA &&
		secret.Annotations[labels.AnnotationRepositoryValidationImage] == binding.Image
}

func repositoryValidationCommandSecretDataMatches(secret *corev1.Secret, binding *RepositoryValidationCommandBinding) bool {
	command := string(secret.Data[RepositoryValidationCommandSecretKey])
	return len(secret.Data) == 1 && command != "" && command == strings.TrimSpace(command) &&
		len(command) <= workerenv.RepositoryValidationMaxCommandBytes && utf8.ValidString(command) && strings.IndexByte(command, 0) < 0 &&
		binding.MatchesCommand(command)
}

func RepositoryValidationCommandBindingEvent(parent *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, validationTask *corev1alpha1.Task, image, headSHA, command string) (*store.MonitorEvent, error) {
	if parent == nil || monitor == nil || validationTask == nil {
		return nil, fmt.Errorf("review task, repository monitor, and validation task are required")
	}
	image = strings.TrimSpace(image)
	headSHA = strings.TrimSpace(headSHA)
	command = strings.TrimSpace(command)
	commandDigest := RepositoryValidationCommandDigest(command)
	runID := strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorRunID])
	itemKind := strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemKind])
	itemNumberText := strings.TrimSpace(parent.Annotations[labels.AnnotationMonitorItemNumber])
	itemNumber, err := strconv.ParseInt(itemNumberText, 10, 64)
	if parent.Namespace == "" || parent.Name == "" || parent.UID == "" ||
		monitor.Namespace != parent.Namespace || monitor.Name == "" || monitor.UID == "" ||
		validationTask.Namespace != parent.Namespace || validationTask.Name != RepositoryValidationTaskName(parent) ||
		validationTask.Annotations[labels.AnnotationRepositoryValidationCommandDigest] != commandDigest ||
		image == "" || headSHA == "" || command == "" || runID == "" || itemKind == "" || itemNumber <= 0 || err != nil {
		return nil, fmt.Errorf("repository validation command binding identity is incomplete")
	}
	binding := repositoryValidationCommandBinding{
		MonitorUID:         string(monitor.UID),
		ReviewTaskName:     parent.Name,
		ReviewTaskUID:      string(parent.UID),
		ValidationTaskName: validationTask.Name,
		Image:              image,
		HeadSHA:            headSHA,
		CommandDigest:      commandDigest,
		OutputTailBytes:    RepositoryValidationOutputTailBytes(monitor),
	}
	metadata, err := json.Marshal(binding)
	if err != nil {
		return nil, fmt.Errorf("encode repository validation command binding: %w", err)
	}
	return &store.MonitorEvent{
		ID:               repositoryValidationCommandBindingEventID(parent.Namespace, validationTask.Name),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		RunID:            runID,
		ItemKind:         itemKind,
		ItemNumber:       itemNumber,
		ItemSHA:          headSHA,
		EventType:        repositoryValidationBindingEventType,
		Actor:            repositoryValidationBindingActor,
		Summary:          repositoryValidationBindingSummary,
		MetadataJSON:     string(metadata),
	}, nil
}

func RepositoryValidationCommandBindingFilter(event *store.MonitorEvent) store.MonitorEventFilter {
	if event == nil {
		return store.MonitorEventFilter{Limit: 1}
	}
	return store.MonitorEventFilter{
		Namespace:   event.MonitorNamespace,
		ID:          event.ID,
		MonitorName: event.MonitorName,
		RunID:       event.RunID,
		ItemKind:    event.ItemKind,
		ItemNumber:  event.ItemNumber,
		EventType:   event.EventType,
		Limit:       1,
	}
}

func repositoryValidationCommandBindingEventID(namespace, validationTaskName string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(namespace) + "\x00" + strings.TrimSpace(validationTaskName)))
	return "mevt-validation-" + hex.EncodeToString(digest[:16])
}

func RepositoryValidationCommandBindingMatches(existing, expected *store.MonitorEvent) bool {
	if existing == nil || expected == nil || existing.ID != expected.ID ||
		existing.MonitorNamespace != expected.MonitorNamespace || existing.MonitorName != expected.MonitorName ||
		existing.RunID != expected.RunID || existing.ItemKind != expected.ItemKind || existing.ItemNumber != expected.ItemNumber ||
		existing.ItemSHA != expected.ItemSHA || existing.EventType != expected.EventType || existing.Actor != expected.Actor ||
		existing.Summary != expected.Summary {
		return false
	}
	var existingBinding, expectedBinding repositoryValidationCommandBinding
	if json.Unmarshal([]byte(existing.MetadataJSON), &existingBinding) != nil || json.Unmarshal([]byte(expected.MetadataJSON), &expectedBinding) != nil ||
		!validRepositoryValidationOutputTailBytes(existingBinding.OutputTailBytes) {
		return false
	}
	existingBinding.OutputTailBytes = expectedBinding.OutputTailBytes
	return existingBinding == expectedBinding
}

func RepositoryValidationOutputTailBytes(monitor *corev1alpha1.RepositoryMonitor) int32 {
	if monitor == nil || monitor.Spec.Validation.OutputTailBytes == nil {
		return 0
	}
	return min(max(*monitor.Spec.Validation.OutputTailBytes, 0), workerenv.RepositoryValidationMaxOutputTailBytes)
}

func validRepositoryValidationOutputTailBytes(value int32) bool {
	return value >= 0 && value <= workerenv.RepositoryValidationMaxOutputTailBytes
}

func RepositoryValidationCommandDigest(command string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(command)))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func ValidateRepositoryValidationCommandBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, expected *store.MonitorEvent) error {
	if bindingStore == nil || expected == nil {
		return errRepositoryValidationBindingMissing
	}
	filter := RepositoryValidationCommandBindingFilter(expected)
	for {
		events, cursor, err := bindingStore.ListMonitorEvents(ctx, filter)
		if err != nil {
			return fmt.Errorf("load repository validation command binding: %w", err)
		}
		for i := range events {
			if events[i].ID != expected.ID {
				continue
			}
			if RepositoryValidationCommandBindingMatches(&events[i], expected) {
				return nil
			}
			return errRepositoryValidationBindingConflict
		}
		if cursor == "" {
			return errRepositoryValidationBindingMissing
		}
		filter.Cursor = cursor
	}
}

func ensureRepositoryValidationCommandBinding(ctx context.Context, bindingStore RepositoryValidationBindingStore, expected *store.MonitorEvent) error {
	if bindingStore == nil || expected == nil {
		return fmt.Errorf("repository validation command binding store is unavailable")
	}
	createErr := bindingStore.CreateMonitorEvent(ctx, expected)
	if createErr == nil {
		return nil
	}
	verifyErr := ValidateRepositoryValidationCommandBinding(ctx, bindingStore, expected)
	if verifyErr == nil || errors.Is(verifyErr, errRepositoryValidationBindingConflict) {
		return verifyErr
	}
	return fmt.Errorf("persist repository validation command binding: %v; verification failed: %w", createErr, verifyErr)
}
