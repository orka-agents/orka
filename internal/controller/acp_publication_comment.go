package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	ACPCommentEffectKind = "publisher.pull-request-comment"
	ACPCommentOperation  = "pr-comment"
)

func publicationComment(task *corev1alpha1.Task) *corev1alpha1.TaskPublicationCommentSpec {
	if task == nil || task.Spec.Workspace == nil || task.Spec.Workspace.Publication == nil {
		return nil
	}
	return task.Spec.Workspace.Publication.Comment
}

func validateCommentSpec(task *corev1alpha1.Task) error {
	spec := publicationComment(task)
	if spec == nil {
		return nil
	}
	workspace := task.Spec.Workspace
	if workspace.Intent != corev1alpha1.WorkspaceIntentWrite || publisherForgeCredentialReference(workspace.ForgeCredentialRef) == nil {
		return fmt.Errorf("publication.comment requires write intent and a forgeCredentialRef")
	}
	if spec.Source != corev1alpha1.TaskPublicationCommentSourceTaskResult || spec.PullRequestNumber < 0 || workspace.CreatePR == (spec.PullRequestNumber > 0) {
		return fmt.Errorf("publication.comment requires TaskResult and exactly one pull request target")
	}
	if spec.MaxBytes != nil && (*spec.MaxBytes < 1 || *spec.MaxBytes > publisherservice.MaxCommentBytes) {
		return fmt.Errorf("publication.comment.maxBytes is outside the permitted range")
	}
	return nil
}

func commentDeliveryEligible(state corev1alpha1.TaskDeliveryState) bool {
	return state == corev1alpha1.TaskDeliveryStateNoChange || state == corev1alpha1.TaskDeliveryStateVerifiedExact || state == corev1alpha1.TaskDeliveryStateDeliveredSuperseded
}

func (d *ACPDispatcher) recoverPublicationComment(ctx context.Context, task *corev1alpha1.Task, attempt *store.PromptAttempt, fence store.ControllerEpochFence) error {
	if publicationComment(task) == nil || task.Status.Phase.IsTerminal() || attempt.ExecutionState != store.PromptExecutionSucceeded ||
		!commentDeliveryEligible(corev1alpha1.TaskDeliveryState(attempt.DeliveryState)) || (task.Status.Delivery != nil && task.Status.Delivery.Comment != nil) {
		return nil
	}
	status, err := d.recoveredTerminalDeliveryStatus(ctx, task, attempt)
	if err != nil {
		return err
	}
	if status.State == corev1alpha1.TaskDeliveryStateNoChange && status.StartingSHA == "" {
		effect, lookupErr := d.Store.GetExternalEffectByIdentity(ctx, store.ExternalEffectIdentity{
			Kind: "workspace.resolve", Namespace: task.Namespace, AggregateID: string(task.UID), OperationID: "workspace-resolve-" + attempt.Key.PromptID,
		})
		if lookupErr != nil && !errors.Is(lookupErr, store.ErrNotFound) {
			return lookupErr
		}
		var resolved publisherservice.WorkspaceResolveResponse
		if lookupErr == nil && effect != nil && effect.State == store.ExternalEffectSucceeded && json.Unmarshal(effect.Response, &resolved) == nil {
			status.StartingSHA = resolved.BaselineOID
		}
	}
	if err := d.patchDeliveryStatus(ctx, task, *status); err != nil {
		return err
	}
	return d.deliverPublicationComment(ctx, task, fence, status)
}

func (d *ACPDispatcher) deliverPublicationComment(ctx context.Context, task *corev1alpha1.Task, fence store.ControllerEpochFence, status *corev1alpha1.TaskDeliveryStatus) error {
	if publicationComment(task) == nil || !commentDeliveryEligible(status.State) || status.Comment != nil {
		return nil
	}
	comment, err := d.publishComment(ctx, task, fence, status)
	if err != nil {
		return err
	}
	updated := status.DeepCopy()
	updated.Comment = comment
	if err := d.patchDeliveryStatus(ctx, task, *updated); err != nil {
		return err
	}
	status.Comment = comment
	task.Status.Delivery = updated
	return nil
}

func (d *ACPDispatcher) commentSource(ctx context.Context, task *corev1alpha1.Task) (string, error) {
	receipts, ok := d.ResultStore.(store.PromptResultReceiptStore)
	if !ok {
		return "", nil
	}
	id, err := promptAttemptIDFromTask(task)
	if err != nil {
		return "", nil
	}
	receipt, err := receipts.GetPromptResultReceipt(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err != nil || receipt == nil || receipt.AttemptID != id || receipt.TaskName != task.Name || receipt.Namespace != task.Namespace {
		return "", nil
	}
	version, ok := acpSettlingOperationVersion(receipt.OperationID)
	if !ok {
		return "", nil
	}
	digest, err := acpSettlingTransitionDigest(id, version, receipt.Data)
	if err != nil || digest != receipt.OperationDigest {
		return "", nil
	}
	result, err := d.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err != nil || !bytes.Equal(result, receipt.Data) {
		return "", nil
	}
	return string(result), nil
}

func commentText(result string, limit int) (string, bool) {
	text := sanitizeStatusValue(strings.ReplaceAll(result, "\x00", "\uFFFD"), len(result)*3)
	if security.LooksLikeSecret(strings.NewReplacer("\r", "", "\n", "").Replace(text)) {
		text = "[REDACTED]"
	}
	text = security.NeutralizeMarkdownEmbeds(neutralizeRepositoryMonitorActiveText(text))
	text = strings.ReplaceAll(text, "@", "@\u200b")
	cut := truncateUTF8(text, limit)
	return strings.TrimSpace(cut), len(cut) < len(text)
}

func commentRequest(task *corev1alpha1.Task, status *corev1alpha1.TaskDeliveryStatus) (publisherservice.PullRequestCommentRequest, error) {
	workspace, spec := task.Spec.Workspace, publicationComment(task)
	var q publisherservice.PullRequestCommentRequest
	if err := validateCommentSpec(task); err != nil {
		return q, err
	}
	base, err := workspaceRepository(workspace)
	if err != nil {
		return q, err
	}
	head, err := workspacePublicationRepository(workspace)
	if err != nil {
		return q, err
	}
	q = publisherservice.PullRequestCommentRequest{
		Metadata:       publisherservice.OperationMetadata{Namespace: task.Namespace, TaskID: string(task.UID), OperationID: publicationOperationID(ACPCommentOperation, task)},
		CredentialRef:  publisherForgeCredentialReference(workspace.ForgeCredentialRef),
		BaseRepository: base, HeadRepository: head, ExpectedHeadOID: status.VerifiedRemoteSHA, PullRequestNumber: spec.PullRequestNumber, MaxBytes: publisherservice.MaxCommentBytes,
	}
	if spec.MaxBytes != nil {
		q.MaxBytes = int(*spec.MaxBytes)
	}
	if task.Spec.SessionRef != nil {
		q.SessionUID = task.Status.Execution.RuntimeSessionUID
		if q.SessionUID == "" {
			return q, fmt.Errorf("publication comment has no Session identity")
		}
	}
	branch := status.Branch
	if status.State == corev1alpha1.TaskDeliveryStateNoChange {
		q.ExpectedHeadOID = status.StartingSHA
		var session *acpTaskSession
		if q.SessionUID != "" {
			session = &acpTaskSession{Binding: ACPRuntimeSessionBinding{SessionUID: q.SessionUID}}
		}
		branch = publicationBranch(task, session, workspace)
	}
	q.HeadRef, err = canonicalWorkspaceBranchRef(branch)
	if err != nil || store.ValidateGitObjectID("comment head", q.ExpectedHeadOID) != nil {
		return q, fmt.Errorf("publication comment has no verified head")
	}
	if workspace.CreatePR {
		q.BaseRef, err = canonicalWorkspaceBranchRef(workspace.PRBaseBranch)
		if err != nil {
			return q, err
		}
		if status.PRReceipt != nil {
			q.PullRequestNumber = status.PRReceipt.Number
		}
		if q.PullRequestNumber <= 0 && status.State != corev1alpha1.TaskDeliveryStateNoChange {
			return q, fmt.Errorf("publication comment has no pull request receipt")
		}
	}
	return q, nil
}

type publicationCommentResult struct {
	publisherservice.PullRequestCommentResponse
	TargetDigest string `json:"targetDigest,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
}

func commentTargetDigest(q publisherservice.PullRequestCommentRequest, requestDigest string) (string, error) {
	q.Body = ""
	return acpDomainDigest("publication-comment-receipt", map[string]any{targetField: q, "effectRequestDigest": requestDigest})
}

func (d *ACPDispatcher) publishComment(ctx context.Context, task *corev1alpha1.Task, fence store.ControllerEpochFence, status *corev1alpha1.TaskDeliveryStatus) (*corev1alpha1.TaskPublicationCommentStatus, error) {
	q, err := commentRequest(task, status)
	if err != nil {
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateRefused, Reason: corev1alpha1.TaskDeliveryReasonCommentTargetMismatch}, nil
	}
	heading := ""
	if q.SessionUID != "" && status.State == corev1alpha1.TaskDeliveryStateNoChange {
		heading = fmt.Sprintf("**Orka** · Head `%.12s` · No changes pushed.\n\n", q.ExpectedHeadOID)
	}
	limit := q.TextLimit() - len(heading)
	if limit < 1 {
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateSkipped, Reason: "CommentLimitTooSmall"}, nil
	}
	source, err := d.commentSource(ctx, task)
	if err != nil {
		return nil, err
	}
	identity := store.ExternalEffectIdentity{Kind: ACPCommentEffectKind, Namespace: task.Namespace, AggregateID: string(task.UID), OperationID: q.Metadata.OperationID}
	var truncated bool
	q.Body, truncated = commentText(source, limit)
	if q.Body == "" {
		if d.Store != nil {
			receipt, lookupErr := d.storedComment(ctx, identity, q, false)
			if lookupErr != nil || receipt != nil {
				return receipt, lookupErr
			}
		}
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateSkipped, Reason: corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable}, nil
	}
	q.Body = heading + q.Body
	available, err := d.commentAvailable(ctx, task, status)
	if err != nil {
		return nil, err
	}
	if !available {
		receipt, err := d.storedComment(ctx, identity, q, truncated)
		if err != nil || receipt != nil {
			return receipt, err
		}
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateSkipped, Reason: "CommentPublicationUnavailable"}, nil
	}
	requestDigest, err := ExternalEffectRequestDigest(identity, q)
	if err != nil {
		return nil, err
	}
	targetDigest, err := commentTargetDigest(q, requestDigest)
	if err != nil {
		return nil, err
	}
	var publisherErr error
	response, err := runACPExternalEffectWithRetry(ctx, d, fence, identity, q, func(callCtx context.Context) (publicationCommentResult, error) {
		result, callErr := d.Publisher.CommentPullRequest(callCtx, q)
		publisherErr = callErr
		return publicationCommentResult{PullRequestCommentResponse: result, TargetDigest: targetDigest, Truncated: truncated}, callErr
	})
	if err == nil {
		if response.TargetDigest != "" {
			if response.TargetDigest != targetDigest {
				return nil, store.ConflictErrorf("committed comment target mismatch")
			}
			truncated = response.Truncated
		}
		return commentReceipt(q, response.PullRequestCommentResponse, truncated), nil
	}
	if publisherErr != nil {
		if settleErr := settleACPExternalEffectError(ctx, d, fence, identity, err); settleErr != nil {
			return nil, settleErr
		}
	}
	receipt, lookupErr := d.storedComment(ctx, identity, q, truncated)
	if receipt != nil {
		return receipt, nil
	}
	return nil, errors.Join(err, lookupErr)
}

func (d *ACPDispatcher) commentAvailable(ctx context.Context, task *corev1alpha1.Task, status *corev1alpha1.TaskDeliveryStatus) (bool, error) {
	if d.Publisher == nil || commentCancelled(task) || status.Reason == corev1alpha1.TaskDeliveryReasonCancellationRequestedAfterPublish {
		return false, nil
	}
	reader := uncachedReader(d.APIReader, d.Client)
	if reader == nil {
		return false, store.ErrNotReady
	}
	latest := &corev1alpha1.Task{}
	if err := reader.Get(ctx, clientObjectKey(task), latest); err != nil {
		return false, err
	}
	if latest.UID != task.UID {
		return false, store.ErrConflict
	}
	return !commentCancelled(latest), nil
}

func (d *ACPDispatcher) storedComment(ctx context.Context, identity store.ExternalEffectIdentity, q publisherservice.PullRequestCommentRequest, truncated bool) (*corev1alpha1.TaskPublicationCommentStatus, error) {
	if d.Store == nil {
		return nil, store.ErrNotReady
	}
	effect, err := d.Store.GetExternalEffectByIdentity(ctx, identity)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if effect == nil || effect.Identity != identity {
		return nil, store.ConflictErrorf("comment identity does not match stored effect")
	}
	if q.Body != "" {
		digest, err := ExternalEffectRequestDigest(identity, q)
		if err != nil {
			return nil, err
		}
		if effect.RequestDigest != digest {
			return nil, store.ConflictErrorf("comment request does not match stored effect")
		}
	}
	switch effect.State {
	case store.ExternalEffectSucceeded:
		var response publicationCommentResult
		if json.Unmarshal(effect.Response, &response) != nil {
			return nil, store.ConflictErrorf("invalid committed comment response")
		}
		encoded, err := json.Marshal(response)
		if err != nil || effect.ResponseDigest != store.CanonicalBytesDigest(encoded) {
			return nil, store.ConflictErrorf("committed comment response digest mismatch")
		}
		if response.TargetDigest != "" {
			targetDigest, err := commentTargetDigest(q, effect.RequestDigest)
			if err != nil || response.TargetDigest != targetDigest {
				return nil, store.ConflictErrorf("committed comment target mismatch")
			}
			truncated = response.Truncated
		} else if q.Body == "" {
			return commentUnknown(), nil
		}
		return commentReceipt(q, response.PullRequestCommentResponse, truncated), nil
	case store.ExternalEffectFailed:
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateRefused, Reason: "CommentPublisherRefused"}, nil
	case store.ExternalEffectOutcomeUnknown:
		if q.Body != "" && d.Publisher != nil {
			response, lookupErr := d.Publisher.LookupCommentReceipt(ctx, q)
			if lookupErr == nil {
				return commentReceipt(q, response, truncated), nil
			}
			if retryableACPExternalEffectError(lookupErr) {
				return nil, lookupErr
			}
		}
		return commentUnknown(), nil
	case store.ExternalEffectPending:
		return nil, nil
	case store.ExternalEffectInFlight:
		return nil, errExternalEffectAlreadyStarted
	}
	return nil, store.ErrConflict
}

func commentCancelled(task *corev1alpha1.Task) bool {
	return !task.DeletionTimestamp.IsZero() || task.Status.Phase.IsTerminal() || acpTaskCancelRequested(task) ||
		(task.Status.Delivery != nil && task.Status.Delivery.Reason == corev1alpha1.TaskDeliveryReasonCancellationRequestedAfterPublish)
}

func commentUnknown() *corev1alpha1.TaskPublicationCommentStatus {
	return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateOutcomeUnknown, Reason: "CommentOutcomeUnknown"}
}

func commentReceipt(q publisherservice.PullRequestCommentRequest, response publisherservice.PullRequestCommentResponse, truncated bool) *corev1alpha1.TaskPublicationCommentStatus {
	if response.OperationID != q.Metadata.OperationID {
		return commentUnknown()
	}
	switch response.State {
	case "TargetMismatch":
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateRefused, Reason: corev1alpha1.TaskDeliveryReasonCommentTargetMismatch}
	case "Refused":
		return &corev1alpha1.TaskPublicationCommentStatus{State: corev1alpha1.TaskPublicationCommentStateRefused, Reason: "CommentForgeRefused"}
	case "Posted", "Updated", "Unchanged":
		number := response.PullRequestNumber
		if number < 1 || (q.PullRequestNumber != 0 && q.PullRequestNumber != number) || response.CommentID < 1 {
			return commentUnknown()
		}
		id := strconv.FormatInt(response.CommentID, 10)
		url := strings.TrimSuffix(q.BaseRepository.URL, ".git") + "/pull/" + strconv.FormatInt(number, 10) + "#issuecomment-" + id
		return &corev1alpha1.TaskPublicationCommentStatus{
			State: corev1alpha1.TaskPublicationCommentState(response.State), Identity: q.Identity(number), PullRequestNumber: number, CommentID: id, URL: url, Truncated: truncated,
		}
	default:
		return commentUnknown()
	}
}
