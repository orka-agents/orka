package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/taskterminal"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	ACPClaimRefreshOperationKind  = "claim-refresh"
	ACPClaimRefreshEffectKind     = "publisher.claim-refresh"
	publisherPrepareOperation     = "publisher.prepare"
	publisherPublishOperation     = "publisher.publish"
	publisherVerifyOperation      = "publisher.verify"
	intentField                   = "intent"
	publisherPullRequestOperation = "publisher.pull-request"
	refField                      = "ref"
	artifactDigestField           = "artifactDigest"
	shaField                      = "sha"
)

const (
	acpPublicationGeneration int64 = 1
	acpNoWorkspaceRevision         = taskterminal.NoWorkspaceRevision
)

type acpPublicationResult struct {
	PublicationID string
	Status        corev1alpha1.TaskDeliveryStatus
}

func (d *ACPDispatcher) publishWorkspaceDelta(
	ctx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
	baseline harnessv2.WorkspaceBaseline,
	delta harnessv2.WorkspaceDeltaDescriptor,
	session *acpTaskSession,
) (acpPublicationResult, error) {
	ctx, publicationTrace := startACPPublicationSpan(ctx, task, publicationIDForTask(task), false)
	result, err := d.publishWorkspaceDeltaOperation(ctx, task, attemptID, fence, baseline, delta, session)
	publicationTrace.End(err)
	return result, err
}

type publicationDeltaPlan struct {
	task            *corev1alpha1.Task
	attemptID       string
	fence           store.ControllerEpochFence
	workspace       *corev1alpha1.WorkspaceConfig
	baseline        harnessv2.WorkspaceBaseline
	delta           harnessv2.WorkspaceDeltaDescriptor
	checkProof      string
	deliberateEdits []string

	pullRequestBase publisher.Repository
	source          publisher.Repository
	sourceRef       string
	target          publisher.Repository
	targetRef       string
	branch          string
	sessionUID      string

	claimOwnerKind store.BranchClaimOwnerKind
	claimOwnerUID  string
	expectedRemote store.RemoteRefState
	claimDigest    string

	sourceCredential     *publisherservice.CredentialReference
	targetReadCredential *publisherservice.CredentialReference
	writeCredential      *publisherservice.CredentialReference
}

type claimedPublicationDelta struct {
	publicationDeltaPlan
	claim *store.BranchClaim
}

type publicationDeltaPush struct {
	receipt *store.PublishOperationReceipt
	err     error
}

type publicationDeltaVerdict struct {
	verification   *store.PublicationVerificationReceipt
	terminalReason string
	pullRequest    *corev1alpha1.TaskPullRequestReceipt
}

//nolint:gocyclo // The explicit state-machine branches are easier to audit together.
func (d *ACPDispatcher) publishWorkspaceDeltaOperation(
	ctx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
	baseline harnessv2.WorkspaceBaseline,
	delta harnessv2.WorkspaceDeltaDescriptor,
	session *acpTaskSession,
) (acpPublicationResult, error) {
	if d.Publisher == nil {
		return acpPublicationResult{}, fmt.Errorf("clean-room Workspace/Publisher is required")
	}
	workspace := task.Spec.Workspace
	if workspace == nil || workspace.Intent != corev1alpha1.WorkspaceIntentWrite {
		return acpPublicationResult{}, fmt.Errorf("non-empty workspace publication requires intent=write")
	}
	beforePublication := ctx
	if publicationValidation(task) == nil {
		beforePublication = context.WithoutCancel(ctx)
	}
	capabilityCtx, cancelCapability := context.WithTimeout(beforePublication, publicationSettlementWindow())
	prPresentation, err := d.pullRequestPresentationCapability(capabilityCtx, task)
	cancelCapability()
	if err != nil {
		return acpPublicationResult{}, err
	}
	checkProof, err := d.validatePublicationDeltaInput(ctx, beforePublication, task, baseline, delta)
	if err != nil {
		return acpPublicationResult{}, err
	}
	deliveryCtx, cancelDelivery := context.WithTimeout(context.WithoutCancel(ctx), publicationSettlementWindow())
	defer cancelDelivery()
	claimCtx := deliveryCtx
	if checkProof != "" {
		var cancelBeforePublication context.CancelFunc
		claimCtx, cancelBeforePublication = context.WithTimeout(beforePublication, publicationSettlementWindow())
		defer cancelBeforePublication()
	}
	if err := requirePublicationDeltaCredentials(workspace); err != nil {
		return acpPublicationResult{}, err
	}
	unclaimed, err := d.planPublicationDelta(claimCtx, publicationDeltaPlan{
		task: task, attemptID: attemptID, fence: fence, workspace: workspace,
		baseline: baseline, delta: delta, checkProof: checkProof,
	}, session)
	if err != nil {
		return acpPublicationResult{}, err
	}
	plan, err := d.claimPublicationDeltaBranch(claimCtx, deliveryCtx, unclaimed)
	if err != nil {
		return acpPublicationResult{}, err
	}
	if err := d.preflightPublicationDelta(claimCtx, deliveryCtx, plan); err != nil {
		return acpPublicationResult{}, err
	}
	publication, err := d.createPublicationForDelta(claimCtx, deliveryCtx, plan)
	if err != nil {
		return acpPublicationResult{}, err
	}
	publication, prepared, result, err := d.preparePublicationDelta(deliveryCtx, plan, publication)
	if err != nil {
		return result, err
	}
	if result, err := d.cancelRefusedPublicationDelta(deliveryCtx, plan, publication); err != nil {
		return result, err
	}
	publication, result, err = d.beginPublishingPublicationDelta(deliveryCtx, plan, publication)
	if err != nil {
		return result, err
	}
	settlementCtx, cancelSettlement := context.WithTimeout(context.WithoutCancel(deliveryCtx), publicationSettlementWindow())
	defer cancelSettlement()

	preparedTransport := publisherPreparedFromPublication(publication, plan.source, plan.target, workspace)
	publication, push, err := d.pushPublicationDelta(settlementCtx, plan, publication, prepared, preparedTransport)
	if err != nil {
		return acpPublicationResult{}, err
	}
	verdict, err := d.verifyPublicationDelta(settlementCtx, plan, publication, prepared, preparedTransport)
	if err != nil {
		return acpPublicationResult{}, err
	}
	if code := publishCredentialRefusalCode(push.err); code != "" && verdict.terminalReason != "" {
		verdict.terminalReason = "publication write credential was refused with " + code + "; " + verdict.terminalReason
	}
	if push.err != nil {
		if err := d.settleFailedPublicationDeltaPush(settlementCtx, plan, publication, push.receipt, verdict.verification); err != nil {
			return acpPublicationResult{}, err
		}
	}
	if workspace.CreatePR && publicationDeltaDelivered(verdict.verification) {
		publication, err = d.recordPublicationDeltaPullRequestIntent(settlementCtx, plan, publication, verdict.verification)
		if err != nil {
			return acpPublicationResult{}, err
		}
		publication, verdict, err = d.reconcilePublicationDeltaPullRequest(settlementCtx, plan, publication, prepared, verdict, prPresentation)
		if err != nil {
			return acpPublicationResult{}, err
		}
	}
	return d.finishPublicationDelta(settlementCtx, plan, publication, verdict)
}

func (d *ACPDispatcher) validatePublicationDeltaInput(
	ctx context.Context,
	beforePublication context.Context,
	task *corev1alpha1.Task,
	baseline harnessv2.WorkspaceBaseline,
	delta harnessv2.WorkspaceDeltaDescriptor,
) (string, error) {
	if delta.Artifact == nil || !delta.PublicationSafe || !delta.NoFollowVerified {
		return "", fmt.Errorf("workspace delta is not publication-safe")
	}
	relativeRoot := strings.TrimSpace(task.Spec.Workspace.SubPath)
	if delta.RelativeRoot != relativeRoot {
		return "", fmt.Errorf("workspace delta relative root does not match the Task workspace subpath")
	}
	checkProof, err := d.validatePublicationDelta(ctx, task, baseline, delta)
	if err != nil {
		return "", err
	}
	if err := d.validateSecurityPatchDeltaBeforePublication(beforePublication, task, baseline, delta); err != nil {
		return "", err
	}
	return checkProof, nil
}

func requirePublicationDeltaCredentials(workspace *corev1alpha1.WorkspaceConfig) error {
	if workspace.PublicationWriteCredential() == nil || strings.TrimSpace(workspace.PublicationWriteCredential().Name) == "" {
		return &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateCredentialBlocked, outcome: corev1alpha1.TaskDeliveryOutcomeCredentialBlocked,
			reason: "PublicationCredentialMissing", message: "write workspace requires a publication credential reference",
		}
	}
	if workspace.CreatePR && (workspace.ForgeCredentialRef == nil || strings.TrimSpace(workspace.ForgeCredentialRef.Name) == "") {
		return &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateCredentialBlocked, outcome: corev1alpha1.TaskDeliveryOutcomeCredentialBlocked,
			reason: "ForgeCredentialMissing", message: "pull request reconciliation requires a forge-only credential reference",
		}
	}
	return nil
}

func (d *ACPDispatcher) planPublicationDelta(
	ctx context.Context,
	plan publicationDeltaPlan,
	session *acpTaskSession,
) (publicationDeltaPlan, error) {
	task, workspace := plan.task, plan.workspace
	edits, err := d.mergeDeliberateEdits(ctx, task, plan.attemptID)
	if err != nil {
		return publicationDeltaPlan{}, err
	}
	if plan.baseline.MergeRevision != workspace.MergeSHA {
		return publicationDeltaPlan{}, fmt.Errorf("merge baseline differs from the Task workspace")
	}
	source, err := workspaceRepository(workspace)
	if err != nil {
		return publicationDeltaPlan{}, err
	}
	pullRequestBase := source
	target, err := workspacePublicationRepository(workspace)
	if err != nil {
		return publicationDeltaPlan{}, err
	}
	if _, err := workspaceSourceRef(workspace); err != nil {
		return publicationDeltaPlan{}, err
	}
	sourceRef := plan.baseline.Revision
	sourceCredentialRef := workspace.ReadCredentialRef
	sourceCredentialRole := publisherservice.CredentialRoleSourceRead
	if session != nil && session.VerifiedBaseline != nil {
		source = target
		sourceRef = session.VerifiedBaseline.SHA
		sourceCredentialRef = workspace.PublicationReadCredentialRef
		sourceCredentialRole = publisherservice.CredentialRoleTargetRead
	}
	branch := publicationBranch(task, session, workspace)
	targetRef := "refs/heads/" + branch
	ownerKind := store.BranchClaimOwnerTask
	ownerUID := string(task.UID)
	sessionUID := ""
	if session != nil {
		ownerKind = store.BranchClaimOwnerSession
		ownerUID = session.Binding.SessionUID
		sessionUID = session.Binding.SessionUID
	}
	expectedRemote, err := expectedPublicationRemoteState(workspace, session, target, targetRef)
	if err != nil {
		return publicationDeltaPlan{}, err
	}
	currentClaimDigest, err := branchClaimRequestDigest(target.ID, targetRef, ownerKind, ownerUID, expectedRemote, publicationID(task))
	if err != nil {
		return publicationDeltaPlan{}, err
	}
	plan.deliberateEdits = edits
	plan.pullRequestBase, plan.source, plan.sourceRef = pullRequestBase, source, sourceRef
	plan.target, plan.targetRef, plan.branch = target, targetRef, branch
	plan.sessionUID, plan.claimOwnerKind, plan.claimOwnerUID = sessionUID, ownerKind, ownerUID
	plan.expectedRemote, plan.claimDigest = expectedRemote, currentClaimDigest
	plan.sourceCredential = publisherCredentialReference(sourceCredentialRef, sourceCredentialRole)
	plan.targetReadCredential = publisherCredentialReference(workspace.PublicationReadCredentialRef, publisherservice.CredentialRoleTargetRead)
	plan.writeCredential = publisherCredentialReference(workspace.PublicationWriteCredential(), publisherservice.CredentialRoleTargetWrite)
	return plan, nil
}

func (d *ACPDispatcher) claimPublicationDeltaBranch(
	ctx context.Context,
	deliveryCtx context.Context,
	plan publicationDeltaPlan,
) (claimedPublicationDelta, error) {
	claim, _, err := d.ensureBranchClaim(ctx, plan.fence, plan.target, plan.targetRef, plan.claimOwnerKind, plan.claimOwnerUID, plan.expectedRemote, publicationID(plan.task))
	if err != nil {
		return claimedPublicationDelta{}, err
	}
	if claim.Availability != store.BranchClaimAvailable {
		return claimedPublicationDelta{}, &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason: "BranchClaimBlocked", message: "publication branch is reconciliation-blocked",
		}
	}
	refreshedClaim, err := d.refreshBranchClaimBaseline(ctx, plan.task, plan.fence, plan.target, claim, plan.expectedRemote, plan.targetReadCredential)
	if err != nil {
		return claimedPublicationDelta{}, d.withUnpublishedBranchClaimCleanup(deliveryCtx, plan.fence, claim, plan.claimDigest, publicationID(plan.task), err)
	}
	return claimedPublicationDelta{publicationDeltaPlan: plan, claim: refreshedClaim}, nil
}

func (d *ACPDispatcher) preflightPublicationDelta(
	ctx context.Context,
	deliveryCtx context.Context,
	plan claimedPublicationDelta,
) error {
	preflightOperation := publicationOperationID("preflight", plan.task)
	preflightRequest := publisherservice.PublicationPreflightRequest{
		Metadata:      publisherservice.OperationMetadata{Namespace: plan.task.Namespace, PublicationID: publicationID(plan.task), OperationID: preflightOperation},
		CredentialRef: plan.targetReadCredential,
		Request:       publisher.PreflightRequest{Target: plan.target, Claim: publisherBranchClaim(*plan.claim)},
	}
	preflightIdentity := store.ExternalEffectIdentity{
		Kind: "publisher.preflight", Namespace: plan.task.Namespace, AggregateID: publicationID(plan.task), OperationID: preflightOperation,
	}
	preflight, err := runACPExternalEffectWithRetry(ctx, d, plan.fence, preflightIdentity, preflightRequest, func(callCtx context.Context) (publisherservice.PublicationPreflightResponse, error) {
		return d.Publisher.PreflightPublication(callCtx, preflightRequest)
	})
	if err != nil {
		if settleErr := settleACPExternalEffectError(ctx, d, plan.fence, preflightIdentity, err); settleErr != nil {
			return d.withUnpublishedBranchClaimCleanup(
				deliveryCtx, plan.fence, plan.claim, plan.claimDigest, publicationID(plan.task), fmt.Errorf("settle failed publication preflight effect: %w", settleErr),
			)
		}
		return d.withUnpublishedBranchClaimCleanup(
			deliveryCtx, plan.fence, plan.claim, plan.claimDigest, publicationID(plan.task), classifyPublisherDeliveryError(acpPublicationPreflightFailedReason, err),
		)
	}
	if !preflight.Result.Matches || !preflight.Result.Observed.Equal(publisherRemoteRef(plan.claim.LastVerified)) {
		return d.withUnpublishedBranchClaimCleanup(deliveryCtx, plan.fence, plan.claim, plan.claimDigest, publicationID(plan.task), &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason: "BranchMoved", message: "publication branch no longer matches its verified BranchClaim baseline",
		})
	}
	return nil
}

func (d *ACPDispatcher) createPublicationForDelta(
	ctx context.Context,
	deliveryCtx context.Context,
	plan claimedPublicationDelta,
) (*store.Publication, error) {
	if err := externalEffectContextExpired(ctx); err != nil {
		return nil, d.withUnpublishedBranchClaimCleanup(deliveryCtx, plan.fence, plan.claim, plan.claimDigest, publicationID(plan.task), err)
	}
	publication, err := d.ensurePublication(ctx, plan.task, plan.attemptID, plan.fence, plan.sessionUID, plan.source, plan.sourceRef, plan.target, plan.targetRef, *plan.claim, plan.delta, plan.checkProof)
	if err != nil {
		durable, getErr := d.Store.GetPublication(deliveryCtx, publicationID(plan.task))
		switch {
		case getErr == nil && publicationMatchesCreation(durable, plan.task, plan.attemptID, plan.sessionUID, plan.source, plan.sourceRef, plan.target, plan.targetRef, plan.claim, plan.delta, plan.checkProof):
			publication = durable
		case errors.Is(getErr, store.ErrNotFound):
			return nil, d.withUnpublishedBranchClaimCleanup(
				deliveryCtx, plan.fence, plan.claim, plan.claimDigest, publicationID(plan.task), err,
			)
		case getErr != nil:
			return nil, errors.Join(err, getErr)
		default:
			return nil, errors.Join(err, fmt.Errorf("persisted Publication identity drifted after create error"))
		}
	}
	return publication, nil
}

func (d *ACPDispatcher) preparePublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
) (*store.Publication, *store.PreparedPublicationReceipt, acpPublicationResult, error) {
	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryValidating, store.PromptDeliveryPreparing, "publication-preparing", ""); err != nil {
		return nil, nil, acpPublicationResult{}, err
	}
	prepareOperation := publicationOperationID("prepare", plan.task)
	commitAuthorName, commitAuthorEmail, err := taskPublicationWireCommitIdentity(plan.task)
	if err != nil {
		return nil, nil, acpPublicationResult{}, err
	}
	prepareRequest := publisherservice.PublicationPrepareRequest{
		Metadata:             publisherservice.OperationMetadata{Namespace: plan.task.Namespace, PublicationID: publication.ID, OperationID: prepareOperation},
		SourceCredentialRef:  plan.sourceCredential,
		SigningCredentialRef: publisherCommitSigningCredentialReference(plan.workspace.CommitSigningCredentialRef),
		DeltaArtifact:        *plan.delta.Artifact,
		Request: publisher.PrepareRequest{
			Merge: workspaceBaseMerge(plan.workspace), DeliberateEdits: plan.deliberateEdits,
			PublicationID: publication.ID, PublicationGeneration: publication.Generation, OperationID: prepareOperation,
			Source: plan.source, SourceRef: plan.sourceRef, Target: plan.target, TargetRef: plan.targetRef,
			BranchClaimGeneration: plan.claim.Generation, BaselineOID: plan.baseline.Revision,
			RemoteBefore: publisherRemoteRef(plan.claim.LastVerified), DeltaArtifactDigest: plan.delta.Artifact.Digest,
			RelativeRoot:      plan.delta.RelativeRoot,
			CommitAuthorName:  commitAuthorName,
			CommitAuthorEmail: commitAuthorEmail,
			CommitMessage:     publication.CommitMessage, CommitTimestamp: publication.CommitTimestamp,
		},
	}
	prepareIdentity := store.ExternalEffectIdentity{
		Kind: publisherPrepareOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: prepareOperation,
	}
	preparedResponse, err := runACPExternalEffectWithRetry(ctx, d, plan.fence, prepareIdentity, prepareRequest, func(callCtx context.Context) (publisherservice.PublicationPrepareResponse, error) {
		return d.Publisher.PreparePublication(callCtx, prepareRequest)
	})
	if err != nil {
		if settleErr := settleACPExternalEffectError(ctx, d, plan.fence, prepareIdentity, err); settleErr != nil {
			return nil, nil, acpPublicationResult{PublicationID: publication.ID}, fmt.Errorf("settle failed publication prepare effect: %w", settleErr)
		}
		if retryableACPExternalEffectError(err) {
			result, settleErr := d.settleUnknownPublicationDeltaPreparation(ctx, plan, publication)
			return nil, nil, result, settleErr
		}
		result, settleErr := d.settleFailedPublicationDeltaPreparation(ctx, plan, publication, err)
		return nil, nil, result, settleErr
	}
	prepared, err := preparedReceiptFromPublisher(preparedResponse.Prepared)
	if err != nil {
		return nil, nil, acpPublicationResult{}, err
	}
	publication, err = d.transitionPublication(ctx, publication, plan.fence, store.PublicationPrepared, prepareOperation, preparedResponse.RequestDigest, prepared, nil, nil, "")
	if err != nil {
		return nil, nil, acpPublicationResult{}, err
	}

	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPreparing, store.PromptDeliveryPrepared, "publication-prepared", ""); err != nil {
		return nil, nil, acpPublicationResult{}, err
	}
	return publication, prepared, acpPublicationResult{}, nil
}

func (d *ACPDispatcher) settleUnknownPublicationDeltaPreparation(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
) (acpPublicationResult, error) {
	reason := "publication preparation outcome could not be established within the reconciliation bound"
	publicationID := publication.ID
	if transitionErr := d.transitionPublicationTerminal(ctx, publication, plan.fence, store.PublicationOutcomeUnknown, reason); transitionErr != nil {
		return acpPublicationResult{PublicationID: publicationID}, transitionErr
	}
	publication, err := d.Store.GetPublication(ctx, publicationID)
	if err != nil {
		return acpPublicationResult{PublicationID: publicationID}, err
	}
	if transitionErr := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPreparing, store.PromptDeliveryPublicationOutcomeUnknown, "publication-prepare-unknown", reason); transitionErr != nil {
		return acpPublicationResult{PublicationID: publication.ID}, transitionErr
	}
	if reclaimErr := d.reclaimStandaloneTaskBranchClaim(ctx, plan.task, plan.attemptID, plan.fence, publication); reclaimErr != nil {
		return acpPublicationResult{PublicationID: publication.ID}, reclaimErr
	}
	return acpPublicationResult{PublicationID: publication.ID}, &acpDeliveryError{
		state:   corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown,
		outcome: corev1alpha1.TaskDeliveryOutcomePublicationOutcomeUnknown,
		reason:  "PublicationPrepareOutcomeUnknown", message: reason,
	}
}

func (d *ACPDispatcher) settleFailedPublicationDeltaPreparation(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	prepareErr error,
) (acpPublicationResult, error) {
	classified := classifyPublisherDeliveryError(publicationPrepareFailureReason(prepareErr), prepareErr)
	terminalState := store.PublicationPreparationFailed
	deliveryState := store.PromptDeliveryConflict
	var deliveryErr *acpDeliveryError
	if errors.As(classified, &deliveryErr) && deliveryErr.state == corev1alpha1.TaskDeliveryStateCredentialBlocked {
		terminalState = store.PublicationCredentialBlocked
		deliveryState = store.PromptDeliveryCredentialBlocked
	}
	publicationID := publication.ID
	if transitionErr := d.transitionPublicationTerminal(ctx, publication, plan.fence, terminalState, "publication preparation failed"); transitionErr != nil {
		return acpPublicationResult{PublicationID: publicationID}, transitionErr
	}
	publication, err := d.Store.GetPublication(ctx, publicationID)
	if err != nil {
		return acpPublicationResult{PublicationID: publicationID}, err
	}
	if transitionErr := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPreparing, deliveryState, "publication-prepare-failed", "publication preparation failed"); transitionErr != nil {
		return acpPublicationResult{PublicationID: publication.ID}, transitionErr
	}
	if reclaimErr := d.reclaimStandaloneTaskBranchClaim(ctx, plan.task, plan.attemptID, plan.fence, publication); reclaimErr != nil {
		return acpPublicationResult{PublicationID: publication.ID}, reclaimErr
	}
	return acpPublicationResult{PublicationID: publication.ID}, classified
}

func (d *ACPDispatcher) cancelRefusedPublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
) (acpPublicationResult, error) {
	cancelCheckCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	cancelled, refusal, err := d.taskPublicationRefused(cancelCheckCtx, plan.task)
	if err == nil && !cancelled && !d.publicationCheckStillValid(cancelCheckCtx, publication, plan.recoveryContext()) {
		cancelled, refusal = true, "repository validation evidence changed before publication"
	}
	cancelCheck()
	if err != nil {
		return acpPublicationResult{}, err
	}
	if !cancelled {
		return acpPublicationResult{}, nil
	}
	won, cancelErr := d.cancelPreparedPublication(ctx, plan.task, refusal)
	if cancelErr != nil {
		return acpPublicationResult{}, cancelErr
	}
	if !won {
		return acpPublicationResult{}, fmt.Errorf("publication cancellation lost before the publishing decision was observed")
	}
	publication, err = d.Store.GetPublication(ctx, publication.ID)
	if err != nil {
		return acpPublicationResult{}, err
	}
	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPrepared, store.PromptDeliveryCancelledBeforePublish, "cancel-before-publish", refusal); err != nil {
		return acpPublicationResult{}, err
	}
	if err := d.reclaimStandaloneTaskBranchClaim(ctx, plan.task, plan.attemptID, plan.fence, publication); err != nil {
		return acpPublicationResult{}, err
	}
	return acpPublicationResult{PublicationID: publication.ID, Status: publicationTaskDeliveryStatus(plan.workspace, plan.baseline, plan.delta, publication, plan.branch)}, errACPPublicationCancelled
}

func (p claimedPublicationDelta) recoveryContext() persistedPublicationRecoveryContext {
	return persistedPublicationRecoveryContext{
		task: p.task, attemptID: p.attemptID, source: p.source, target: p.target, claim: p.claim, artifact: *p.delta.Artifact,
	}
}

func (d *ACPDispatcher) beginPublishingPublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
) (*store.Publication, acpPublicationResult, error) {
	publishing, err := d.transitionPublication(ctx, publication, plan.fence, store.PublicationPublishing,
		publicationOperationID("publishing", plan.task), mustACPDomainDigest("publication-publishing", publication.ID), nil, nil, nil, "")
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			latest, getErr := d.Store.GetPublication(ctx, publication.ID)
			if getErr == nil && latest.State == store.PublicationCancelledBeforePublish {
				if deliveryErr := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPrepared, store.PromptDeliveryCancelledBeforePublish, "cancel-before-publish", ""); deliveryErr != nil {
					return nil, acpPublicationResult{}, deliveryErr
				}
				if reclaimErr := d.reclaimStandaloneTaskBranchClaim(ctx, plan.task, plan.attemptID, plan.fence, latest); reclaimErr != nil {
					return nil, acpPublicationResult{}, reclaimErr
				}
				return nil, acpPublicationResult{PublicationID: latest.ID, Status: publicationTaskDeliveryStatus(plan.workspace, plan.baseline, plan.delta, latest, plan.branch)}, errACPPublicationCancelled
			}
		}
		return nil, acpPublicationResult{}, err
	}
	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPrepared, store.PromptDeliveryPublishing, "publication-publishing", ""); err != nil {
		return nil, acpPublicationResult{}, err
	}
	return publishing, acpPublicationResult{}, nil
}

func (d *ACPDispatcher) pushPublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	prepared *store.PreparedPublicationReceipt,
	preparedTransport publisherservice.PreparedPublication,
) (*store.Publication, publicationDeltaPush, error) {
	publishOperation := publicationOperationID("publish", plan.task)
	publishRequest := publisher.PublishRequest{
		PublicationID: publication.ID, PublicationGeneration: publication.Generation, OperationID: publishOperation,
		Target: plan.target, TargetRef: plan.targetRef, Claim: publisherBranchClaim(*plan.claim), RemoteBefore: publisherRemoteRef(plan.claim.LastVerified),
		ExpectedCommitOID: prepared.CommitSHA, BundleDigest: prepared.BundleDigest,
	}
	publishServiceRequest := publisherservice.PublicationPublishRequest{
		Metadata:      publisherservice.OperationMetadata{Namespace: plan.task.Namespace, PublicationID: publication.ID, OperationID: publishOperation},
		CredentialRef: plan.writeCredential, Prepared: preparedTransport, Request: publishRequest,
	}
	publishResponse, publishErr := runExternalEffect(ctx, d.Store, plan.fence, store.ExternalEffectIdentity{
		Kind: publisherPublishOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: publishOperation,
	}, publishServiceRequest, func(callCtx context.Context) (publisherservice.PublicationPublishResponse, error) {
		if !d.publicationCheckStillValid(callCtx, publication, plan.recoveryContext()) {
			return publisherservice.PublicationPublishResponse{}, publicationCheckFailure(prePushValidationConflictReason)
		}
		return d.Publisher.Publish(callCtx, publishServiceRequest)
	})
	publishReceipt := &store.PublishOperationReceipt{
		OperationID: publishOperation, RequestDigest: mustACPDomainDigest("publisher-publish", publishRequest),
		TargetRepositoryID: plan.target.ID, TargetRef: plan.targetRef, RemoteBefore: plan.claim.LastVerified,
		ExpectedCommitSHA: prepared.CommitSHA, AcknowledgementUnknown: publishErr != nil, PublishedAt: time.Now().UTC(),
	}
	if publishErr == nil {
		publishReceipt.OperationID = publishResponse.Receipt.OperationID
		publishReceipt.RequestDigest = publishResponse.Receipt.RequestDigest
		publishReceipt.AcknowledgementUnknown = publishResponse.Receipt.Outcome == publisher.PublishOutcomeUnknown
	}
	verifying, err := d.transitionPublication(ctx, publication, plan.fence, store.PublicationVerifying,
		publishReceipt.OperationID, publishReceipt.RequestDigest, nil, publishReceipt, nil, "")
	if err != nil {
		return nil, publicationDeltaPush{}, err
	}
	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryPublishing, store.PromptDeliveryVerifying, "publication-verifying", ""); err != nil {
		return nil, publicationDeltaPush{}, err
	}
	return verifying, publicationDeltaPush{receipt: publishReceipt, err: publishErr}, nil
}

func (d *ACPDispatcher) verifyPublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	prepared *store.PreparedPublicationReceipt,
	preparedTransport publisherservice.PreparedPublication,
) (publicationDeltaVerdict, error) {
	verifyOperation := publicationOperationID("verify", plan.task)
	verifyRequest := publisherservice.PublicationVerifyRequest{
		Metadata:      publisherservice.OperationMetadata{Namespace: plan.task.Namespace, PublicationID: publication.ID, OperationID: verifyOperation},
		CredentialRef: plan.targetReadCredential, Prepared: preparedTransport,
		Request: publisher.VerifyRequest{
			PublicationID: publication.ID, PublicationGeneration: publication.Generation, OperationID: verifyOperation,
			Target: plan.target, TargetRef: plan.targetRef, Claim: publisherBranchClaim(*plan.claim), ExpectedCommitOID: prepared.CommitSHA,
			BundleDigest: prepared.BundleDigest,
		},
	}
	verifyResponse, verifyErr := runExternalEffect(ctx, d.Store, plan.fence, store.ExternalEffectIdentity{
		Kind: publisherVerifyOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: verifyOperation,
	}, verifyRequest, func(callCtx context.Context) (publisherservice.PublicationVerifyResponse, error) {
		return d.Publisher.Verify(callCtx, verifyRequest)
	})
	verification := &store.PublicationVerificationReceipt{
		OperationID: verifyOperation, RequestDigest: mustACPDomainDigest("publisher-verify-unknown", publication.ID),
		Outcome: store.PublicationOutcomeUnknown, ExpectedCommitSHA: prepared.CommitSHA,
		ObservedRemote: store.RemoteRefState{}, VerifiedAt: time.Now().UTC(),
	}
	terminalReason := ""
	if verifyErr == nil {
		verification = storeVerificationReceipt(verifyResponse.Receipt)
		switch verification.Outcome {
		case store.PublicationDeliveryConflict:
			terminalReason = "publication remote state conflicts with the durable BranchClaim"
		case store.PublicationOutcomeUnknown:
			terminalReason = "publication remote outcome could not be independently observed"
		case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
			store.PublicationVerifying, store.PublicationVerifiedExact, store.PublicationDeliveredSuperseded,
			store.PublicationCancelledBeforePublish, store.PublicationCredentialBlocked,
			store.PublicationPreparationFailed:
		}
	} else {
		terminalReason = "publication remote outcome could not be independently observed"
		if err := settleACPExternalEffect(ctx, d, plan.fence, store.ExternalEffectIdentity{
			Kind: publisherVerifyOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: verifyOperation,
		}, store.ExternalEffectOutcomeUnknown, nil); err != nil {
			return publicationDeltaVerdict{}, err
		}
	}
	return publicationDeltaVerdict{verification: verification, terminalReason: terminalReason}, nil
}

func publicationDeltaDelivered(verification *store.PublicationVerificationReceipt) bool {
	return verification.Outcome == store.PublicationVerifiedExact || verification.Outcome == store.PublicationDeliveredSuperseded
}

func (d *ACPDispatcher) settleFailedPublicationDeltaPush(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	publishReceipt *store.PublishOperationReceipt,
	verification *store.PublicationVerificationReceipt,
) error {
	publishOperation := publicationOperationID("publish", plan.task)
	publishIdentity := store.ExternalEffectIdentity{Kind: publisherPublishOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: publishOperation}
	if !publicationDeltaDelivered(verification) {
		return settleACPExternalEffect(ctx, d, plan.fence, publishIdentity, store.ExternalEffectOutcomeUnknown, nil)
	}
	reconciled := publisherservice.PublicationPublishResponse{
		OperationID: publishOperation, RequestDigest: publishReceipt.RequestDigest,
		Receipt: publisher.PublishReceipt{
			PublicationID: publication.ID, PublicationGeneration: publication.Generation,
			OperationID: publishOperation, RequestDigest: publishReceipt.RequestDigest, Outcome: publisher.PublishAcknowledged,
			TargetRepositoryID: plan.target.ID, TargetRef: plan.targetRef, RemoteBefore: publisherRemoteRef(publishReceipt.RemoteBefore),
			ExpectedCommitOID: publishReceipt.ExpectedCommitSHA, ObservedRemote: publisher.RemoteRef{OID: publishReceipt.ExpectedCommitSHA},
		},
	}
	return settleACPExternalEffect(ctx, d, plan.fence, publishIdentity, store.ExternalEffectSucceeded, reconciled)
}

func (d *ACPDispatcher) recordPublicationDeltaPullRequestIntent(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	verification *store.PublicationVerificationReceipt,
) (*store.Publication, error) {
	if publication.PRIntent != nil {
		return publication, nil
	}
	baseRef, baseErr := canonicalWorkspaceBranchRef(plan.workspace.PRBaseBranch)
	if baseErr != nil {
		return nil, baseErr
	}
	intent := store.PullRequestIntent{
		BaseRepositoryID: plan.pullRequestBase.ID, BaseRef: baseRef, HeadRepositoryID: plan.target.ID, HeadRef: plan.targetRef,
		PublicationGeneration: publication.Generation, ExpectedHeadSHA: verification.ObservedRemote.SHA,
	}
	intentOperation := publicationOperationID("pr-intent", plan.task)
	intentDigest, digestErr := acpDomainDigest("publication-pr-intent", map[string]any{publicationIDField: publication.ID, intentField: intent})
	if digestErr != nil {
		return nil, digestErr
	}
	return d.Store.SetPublicationPRIntent(ctx, store.SetPublicationPRIntentRequest{
		ID: publication.ID, Fence: plan.fence, ExpectedVersion: publication.Version, ExpectedGeneration: publication.Generation,
		ExpectedState: store.PublicationVerifying, Intent: intent, OperationID: intentOperation,
		OperationDigest: intentDigest, UpdatedAt: time.Now().UTC(),
	})
}

func (d *ACPDispatcher) reconcilePublicationDeltaPullRequest(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	prepared *store.PreparedPublicationReceipt,
	verdict publicationDeltaVerdict,
	prPresentation bool,
) (*store.Publication, publicationDeltaVerdict, error) {
	forgeIntent := withTaskPullRequestMetadata(publisher.PullRequestIntent{
		BaseRepository: plan.pullRequestBase, BaseRef: publication.PRIntent.BaseRef,
		HeadRepository: plan.target, HeadRef: publication.PRIntent.HeadRef,
		PublicationGeneration: publication.Generation, ExpectedHeadOID: publication.PRIntent.ExpectedHeadSHA,
		SessionUID: publication.SessionUID,
	}, plan.task)
	prOperation := publicationOperationID("pr-reconcile", plan.task)
	prRequest := publisherservice.PullRequestReconcileRequest{
		Metadata:      publisherservice.OperationMetadata{Namespace: plan.task.Namespace, PublicationID: publication.ID, OperationID: prOperation},
		CredentialRef: publisherForgeCredentialReference(plan.workspace.ForgeCredentialRef),
		Intent:        forgeIntent,
	}
	prRequest, err := d.persistedPullRequestRequest(ctx, prRequest, prPresentation)
	if err != nil {
		return nil, publicationDeltaVerdict{}, err
	}
	prResponse, prErr := runExternalEffect(ctx, d.Store, plan.fence, store.ExternalEffectIdentity{
		Kind: publisherPullRequestOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: prOperation,
	}, prRequest, func(callCtx context.Context) (publisherservice.PullRequestReconcileResponse, error) {
		return d.Publisher.ReconcilePullRequest(callCtx, prRequest)
	})
	if prErr != nil {
		if err := settleACPExternalEffect(ctx, d, plan.fence, store.ExternalEffectIdentity{
			Kind: publisherPullRequestOperation, Namespace: plan.task.Namespace, AggregateID: publication.ID, OperationID: prOperation,
		}, store.ExternalEffectOutcomeUnknown, nil); err != nil {
			return nil, publicationDeltaVerdict{}, err
		}
		verdict.verification = &store.PublicationVerificationReceipt{
			OperationID: publicationOperationID("verify", plan.task), RequestDigest: mustACPDomainDigest("publisher-pr-unknown", publication.ID),
			Outcome: store.PublicationOutcomeUnknown, ExpectedCommitSHA: prepared.CommitSHA,
			ObservedRemote: store.RemoteRefState{}, VerifiedAt: time.Now().UTC(),
		}
		verdict.terminalReason = "pull request reconciliation outcome could not be established"
		return publication, verdict, nil
	}
	storedReceipt := store.PullRequestOperationReceipt{
		OperationID: prResponse.OperationID, RequestDigest: prResponse.RequestDigest,
		IntentKey: prResponse.Receipt.IntentKey, ForgeID: prResponse.Receipt.ForgeID,
		URL: prResponse.Receipt.URL, State: string(prResponse.Receipt.State), HeadSHA: prResponse.Receipt.HeadOID,
		ReconciledAt: time.Now().UTC(),
	}
	receiptOperation := publicationOperationID("pr-receipt", plan.task)
	receiptDigest, digestErr := acpDomainDigest("publication-pr-receipt", map[string]any{publicationIDField: publication.ID, "receipt": storedReceipt})
	if digestErr != nil {
		return nil, publicationDeltaVerdict{}, digestErr
	}
	publication, err = d.Store.SetPublicationPRReceipt(ctx, store.SetPublicationPRReceiptRequest{
		ID: publication.ID, Fence: plan.fence, ExpectedVersion: publication.Version, ExpectedGeneration: publication.Generation,
		ExpectedState: store.PublicationVerifying, Receipt: storedReceipt,
		OperationID: receiptOperation, OperationDigest: receiptDigest, UpdatedAt: storedReceipt.ReconciledAt,
	})
	if err != nil {
		return nil, publicationDeltaVerdict{}, err
	}
	verdict.pullRequest = taskPullRequestReceipt(prResponse.Receipt, plan.workspace, plan.branch)
	return publication, verdict, nil
}

func (d *ACPDispatcher) finishPublicationDelta(
	ctx context.Context,
	plan claimedPublicationDelta,
	publication *store.Publication,
	verdict publicationDeltaVerdict,
) (acpPublicationResult, error) {
	publication, err := d.transitionPublication(ctx, publication, plan.fence, verdict.verification.Outcome,
		verdict.verification.OperationID, verdict.verification.RequestDigest, nil, nil, verdict.verification, verdict.terminalReason)
	if err != nil {
		return acpPublicationResult{}, err
	}
	if err := d.transitionDelivery(ctx, plan.attemptID, plan.fence, store.PromptDeliveryVerifying, promptDeliveryForPublication(publication.State),
		"publication-verified", verdict.terminalReason); err != nil {
		return acpPublicationResult{}, err
	}

	status := publicationTaskDeliveryStatus(plan.workspace, plan.baseline, plan.delta, publication, plan.branch)
	status.PRReceipt = verdict.pullRequest
	if cancelledAfterPublish, cancelErr := d.taskCancellationRequested(ctx, plan.task); cancelErr == nil && cancelledAfterPublish {
		status.Reason = corev1alpha1.TaskDeliveryReasonCancellationRequestedAfterPublish
		status.Message = "cancellation was requested after publication won the durable CAS; delivery reconciliation completed"
	}
	result := acpPublicationResult{PublicationID: publication.ID, Status: status}
	if err := d.reclaimStandaloneTaskBranchClaim(ctx, plan.task, plan.attemptID, plan.fence, publication); err != nil {
		return acpPublicationResult{}, err
	}
	switch publication.State {
	case store.PublicationVerifiedExact, store.PublicationDeliveredSuperseded:
		return result, nil
	case store.PublicationDeliveryConflict:
		return result, &acpDeliveryError{state: status.State, outcome: status.Outcome, reason: "DeliveryConflict", message: "publication remote verification found a conflicting branch state"}
	case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
		store.PublicationVerifying, store.PublicationCancelledBeforePublish,
		store.PublicationCredentialBlocked, store.PublicationPreparationFailed,
		store.PublicationOutcomeUnknown:
	}
	return result, &acpDeliveryError{state: status.State, outcome: status.Outcome, reason: "PublicationOutcomeUnknown", message: "publication outcome remains unknown after bounded verification"}
}

func canonicalWorkspaceBranchRef(branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if strings.HasPrefix(branch, "refs/heads/") {
		if err := store.ValidateFullBranchRef(branch); err != nil {
			return "", err
		}
		return branch, nil
	}
	ref := "refs/heads/" + branch
	if err := store.ValidateFullBranchRef(ref); err != nil {
		return "", err
	}
	return ref, nil
}

func taskPullRequestReceipt(receipt publisher.PullRequestReceipt, workspace *corev1alpha1.WorkspaceConfig, headBranch string) *corev1alpha1.TaskPullRequestReceipt {
	result := &corev1alpha1.TaskPullRequestReceipt{
		ID: receipt.ForgeID, URL: receipt.URL, State: string(receipt.State),
		BaseBranch: strings.TrimPrefix(workspace.PRBaseBranch, "refs/heads/"), HeadBranch: headBranch, HeadSHA: receipt.HeadOID,
	}
	if number, ok := pullRequestNumberFromForgeID(receipt.ForgeID); ok {
		result.Number = number
	}
	return result
}

func pullRequestNumberFromForgeID(forgeID string) (int64, bool) {
	parts := strings.Split(strings.TrimSpace(forgeID), ":")
	if len(parts) < 3 || parts[0] != "github" {
		return 0, false
	}
	number, err := strconv.ParseInt(parts[len(parts)-1], 10, 32)
	return number, err == nil && number > 0
}

var errACPPublicationCancelled = errors.New("publication cancelled before publish")

type acpDeliveryError struct {
	state   corev1alpha1.TaskDeliveryState
	outcome corev1alpha1.TaskDeliveryOutcome
	reason  corev1alpha1.TaskDeliveryReason
	message string
}

func (e *acpDeliveryError) Error() string { return e.message }

func (d *ACPDispatcher) terminalizeDeliveryError(ctx context.Context, attemptID string, fence store.ControllerEpochFence, status corev1alpha1.TaskDeliveryStatus) error {
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	if store.IsTerminalPromptDeliveryState(attempt.DeliveryState) {
		return nil
	}
	target := store.PromptDeliveryConflict
	switch status.State {
	case corev1alpha1.TaskDeliveryStateCredentialBlocked:
		target = store.PromptDeliveryCredentialBlocked
	case corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown:
		target = store.PromptDeliveryPublicationOutcomeUnknown
	case corev1alpha1.TaskDeliveryStateNotRequested, corev1alpha1.TaskDeliveryStateValidating,
		corev1alpha1.TaskDeliveryStatePreparing, corev1alpha1.TaskDeliveryStatePrepared,
		corev1alpha1.TaskDeliveryStatePublishing, corev1alpha1.TaskDeliveryStateVerifying,
		corev1alpha1.TaskDeliveryStateVerifiedExact, corev1alpha1.TaskDeliveryStateDeliveredSuperseded,
		corev1alpha1.TaskDeliveryStateReadValidated, corev1alpha1.TaskDeliveryStateNoChange,
		corev1alpha1.TaskDeliveryStateCancelledBeforePublish,
		corev1alpha1.TaskDeliveryStateReadOnlyWorkspaceModified,
		corev1alpha1.TaskDeliveryStateDeliveryConflict:
	}
	if err := store.ValidatePromptDeliveryTransition(attempt.DeliveryState, target); err != nil {
		return err
	}
	return d.transitionDelivery(ctx, attemptID, fence, attempt.DeliveryState, target, "publication-terminal-error", status.Message)
}

func publishCredentialRefusalCode(err error) string {
	var clientErr *publisherservice.ClientError
	if errors.As(err, &clientErr) && workspacecredential.IsTerminalCode(clientErr.Response.Code) {
		return clientErr.Response.Code
	}
	return ""
}

func credentialBlockedPublisherCode(code string) bool {
	switch code {
	case "credential_unavailable", "credential_broker_rejected":
		return true
	default:
		return workspacecredential.IsTerminalCode(code)
	}
}

func classifyPublisherDeliveryError(reason string, err error) error {
	state := corev1alpha1.TaskDeliveryStateDeliveryConflict
	outcome := corev1alpha1.TaskDeliveryOutcomeDeliveryConflict
	var clientErr *publisherservice.ClientError
	if errors.As(err, &clientErr) && !clientErr.Response.Retryable &&
		(clientErr.StatusCode == 401 || clientErr.StatusCode == 403 || credentialBlockedPublisherCode(clientErr.Response.Code)) {
		state = corev1alpha1.TaskDeliveryStateCredentialBlocked
		outcome = corev1alpha1.TaskDeliveryOutcomeCredentialBlocked
	}
	return &acpDeliveryError{state: state, outcome: outcome, reason: corev1alpha1.TaskDeliveryReason(reason), message: err.Error()}
}

func publicationPrepareFailureReason(err error) string {
	clientErr, ok := errors.AsType[*publisherservice.ClientError](err)
	if !ok || clientErr.Response.Code != "unsafe_delta" {
		return acpPublicationPrepareFailedReason
	}
	stage, known := publisher.ParseDeltaRejectionStage(clientErr.Response.Stage)
	if !known {
		return acpPublicationPrepareFailedReason
	}
	return acpPublicationUnsafeDeltaReasonPrefix + string(stage)
}

func (d *ACPDispatcher) refreshBranchClaimBaseline(
	ctx context.Context,
	task *corev1alpha1.Task,
	fence store.ControllerEpochFence,
	target publisher.Repository,
	claim *store.BranchClaim,
	expected store.RemoteRefState,
	credential *publisherservice.CredentialReference,
) (*store.BranchClaim, error) {
	if claim.LastVerified.Equal(expected) {
		return claim, nil
	}
	probe := *claim
	probe.LastVerified = expected
	operationID := publicationOperationID(ACPClaimRefreshOperationKind, task)
	request := publisherservice.PublicationPreflightRequest{
		Metadata:      publisherservice.OperationMetadata{Namespace: task.Namespace, PublicationID: publicationID(task), OperationID: operationID},
		CredentialRef: credential,
		Request:       publisher.PreflightRequest{Target: target, Claim: publisherBranchClaim(probe)},
	}
	identity := store.ExternalEffectIdentity{Kind: ACPClaimRefreshEffectKind, Namespace: task.Namespace, AggregateID: publicationID(task), OperationID: operationID}
	response, err := runACPExternalEffectWithRetry(ctx, d, fence, identity, request, func(callCtx context.Context) (publisherservice.PublicationPreflightResponse, error) {
		return d.Publisher.PreflightPublication(callCtx, request)
	})
	if err != nil {
		if settleErr := settleACPExternalEffectError(ctx, d, fence, identity, err); settleErr != nil {
			return nil, fmt.Errorf("settle branch-claim refresh effect: %w", settleErr)
		}
		return nil, classifyPublisherDeliveryError("BranchClaimRefreshFailed", err)
	}
	if !response.Result.Matches || !response.Result.Observed.Equal(publisherRemoteRef(expected)) {
		return nil, &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason: "BranchMoved", message: "publication branch does not match the requested exact remote head",
		}
	}
	digest := mustACPDomainDigest("branch-claim-refresh", map[string]any{"claim": claim.ID, transitionFromField: claim.LastVerified, "to": expected, "task": task.UID})
	updated, err := d.Store.CompareAndSwapBranchClaim(ctx, store.BranchClaimCAS{
		ID: claim.ID, Fence: fence,
		ExpectedVersion: claim.Version, ExpectedGeneration: claim.Generation, NewGeneration: claim.Generation,
		ExpectedLastVerified: claim.LastVerified, NewLastVerified: expected,
		ExpectedAvailability: claim.Availability, NewAvailability: store.BranchClaimAvailable,
		OperationID: operationID, OperationDigest: digest, UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func expectedPublicationRemoteState(
	workspace *corev1alpha1.WorkspaceConfig,
	session *acpTaskSession,
	target publisher.Repository,
	targetRef string,
) (store.RemoteRefState, error) {
	if session != nil && session.VerifiedBaseline != nil {
		baseline := session.VerifiedBaseline
		if err := validateSessionExpectedRemoteSHA(workspace, baseline); err != nil {
			return store.RemoteRefState{}, err
		}
		if !sameWorkspaceRepositoryIdentity(baseline.RepositoryID, target.ID) || baseline.Ref != targetRef {
			return store.RemoteRefState{}, fmt.Errorf("verified session baseline does not match the publication target")
		}
		return store.RemoteRefState{SHA: baseline.SHA}, nil
	}
	if workspace != nil && strings.TrimSpace(workspace.ExpectedRemoteSHA) != "" {
		return store.RemoteRefState{SHA: strings.TrimSpace(workspace.ExpectedRemoteSHA)}, nil
	}
	return store.RemoteRefState{Absent: true}, nil
}

func (d *ACPDispatcher) ensureBranchClaim(
	ctx context.Context,
	fence store.ControllerEpochFence,
	target publisher.Repository,
	targetRef string,
	ownerKind store.BranchClaimOwnerKind,
	ownerUID string,
	expected store.RemoteRefState,
	incarnation string,
) (*store.BranchClaim, bool, error) {
	id, err := store.CanonicalBranchClaimID(target.ID, targetRef)
	if err != nil {
		return nil, false, err
	}
	digest, err := branchClaimRequestDigest(target.ID, targetRef, ownerKind, ownerUID, expected, incarnation)
	if err != nil {
		return nil, false, err
	}
	legacyDigest, err := legacyBranchClaimRequestDigest(target.ID, targetRef, ownerKind, ownerUID, expected)
	if err != nil {
		return nil, false, err
	}
	existing, err := d.Store.GetBranchClaim(ctx, id)
	if err == nil {
		if existing.RepositoryID != target.ID || existing.Ref != targetRef || existing.OwnerKind != ownerKind || existing.OwnerUID != ownerUID {
			return nil, false, fmt.Errorf("publication branch is already claimed by a different owner")
		}
		if ownerKind == store.BranchClaimOwnerTask && existing.RequestDigest != digest {
			if existing.RequestDigest != legacyDigest || !d.persistedPublicationOwnsLegacyClaim(ctx, incarnation, existing, expected) {
				return nil, false, fmt.Errorf("publication branch is already claimed by a different owner")
			}
		}
		return existing, false, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	request := &store.BranchClaim{
		ID: id, RepositoryID: target.ID, Ref: targetRef, OwnerKind: ownerKind, OwnerUID: ownerUID,
		Generation: 1, LastVerified: expected, Availability: store.BranchClaimAvailable,
		RequestDigest: digest, CreatedAt: time.Now().UTC(),
	}
	return d.Store.CreateBranchClaimWithResult(ctx, request, fence)
}

func (d *ACPDispatcher) persistedPublicationOwnsLegacyClaim(
	ctx context.Context,
	publicationID string,
	claim *store.BranchClaim,
	expected store.RemoteRefState,
) bool {
	if claim == nil || strings.TrimSpace(publicationID) == "" {
		return false
	}
	publication, err := d.Store.GetPublication(ctx, publicationID)
	if err != nil {
		return false
	}
	return publication.ID == publicationID && publication.TaskUID == claim.OwnerUID &&
		publication.BranchClaimID == claim.ID && publication.BranchClaimGeneration == claim.Generation &&
		publication.TargetRepositoryID == claim.RepositoryID && publication.TargetRef == claim.Ref &&
		publication.Baseline.Equal(expected)
}

func (d *ACPDispatcher) withUnpublishedBranchClaimCleanup(
	ctx context.Context,
	fence store.ControllerEpochFence,
	claim *store.BranchClaim,
	expectedRequestDigest string,
	publicationID string,
	cause error,
) error {
	if claim == nil || claim.RequestDigest != expectedRequestDigest {
		return cause
	}
	if _, err := d.Store.GetPublication(ctx, publicationID); err == nil {
		return cause
	} else if !errors.Is(err, store.ErrNotFound) {
		return errors.Join(cause, fmt.Errorf("check unpublished branch claim: %w", err))
	}
	cleanupErr := d.Store.ReclaimBranchClaim(ctx, store.ReclaimBranchClaimRequest{
		ID: claim.ID, Fence: fence, ExpectedVersion: claim.Version, ExpectedGeneration: claim.Generation,
		ExpectedRepositoryID: claim.RepositoryID, ExpectedRef: claim.Ref,
		ExpectedOwnerKind: claim.OwnerKind, ExpectedOwnerUID: claim.OwnerUID,
		ExpectedLastVerified: claim.LastVerified, ExpectedAvailability: claim.Availability,
		ExpectedRequestDigest: claim.RequestDigest,
	})
	if cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("reclaim unpublished branch claim: %w", cleanupErr))
	}
	return cause
}

func branchClaimRequestDigest(
	repositoryID, ref string,
	ownerKind store.BranchClaimOwnerKind,
	ownerUID string,
	expected store.RemoteRefState,
	incarnation string,
) (string, error) {
	payload := map[string]any{
		"repository": repositoryID,
		refField:     ref,
		"ownerKind":  ownerKind,
		"ownerUID":   ownerUID,
		"expected":   expected,
	}
	if strings.TrimSpace(incarnation) == "" {
		if ownerKind == store.BranchClaimOwnerTask {
			return "", fmt.Errorf("task-owned branch claim requires an immutable incarnation")
		}
	} else {
		payload["incarnation"] = incarnation
	}
	return acpDomainDigest("branch-claim", payload)
}

func legacyBranchClaimRequestDigest(
	repositoryID, ref string,
	ownerKind store.BranchClaimOwnerKind,
	ownerUID string,
	expected store.RemoteRefState,
) (string, error) {
	return acpDomainDigest("branch-claim", map[string]any{
		"repository": repositoryID,
		refField:     ref,
		"ownerKind":  ownerKind,
		"ownerUID":   ownerUID,
		"expected":   expected,
	})
}

func taskPublicationCommitMessage(task *corev1alpha1.Task) string {
	if task.Spec.Workspace != nil {
		if message := strings.TrimRight(task.Spec.Workspace.CommitMessage, "\n"); strings.TrimSpace(message) != "" {
			return message + "\n"
		}
	}
	return "orka: apply agent task " + task.Name + "\n"
}

func taskPublicationCommitIdentity(task *corev1alpha1.Task) (string, string, error) {
	if task == nil || task.Spec.Workspace == nil {
		return publisher.CommitAuthorName, publisher.CommitAuthorEmail, nil
	}
	return publisher.ValidateCommitIdentity(task.Spec.Workspace.CommitAuthorName, task.Spec.Workspace.CommitAuthorEmail)
}

func taskPublicationWireCommitIdentity(task *corev1alpha1.Task) (string, string, error) {
	name, email, err := taskPublicationCommitIdentity(task)
	if err != nil {
		return "", "", err
	}
	if name == publisher.CommitAuthorName && email == publisher.CommitAuthorEmail {
		return "", "", nil
	}
	return name, email, nil
}

func formatCommitIdentity(name, email string) string {
	return name + " <" + email + ">"
}

func (d *ACPDispatcher) ensurePublication(ctx context.Context, task *corev1alpha1.Task, attemptID string, fence store.ControllerEpochFence, sessionUID string, source publisher.Repository, sourceRef string, target publisher.Repository, targetRef string, claim store.BranchClaim, delta harnessv2.WorkspaceDeltaDescriptor, checkProof string) (*store.Publication, error) {
	id := publicationID(task)
	commitAt := task.CreationTimestamp.Time.UTC().Truncate(time.Second)
	if commitAt.IsZero() {
		commitAt = time.Now().UTC().Truncate(time.Second)
	}
	authorName, authorEmail, err := taskPublicationCommitIdentity(task)
	if err != nil {
		return nil, err
	}
	commitIdentity := formatCommitIdentity(authorName, authorEmail)
	message := taskPublicationCommitMessage(task)
	digestPayload := map[string]any{
		"id": id, attemptIDField: attemptID, "source": source, "sourceRef": sourceRef, "target": target,
		"targetRef": targetRef, "branchClaim": claim.ID, "branchClaimGeneration": claim.Generation,
		"baseline": claim.LastVerified, artifactDigestField: delta.Artifact.Digest, "relativeRoot": delta.RelativeRoot,
		"commitMessage": message, "commitTimestamp": commitAt,
	}
	if checkProof != "" {
		digestPayload["validationProof"] = checkProof
	}
	if authorName != publisher.CommitAuthorName || authorEmail != publisher.CommitAuthorEmail {
		digestPayload["commitIdentity"] = commitIdentity
	}
	if task.Spec.Workspace != nil && task.Spec.Workspace.CommitSigningCredentialRef != nil &&
		strings.TrimSpace(task.Spec.Workspace.CommitSigningCredentialRef.Name) != "" {
		digestPayload["commitSigningCredentialRef"] = strings.TrimSpace(task.Spec.Workspace.CommitSigningCredentialRef.Name)
	}
	requestDigest, err := acpDomainDigest("publication", digestPayload)
	if err != nil {
		return nil, err
	}
	return d.Store.CreatePublication(ctx, &store.Publication{
		ID: id, Namespace: task.Namespace, Generation: acpPublicationGeneration,
		TaskUID: string(task.UID), Attempt: int64(task.Status.Execution.Attempt), PromptID: task.Status.Execution.PromptID,
		SessionUID: sessionUID, BranchClaimID: claim.ID, BranchClaimGeneration: claim.Generation,
		SourceRepositoryID: source.ID, SourceRef: sourceRef, SourceBaselineSHA: delta.VerifiedBaseline.Revision,
		TargetRepositoryID: target.ID, TargetRef: targetRef,
		Baseline: claim.LastVerified, ArtifactID: string(delta.Artifact.ArtifactID), ArtifactDigest: delta.Artifact.Digest,
		ArtifactSizeBytes: delta.Artifact.SizeBytes, ArtifactMediaType: delta.Artifact.MediaType,
		PublicationCredentialRef: task.Spec.Workspace.PublicationWriteCredential().Name,
		CommitIdentity:           commitIdentity,
		CommitMessage:            message, CommitTimestamp: commitAt, RequestDigest: requestDigest, CreatedAt: time.Now().UTC(),
	}, fence)
}

//nolint:gocyclo // Ambiguous-create recovery intentionally compares the complete immutable Publication identity in one audit point.
func publicationMatchesCreation(
	publication *store.Publication,
	task *corev1alpha1.Task,
	attemptID string,
	sessionUID string,
	source publisher.Repository,
	sourceRef string,
	target publisher.Repository,
	targetRef string,
	claim *store.BranchClaim,
	delta harnessv2.WorkspaceDeltaDescriptor,
	checkProof string,
) bool {
	if publication == nil || task == nil || task.Status.Execution == nil || claim == nil || delta.Artifact == nil {
		return false
	}
	commitAt := publication.CommitTimestamp
	if !task.CreationTimestamp.IsZero() {
		expectedCommitAt := task.CreationTimestamp.Time.UTC().Truncate(time.Second)
		if !commitAt.Equal(expectedCommitAt) {
			return false
		}
	}
	authorName, authorEmail, err := taskPublicationCommitIdentity(task)
	if err != nil {
		return false
	}
	commitIdentity := formatCommitIdentity(authorName, authorEmail)
	message := taskPublicationCommitMessage(task)
	digestPayload := map[string]any{
		"id": publicationIDForTask(task), attemptIDField: attemptID, "source": source, "sourceRef": sourceRef, "target": target,
		"targetRef": targetRef, "branchClaim": claim.ID, "branchClaimGeneration": claim.Generation,
		"baseline": claim.LastVerified, artifactDigestField: delta.Artifact.Digest, "relativeRoot": delta.RelativeRoot,
		"commitMessage": message, "commitTimestamp": commitAt,
	}
	if checkProof != "" {
		digestPayload["validationProof"] = checkProof
	}
	if authorName != publisher.CommitAuthorName || authorEmail != publisher.CommitAuthorEmail {
		digestPayload["commitIdentity"] = commitIdentity
	}
	if task.Spec.Workspace != nil && task.Spec.Workspace.CommitSigningCredentialRef != nil &&
		strings.TrimSpace(task.Spec.Workspace.CommitSigningCredentialRef.Name) != "" {
		digestPayload["commitSigningCredentialRef"] = strings.TrimSpace(task.Spec.Workspace.CommitSigningCredentialRef.Name)
	}
	expectedDigest, err := acpDomainDigest("publication", digestPayload)
	if err != nil {
		return false
	}
	credentialName := ""
	if task.Spec.Workspace != nil && task.Spec.Workspace.PublicationWriteCredential() != nil {
		credentialName = strings.TrimSpace(task.Spec.Workspace.PublicationWriteCredential().Name)
	}
	return publication.ID == publicationIDForTask(task) && publication.Namespace == task.Namespace &&
		publication.Generation == acpPublicationGeneration &&
		publication.TaskUID == string(task.UID) && publication.Attempt == int64(task.Status.Execution.Attempt) &&
		publication.PromptID == task.Status.Execution.PromptID && publication.SessionUID == sessionUID &&
		publication.BranchClaimID == claim.ID && publication.BranchClaimGeneration == claim.Generation &&
		publication.SourceRepositoryID == source.ID && publication.SourceRef == sourceRef &&
		publication.TargetRepositoryID == target.ID && publication.TargetRef == targetRef &&
		publication.SourceBaselineSHA == delta.VerifiedBaseline.Revision && publication.Baseline.Equal(claim.LastVerified) &&
		publication.ArtifactID == string(delta.Artifact.ArtifactID) &&
		publication.ArtifactDigest == delta.Artifact.Digest && publication.ArtifactSizeBytes == delta.Artifact.SizeBytes &&
		publication.ArtifactMediaType == delta.Artifact.MediaType && publication.PublicationCredentialRef == credentialName &&
		publication.CommitIdentity == commitIdentity &&
		publication.CommitMessage == message && publication.RequestDigest == expectedDigest
}

func (d *ACPDispatcher) transitionPublication(ctx context.Context, publication *store.Publication, fence store.ControllerEpochFence, state store.PublicationState, operationID, operationDigest string, prepared *store.PreparedPublicationReceipt, published *store.PublishOperationReceipt, verified *store.PublicationVerificationReceipt, reason string) (*store.Publication, error) {
	return d.Store.TransitionPublication(ctx, store.PublicationTransition{
		ID: publication.ID, Fence: fence, ExpectedVersion: publication.Version, ExpectedGeneration: publication.Generation,
		ExpectedState: publication.State, NewState: state, OperationID: operationID, OperationDigest: operationDigest,
		PreparedReceipt: prepared, PublishReceipt: published, VerificationReceipt: verified,
		TerminalReason: reason, UpdatedAt: time.Now().UTC(),
	})
}

func (d *ACPDispatcher) transitionPublicationTerminal(ctx context.Context, publication *store.Publication, fence store.ControllerEpochFence, state store.PublicationState, reason string) error {
	_, err := d.transitionPublication(ctx, publication, fence, state, publicationOperationID("terminal", nil), mustACPDomainDigest("publication-terminal", map[string]any{"id": publication.ID, stateField: state}), nil, nil, nil, reason)
	return err
}

func (d *ACPDispatcher) taskCancellationRequested(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	latest := &corev1alpha1.Task{}
	if err := d.APIReader.Get(ctx, clientObjectKey(task), latest); err != nil {
		return false, err
	}
	_, requested := latest.Annotations[labels.AnnotationCancelRequested]
	return !latest.DeletionTimestamp.IsZero() || latest.Status.Phase == corev1alpha1.TaskPhaseCancelled || requested, nil
}

//nolint:gocyclo // Reclamation deliberately verifies every durable publication, attempt, effect, owner, and baseline fence together.
func (d *ACPDispatcher) reclaimStandaloneTaskBranchClaim(
	ctx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
	publication *store.Publication,
) error {
	if publication == nil {
		return fmt.Errorf("publication is required for branch-claim reclamation")
	}
	if publication.SessionUID != "" {
		return nil
	}
	if task == nil || task.Status.Execution == nil {
		return fmt.Errorf("task execution identity is required for branch-claim reclamation")
	}
	if !store.IsTerminalPublicationState(publication.State) {
		return fmt.Errorf("publication %s is not terminal", publication.ID)
	}
	if publication.State == store.PublicationOutcomeUnknown {
		return nil
	}
	if publication.ID != publicationIDForTask(task) || publication.Namespace != task.Namespace ||
		publication.TaskUID != string(task.UID) || publication.Attempt != int64(task.Status.Execution.Attempt) ||
		publication.PromptID != task.Status.Execution.PromptID {
		return fmt.Errorf("publication %s does not match the immutable Task execution identity", publication.ID)
	}
	attemptKey := store.PromptAttemptKey{
		Namespace: publication.Namespace,
		TaskUID:   publication.TaskUID,
		Attempt:   publication.Attempt,
		PromptID:  publication.PromptID,
	}
	expectedAttemptID, err := attemptKey.CanonicalID()
	if err != nil {
		return err
	}
	if attemptID != expectedAttemptID {
		return fmt.Errorf("prompt attempt identity does not match publication %s", publication.ID)
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	expectedDelivery := promptDeliveryForPublication(publication.State)
	if attempt.Key != attemptKey || !store.IsTerminalPromptExecutionState(attempt.ExecutionState) ||
		attempt.DeliveryState != expectedDelivery || !store.IsTerminalPromptDeliveryState(attempt.DeliveryState) {
		return fmt.Errorf("publication %s delivery has not settled at its exact terminal fence", publication.ID)
	}
	if err := d.ensurePublicationExternalEffectsSettled(ctx, task, publication); err != nil {
		return err
	}

	expectedClaimDigest, err := branchClaimRequestDigest(
		publication.TargetRepositoryID, publication.TargetRef, store.BranchClaimOwnerTask,
		publication.TaskUID, publication.Baseline, publication.ID,
	)
	if err != nil {
		return err
	}
	legacyClaimDigest, err := legacyBranchClaimRequestDigest(
		publication.TargetRepositoryID, publication.TargetRef, store.BranchClaimOwnerTask,
		publication.TaskUID, publication.Baseline,
	)
	if err != nil {
		return err
	}
	claim, err := d.Store.GetBranchClaim(ctx, publication.BranchClaimID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if claim.OwnerKind != store.BranchClaimOwnerTask || claim.OwnerUID != publication.TaskUID ||
		(claim.RequestDigest != expectedClaimDigest && claim.RequestDigest != legacyClaimDigest) {
		return nil
	}
	if claim.ID != publication.BranchClaimID || claim.RepositoryID != publication.TargetRepositoryID ||
		claim.Ref != publication.TargetRef || claim.Generation != publication.BranchClaimGeneration ||
		claim.Availability != store.BranchClaimAvailable || claim.BlockedReason != "" || claim.RelatedPublicationID != "" {
		return fmt.Errorf("branch claim %s does not match the terminal publication fence", claim.ID)
	}

	expectedBaseline := publication.Baseline
	if publication.State == store.PublicationVerifiedExact || publication.State == store.PublicationDeliveredSuperseded {
		verification := publication.VerificationReceipt
		if verification == nil || verification.Outcome != publication.State ||
			verification.ObservedRemote.Absent || verification.ObservedRemote.SHA == "" {
			return fmt.Errorf("verified publication lacks an exact observed remote branch head")
		}
		expectedBaseline = verification.ObservedRemote
		if !claim.LastVerified.Equal(expectedBaseline) {
			if !claim.LastVerified.Equal(publication.Baseline) {
				return fmt.Errorf("branch claim %s baseline drifted before terminal reclamation", claim.ID)
			}
			digest := mustACPDomainDigest("branch-claim-advance", map[string]any{
				"claim": claim.ID, "publication": publication.ID, shaField: expectedBaseline.SHA,
			})
			claim, err = d.Store.CompareAndSwapBranchClaim(ctx, store.BranchClaimCAS{
				ID: claim.ID, Fence: fence, ExpectedVersion: claim.Version,
				ExpectedGeneration: claim.Generation, NewGeneration: claim.Generation,
				ExpectedLastVerified: claim.LastVerified, NewLastVerified: expectedBaseline,
				ExpectedAvailability: claim.Availability, NewAvailability: store.BranchClaimAvailable,
				OperationID: publicationOperationID("claim-advance", nil), OperationDigest: digest, UpdatedAt: time.Now().UTC(),
			})
			if err != nil {
				return err
			}
		}
	} else if !claim.LastVerified.Equal(expectedBaseline) {
		return fmt.Errorf("branch claim %s baseline drifted before terminal reclamation", claim.ID)
	}

	return d.Store.ReclaimBranchClaim(ctx, store.ReclaimBranchClaimRequest{
		ID: claim.ID, Fence: fence, ExpectedVersion: claim.Version, ExpectedGeneration: claim.Generation,
		ExpectedRepositoryID: claim.RepositoryID, ExpectedRef: claim.Ref,
		ExpectedOwnerKind: store.BranchClaimOwnerTask, ExpectedOwnerUID: publication.TaskUID,
		ExpectedLastVerified: expectedBaseline, ExpectedAvailability: store.BranchClaimAvailable,
		ExpectedRequestDigest: claim.RequestDigest,
	})
}

func (d *ACPDispatcher) ensurePublicationExternalEffectsSettled(
	ctx context.Context,
	task *corev1alpha1.Task,
	publication *store.Publication,
) error {
	effects := []struct {
		kind      string
		operation string
	}{
		{kind: ACPClaimRefreshEffectKind, operation: ACPClaimRefreshOperationKind},
		{kind: "publisher.preflight", operation: "preflight"},
		{kind: publisherPrepareOperation, operation: "prepare"},
		{kind: publisherPublishOperation, operation: "publish"},
		{kind: publisherVerifyOperation, operation: "verify"},
		{kind: publisherPullRequestOperation, operation: "pr-reconcile"},
	}
	for _, candidate := range effects {
		identity := store.ExternalEffectIdentity{
			Kind: candidate.kind, Namespace: publication.Namespace, AggregateID: publication.ID,
			OperationID: publicationOperationID(candidate.operation, task),
		}
		id, err := identity.CanonicalID()
		if err != nil {
			return err
		}
		effect, err := d.Store.GetExternalEffect(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !effect.State.IsTerminal() {
			return fmt.Errorf("publication %s external effect %s has not settled", publication.ID, effect.ID)
		}
	}
	return nil
}

func publicationTaskDeliveryStatus(workspace *corev1alpha1.WorkspaceConfig, baseline harnessv2.WorkspaceBaseline, delta harnessv2.WorkspaceDeltaDescriptor, publication *store.Publication, branch string) corev1alpha1.TaskDeliveryStatus {
	status := corev1alpha1.TaskDeliveryStatus{
		PublicationID: publication.ID, Branch: branch, StartingSHA: baseline.Revision,
		ArtifactDigest: delta.Artifact.Digest, LastTransitionTime: nowMeta(),
	}
	if workspace.SourceRepository != nil {
		copyValue := *workspace.SourceRepository
		status.SourceRepository = &copyValue
	} else {
		status.SourceRepository = &corev1alpha1.RepositoryIdentity{Provider: workspaceRepositoryProviderGitHub, ID: publication.SourceRepositoryID}
	}
	if workspace.PublicationRepository != nil {
		copyValue := *workspace.PublicationRepository
		status.PublicationRepository = &copyValue
	} else {
		status.PublicationRepository = &corev1alpha1.RepositoryIdentity{Provider: workspaceRepositoryProviderGitHub, ID: publication.TargetRepositoryID}
	}
	if publication.Baseline.Absent {
		empty := ""
		status.RemoteBeforeSHA = &empty
	} else {
		value := publication.Baseline.SHA
		status.RemoteBeforeSHA = &value
	}
	if publication.PreparedReceipt != nil {
		status.TreeSHA = publication.PreparedReceipt.TreeSHA
		status.ExpectedCommitSHA = publication.PreparedReceipt.CommitSHA
	}
	if publication.VerificationReceipt != nil && !publication.VerificationReceipt.ObservedRemote.Absent {
		status.VerifiedRemoteSHA = publication.VerificationReceipt.ObservedRemote.SHA
	}
	if publication.PullRequestReceipt != nil && publication.PRIntent != nil {
		status.PRReceipt = &corev1alpha1.TaskPullRequestReceipt{
			ID: publication.PullRequestReceipt.ForgeID, URL: publication.PullRequestReceipt.URL,
			State:      publication.PullRequestReceipt.State,
			BaseBranch: strings.TrimPrefix(publication.PRIntent.BaseRef, "refs/heads/"),
			HeadBranch: strings.TrimPrefix(publication.PRIntent.HeadRef, "refs/heads/"),
			HeadSHA:    publication.PullRequestReceipt.HeadSHA,
		}
		if number, ok := pullRequestNumberFromForgeID(publication.PullRequestReceipt.ForgeID); ok {
			status.PRReceipt.Number = number
		}
	}
	switch publication.State {
	case store.PublicationVerifiedExact:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateVerifiedExact, corev1alpha1.TaskDeliveryOutcomeVerifiedExact
	case store.PublicationDeliveredSuperseded:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateDeliveredSuperseded, corev1alpha1.TaskDeliveryOutcomeDeliveredSuperseded
		status.SupersedingRemoteSHA = status.VerifiedRemoteSHA
	case store.PublicationCancelledBeforePublish:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateCancelledBeforePublish, corev1alpha1.TaskDeliveryOutcomeCancelledBeforePublish
	case store.PublicationDeliveryConflict:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateDeliveryConflict, corev1alpha1.TaskDeliveryOutcomeDeliveryConflict
	case store.PublicationPreparationFailed:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateDeliveryConflict, corev1alpha1.TaskDeliveryOutcomeDeliveryConflict
		status.Reason = acpPublicationPrepareFailedReason
	case store.PublicationCredentialBlocked:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStateCredentialBlocked, corev1alpha1.TaskDeliveryOutcomeCredentialBlocked
	case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
		store.PublicationVerifying, store.PublicationOutcomeUnknown:
		fallthrough
	default:
		status.State, status.Outcome = corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, corev1alpha1.TaskDeliveryOutcomePublicationOutcomeUnknown
	}
	status.Message = publication.TerminalReason
	if publication.State == store.PublicationCancelledBeforePublish && publication.TerminalReason == operatorTaintedPublicationMessage {
		status.Reason = corev1alpha1.TaskDeliveryReasonOperatorTainted
	}
	return status
}

func storeVerificationReceipt(receipt publisher.VerificationReceipt) *store.PublicationVerificationReceipt {
	return &store.PublicationVerificationReceipt{
		OperationID: receipt.OperationID, RequestDigest: receipt.RequestDigest,
		Outcome: store.PublicationState(receipt.Outcome), ExpectedCommitSHA: receipt.ExpectedCommitOID,
		ObservedRemote:        store.RemoteRefState{Absent: receipt.ObservedRemote.Absent, SHA: receipt.ObservedRemote.OID},
		DescendantProofDigest: receipt.DescendantProofDigest, VerifiedAt: time.Now().UTC(),
	}
}

func promptDeliveryForPublication(state store.PublicationState) store.PromptDeliveryState {
	switch state {
	case store.PublicationVerifiedExact:
		return store.PromptDeliveryVerifiedExact
	case store.PublicationDeliveredSuperseded:
		return store.PromptDeliveryDeliveredSuperseded
	case store.PublicationCancelledBeforePublish:
		return store.PromptDeliveryCancelledBeforePublish
	case store.PublicationDeliveryConflict, store.PublicationPreparationFailed:
		return store.PromptDeliveryConflict
	case store.PublicationCredentialBlocked:
		return store.PromptDeliveryCredentialBlocked
	case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
		store.PublicationVerifying, store.PublicationOutcomeUnknown:
	}
	return store.PromptDeliveryPublicationOutcomeUnknown
}

func publisherBranchClaim(claim store.BranchClaim) publisher.BranchClaim {
	return publisher.BranchClaim{
		RepositoryID: claim.RepositoryID, Ref: claim.Ref, OwnerKind: string(claim.OwnerKind), OwnerUID: claim.OwnerUID,
		Generation: claim.Generation, LastVerified: publisherRemoteRef(claim.LastVerified),
	}
}

func publisherRemoteRef(remote store.RemoteRefState) publisher.RemoteRef {
	return publisher.RemoteRef{Absent: remote.Absent, OID: remote.SHA}
}

func workspacePublicationRepository(workspace *corev1alpha1.WorkspaceConfig) (publisher.Repository, error) {
	rawURL := strings.TrimSpace(workspace.PublicationGitRepo)
	if rawURL == "" {
		rawURL = strings.TrimSpace(workspace.GitRepo)
	}
	parsed, derivedID, err := canonicalWorkspaceRepositoryURL(rawURL)
	if err != nil {
		return publisher.Repository{}, fmt.Errorf("publication repository: %w", err)
	}
	provider := workspaceRepositoryProviderGitHub
	identity := workspace.PublicationRepository
	if identity == nil && rawURL == strings.TrimSpace(workspace.GitRepo) {
		identity = workspace.SourceRepository
	}
	if identity != nil {
		provider = strings.ToLower(strings.TrimSpace(identity.Provider))
		id := strings.TrimSpace(identity.ID)
		if provider != workspaceRepositoryProviderGitHub || !sameWorkspaceRepositoryIdentity(id, derivedID) {
			return publisher.Repository{}, fmt.Errorf("publicationRepository must match the canonical credential-free URL identity %q", derivedID)
		}
	}
	return publisher.Repository{Provider: provider, ID: derivedID, URL: parsed.String()}, nil
}

func workspaceSourceRef(workspace *corev1alpha1.WorkspaceConfig) (string, error) {
	if raw := strings.TrimSpace(workspace.Ref); raw != "" {
		canonical, err := publisherservice.CanonicalWorkspaceSourceRef(raw)
		if err != nil {
			return "", fmt.Errorf("workspace source ref is invalid: %w", err)
		}
		return canonical, nil
	}
	branch := strings.TrimSpace(workspace.Branch)
	if branch == "" {
		branch = "main"
	}
	if strings.HasPrefix(branch, "refs/heads/") {
		return branch, nil
	}
	if strings.HasPrefix(branch, "refs/") || strings.Contains(branch, "..") || strings.ContainsAny(branch, " ~^:?*[\\") {
		return "", fmt.Errorf("workspace source branch is invalid")
	}
	return "refs/heads/" + branch, nil
}

func publicationBranch(task *corev1alpha1.Task, session *acpTaskSession, workspace *corev1alpha1.WorkspaceConfig) string {
	if branch := strings.TrimSpace(workspace.PushBranch); branch != "" {
		return strings.TrimPrefix(branch, "refs/heads/")
	}
	if session != nil {
		return "orka/session-" + session.Binding.SessionUID
	}
	return "orka/task-" + string(task.UID)
}

func preparedReceiptFromPublisher(value publisherservice.PreparedPublication) (*store.PreparedPublicationReceipt, error) {
	if err := value.BundleArtifact.Validate(); err != nil || value.BundleArtifact.MediaType != store.PreparedBundleMediaType ||
		value.BundleArtifact.Digest != value.BundleDigest || value.BundleArtifact.SizeBytes != value.BundleSize {
		return nil, fmt.Errorf("publisher prepared bundle artifact is invalid")
	}
	return &store.PreparedPublicationReceipt{
		OperationID: value.OperationID, RequestDigest: value.RequestDigest,
		TreeSHA: value.TreeOID, CommitSHA: value.CommitOID, ManifestDigest: value.ManifestDigest, RelativeRoot: value.RelativeRoot,
		BundleArtifactID: string(value.BundleArtifact.ArtifactID), BundleDigest: value.BundleDigest,
		BundleSizeBytes: value.BundleSize, BundleMediaType: value.BundleArtifact.MediaType, BundleRef: value.BundleRef,
		PreparedAt: value.CommitTimestamp,
	}, nil
}

func publisherPreparedFromPublication(publication *store.Publication, source, target publisher.Repository, workspace *corev1alpha1.WorkspaceConfig) publisherservice.PreparedPublication {
	if publication == nil || publication.PreparedReceipt == nil {
		return publisherservice.PreparedPublication{}
	}
	prepared := publication.PreparedReceipt
	return publisherservice.PreparedPublication{
		Merge:         workspaceBaseMerge(workspace),
		PublicationID: publication.ID, PublicationGeneration: publication.Generation,
		OperationID: prepared.OperationID, RequestDigest: prepared.RequestDigest,
		Source: source, SourceRef: publication.SourceRef, Target: target, TargetRef: publication.TargetRef,
		BranchClaimGeneration: publication.BranchClaimGeneration, BaselineOID: publication.SourceBaselineSHA,
		RemoteBefore: publisherRemoteRef(publication.Baseline), DeltaArtifactDigest: publication.ArtifactDigest,
		RelativeRoot: prepared.RelativeRoot, ManifestDigest: prepared.ManifestDigest, TreeOID: prepared.TreeSHA, CommitOID: prepared.CommitSHA,
		BundleDigest: prepared.BundleDigest, BundleSize: prepared.BundleSizeBytes, BundleRef: prepared.BundleRef,
		BundleArtifact: harnessv2.ArtifactReference{
			ArtifactID: harnessv2.ArtifactID(prepared.BundleArtifactID), Digest: prepared.BundleDigest,
			SizeBytes: prepared.BundleSizeBytes, MediaType: prepared.BundleMediaType,
		},
		CommitMessage: publication.CommitMessage, CommitTimestamp: publication.CommitTimestamp,
	}
}

func publicationID(task *corev1alpha1.Task) string {
	return publicationIDForTaskUID(task, task.UID)
}

func publicationIDForTaskUID(task *corev1alpha1.Task, taskUID types.UID) string {
	digest := mustACPDomainDigest("publication-id", map[string]any{taskUIDField: string(taskUID), attemptField: task.Status.Execution.Attempt, "promptID": task.Status.Execution.PromptID})
	return "pub-" + strings.TrimPrefix(digest, "sha256:")[:48]
}

func publicationIDForTask(task *corev1alpha1.Task) string { return publicationID(task) }

func ACPPublicationIDForTask(task *corev1alpha1.Task) string { return publicationID(task) }

func publicationOperationID(kind string, task *corev1alpha1.Task) string {
	return ACPPublicationOperationID(kind, task)
}

func ACPPublicationOperationID(kind string, task *corev1alpha1.Task) string {
	seed := kind
	if task != nil && task.Status.Execution != nil {
		seed += "-" + string(task.UID) + "-" + strconv.Itoa(int(task.Status.Execution.Attempt))
	}
	digest := mustACPDomainDigest("publication-operation", seed)
	return kind + "-" + strings.TrimPrefix(digest, "sha256:")[:32]
}

func mustACPDomainDigest(domain string, value any) string {
	digest, err := acpDomainDigest(domain, value)
	if err != nil {
		panic(err)
	}
	return digest
}

func clientObjectKey(task *corev1alpha1.Task) client.ObjectKey {
	return client.ObjectKey{Namespace: task.Namespace, Name: task.Name}
}

func taskDeliveryStatusForKubernetes(task *corev1alpha1.Task, status corev1alpha1.TaskDeliveryStatus) corev1alpha1.TaskDeliveryStatus {
	if task != nil && (task.Spec.Workspace == nil || strings.TrimSpace(task.Spec.Workspace.GitRepo) == "") &&
		status.StartingSHA == acpNoWorkspaceRevision {
		status.StartingSHA = ""
	}
	return status
}

func (d *ACPDispatcher) patchDeliveryStatus(ctx context.Context, task *corev1alpha1.Task, status corev1alpha1.TaskDeliveryStatus) error {
	key := clientObjectKey(task)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &corev1alpha1.Task{}
		if err := d.Client.Get(ctx, key, latest); err != nil {
			return err
		}
		base := latest.DeepCopy()
		copyStatus := taskDeliveryStatusForKubernetes(latest, status)
		latest.Status.Delivery = &copyStatus
		return d.Client.Status().Patch(ctx, latest, client.MergeFrom(base))
	})
}

func terminalProjectionExecution(
	task *corev1alpha1.Task,
	state corev1alpha1.TaskExecutionState,
	outcome corev1alpha1.TaskExecutionOutcome,
	reason corev1alpha1.TaskExecutionReason,
	message string,
) corev1alpha1.TaskExecutionStatus {
	execution := corev1alpha1.TaskExecutionStatus{}
	if task != nil && task.Status.Execution != nil {
		execution = *task.Status.Execution.DeepCopy()
	}
	execution.State = state
	execution.Outcome = outcome
	execution.Reason = reason
	execution.Message = message
	execution.LastTransitionTime = nil
	return execution
}

func (d *ACPDispatcher) completeSuccessWithDelivery(ctx context.Context, task *corev1alpha1.Task, status corev1alpha1.TaskDeliveryStatus, message string) error {
	return d.settleTaskAfterExecution(ctx, task, corev1alpha1.TaskPhaseSucceeded, status, message)
}

func (d *ACPDispatcher) failTaskForDelivery(ctx context.Context, task *corev1alpha1.Task, status corev1alpha1.TaskDeliveryStatus, message string) error {
	return d.settleTaskAfterExecution(ctx, task, corev1alpha1.TaskPhaseFailed, status, message)
}

func (d *ACPDispatcher) cancelTaskAfterExecution(ctx context.Context, task *corev1alpha1.Task, status corev1alpha1.TaskDeliveryStatus, message string) error {
	if requested := d.requestedCancellationMessage(ctx, task); requested != "" {
		message = requested
	}
	message = cancelledBeforePublishMessage(status, message)
	return d.settleTaskAfterExecution(ctx, task, corev1alpha1.TaskPhaseCancelled, status, message)
}

func (d *ACPDispatcher) settleTaskAfterExecution(ctx context.Context, task *corev1alpha1.Task, phase corev1alpha1.TaskPhase, status corev1alpha1.TaskDeliveryStatus, message string) error {
	execution := terminalProjectionExecution(task,
		corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskExecutionOutcomeSucceeded, "", "")
	if err := d.enqueueStandaloneTaskProjection(ctx, task, taskTerminalProjection{
		Namespace: task.Namespace, Task: task.Name, TaskUID: string(task.UID), Attempt: execution.Attempt,
		Phase: phase, Message: message, Execution: execution, Delivery: &status,
	}); err != nil {
		return err
	}
	status = taskDeliveryStatusForKubernetes(task, status)
	key := clientObjectKey(task)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &corev1alpha1.Task{}
		if err := d.Client.Get(ctx, key, latest); err != nil {
			return err
		}
		base := latest.DeepCopy()
		now := metav1.Now()
		latest.Status.Phase = phase
		latest.Status.Message = message
		if latest.Status.CompletionTime == nil {
			latest.Status.CompletionTime = &now
		}
		if latest.Status.Execution == nil {
			latest.Status.Execution = &corev1alpha1.TaskExecutionStatus{}
		}
		latest.Status.Execution.State = corev1alpha1.TaskExecutionStateSucceeded
		latest.Status.Execution.Outcome = corev1alpha1.TaskExecutionOutcomeSucceeded
		latest.Status.Execution.LastTransitionTime = &now
		status.LastTransitionTime = &now
		latest.Status.Delivery = &status
		return admitTaskStatus(ctx, d.Epochs, taskSuccessOf(base), latest, func(ctx context.Context) error {
			return d.Client.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		})
	})
}

func cancelledBeforePublishMessage(status corev1alpha1.TaskDeliveryStatus, message string) string {
	if operatorTaintedDelivery(status) {
		return operatorTaintedPublicationMessage
	}
	return message
}

func (d *ACPDispatcher) cancelPreparedPublication(ctx context.Context, task *corev1alpha1.Task, terminalReason string) (bool, error) {
	if task == nil || task.Status.Execution == nil {
		return false, nil
	}
	publication, err := d.Store.GetPublication(ctx, publicationIDForTask(task))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if publication.State == store.PublicationCancelledBeforePublish {
		return true, nil
	}
	if publication.State != store.PublicationPrepared {
		return false, nil
	}
	fence, err := d.Epochs.CurrentFence(ctx)
	if err != nil {
		return false, err
	}
	_, err = d.transitionPublication(ctx, publication, fence, store.PublicationCancelledBeforePublish,
		publicationOperationID("cancel-before-publish", task), mustACPDomainDigest("publication-cancel", publication.ID), nil, nil, nil, terminalReason)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			latest, getErr := d.Store.GetPublication(ctx, publication.ID)
			if getErr != nil {
				return false, getErr
			}
			return latest.State == store.PublicationCancelledBeforePublish, nil
		}
		return false, err
	}
	return true, nil
}

const maxSequentialPublisherSettlementStages = 3

func publicationSettlementWindow() time.Duration {
	perStage := externalEffectCallTimeout(store.ExternalEffectIdentity{Kind: publisherPublishOperation}) + externalEffectLeaseSettlementMargin
	return maxSequentialPublisherSettlementStages*perStage + externalEffectLeaseSettlementMargin
}

func withTaskPullRequestMetadata(intent publisher.PullRequestIntent, task *corev1alpha1.Task) publisher.PullRequestIntent {
	intent.TaskName, intent.TaskNamespace = task.Name, task.Namespace
	if workspace := task.Spec.Workspace; workspace != nil {
		intent.Title, intent.Body = workspace.PRTitle, workspace.PRBody
	}
	if intent.Title == "" {
		intent.Title = publisher.DefaultPullRequestTitle(task.Spec.Prompt, intent.PublicationGeneration)
	}
	return intent
}
