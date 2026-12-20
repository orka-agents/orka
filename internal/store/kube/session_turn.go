package kube

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func (s *Store) CreateSessionTurn(ctx context.Context, request store.CreateSessionTurnRequest) (*store.SessionTurn, error) {
	if s.sessionTurns == nil {
		return nil, ErrSessionTurnStoreNotConfigured
	}
	normalized, fence, err := store.NormalizeSessionTurnForCreate(request.Turn, request.Fence)
	if err != nil {
		return nil, err
	}
	if request.ExpectedSessionVersion < 1 {
		return nil, store.ValidationErrorf("expected session version must be at least 1")
	}
	ctx, snapshot, err := s.requireMutationBatch(ctx, fence, &s.turnBatches, mutationRecord{runtimeSessionNamePrefix, normalized.Key.SessionUID})
	if err != nil {
		return nil, err
	}
	defer s.releaseControllerEpochMutation(snapshot)
	if existing, getErr := s.sessionTurns.GetSessionTurn(ctx, normalized.ID); getErr == nil {
		if store.SameSessionTurnCreation(*existing, normalized) {
			return existing, nil
		}
		return nil, store.ConflictErrorf("session turn %q was reused with different prompt input or request digest", normalized.ID)
	} else if !errors.Is(getErr, store.ErrNotFound) {
		return nil, getErr
	}

	sessionObject, err := s.lookupSessionControlByUID(ctx, normalized.Key.SessionUID, snapshot.batch)
	if err != nil {
		return nil, err
	}
	control := sessionControlFromObject(sessionObject)
	if control.Version != request.ExpectedSessionVersion || !sessionLeaseMatchesKey(control.Lease, normalized.Key) {
		return nil, store.ConflictErrorf("session turn %q does not match the active Kubernetes Session lease/version", normalized.ID)
	}
	if err := s.verifyMirroredSessionLease(ctx, sessionObject, *control.Lease); err != nil {
		return nil, err
	}
	if _, err := s.loadSessionTurnPromptAttempt(ctx, normalized); err != nil {
		return nil, err
	}
	return s.sessionTurns.CreateSessionTurnRecord(ctx, store.CreateSessionTurnRecordRequest{
		Turn:        normalized,
		Namespace:   control.Namespace,
		SessionName: control.SessionName,
		Fence:       fence,
	})
}

func (s *Store) requireTurnFinalization(ctx context.Context, request store.FinalizeSessionTurnRequest) (context.Context, epochSnapshot, error) {
	projection := strings.TrimSpace(request.Projection.ID)
	if request.PublicationID != "" || request.NativeSession != nil || projection == "" {
		_, snapshot, err := s.requireControllerEpoch(ctx, request.Fence)
		return ctx, snapshot, err
	}
	return s.requireMutationBatch(ctx, request.Fence, &s.turnBatches, mutationRecord{runtimeSessionNamePrefix, request.Key.SessionUID}, mutationRecord{"outbox", projection})
}

func (s *Store) FinalizeSessionTurn(ctx context.Context, request store.FinalizeSessionTurnRequest) (*store.SessionTurn, error) {
	if s.sessionTurns == nil {
		return nil, ErrSessionTurnStoreNotConfigured
	}
	if s.outbox == nil {
		return nil, ErrOutboxStoreNotConfigured
	}
	normalized, turnID, err := normalizeCrossStoreFinalizationRequest(request)
	if err != nil {
		return nil, err
	}
	ctx, snapshot, err := s.requireTurnFinalization(ctx, normalized)
	if err != nil {
		return nil, err
	}
	defer s.releaseControllerEpochMutation(snapshot)
	fence := snapshot.fence()
	normalized.Fence = fence

	turn, err := s.sessionTurns.GetSessionTurn(ctx, turnID)
	if err != nil {
		return nil, err
	}
	if turn == nil || turn.ID != turnID || turn.Key != normalized.Key {
		return nil, store.ConflictErrorf("session turn %q does not match the requested Session identity", turnID)
	}
	if turn.State == store.SessionTurnFinalized {
		if !sessionTurnRequestMatchesFinalized(*turn, normalized) {
			return nil, store.ConflictErrorf("session turn %q was finalized with different terminal data or digest", turn.ID)
		}
		return s.completePersistedSessionTurnFinalization(ctx, *turn, fence, snapshot, nil)
	}
	if turn.Version != normalized.ExpectedTurnVersion {
		return nil, store.ConflictErrorf("session turn %q is version %d, expected %d", turn.ID, turn.Version, normalized.ExpectedTurnVersion)
	}

	sessionObject, err := s.lookupSessionControlByUID(ctx, normalized.Key.SessionUID, snapshot.batch)
	if err != nil {
		return nil, err
	}
	control := sessionControlFromObject(sessionObject)
	if control.Version != normalized.ExpectedSessionVersion || !sessionLeaseMatchesKey(control.Lease, normalized.Key) {
		return nil, store.ConflictErrorf("session turn %q finalization is fenced by a different Kubernetes Session version or lease", turn.ID)
	}
	if err := s.verifyMirroredSessionLease(ctx, sessionObject, *control.Lease); err != nil {
		return nil, err
	}
	attempt, err := s.loadSessionTurnPromptAttempt(ctx, *turn)
	if err != nil {
		return nil, err
	}
	if err := validatePromptAttemptForCrossStoreFinalization(*attempt, normalized); err != nil {
		return nil, err
	}
	plan, err := s.buildCrossStoreFinalizationPlan(ctx, control, *attempt, normalized)
	if err != nil {
		return nil, err
	}

	turn, err = s.sessionTurns.CommitSessionTurnFinalization(ctx, store.CommitSessionTurnFinalizationRequest{
		Key:                  normalized.Key,
		Namespace:            control.Namespace,
		SessionName:          control.SessionName,
		Fence:                fence,
		ExpectedTurnVersion:  normalized.ExpectedTurnVersion,
		FinalizationDigest:   normalized.FinalizationDigest,
		TerminalKind:         normalized.TerminalKind,
		TerminalContent:      normalized.TerminalContent,
		SkipTranscriptAppend: normalized.SkipTranscriptAppend,
		SkipUserPromptAppend: normalized.SkipUserPromptAppend,
		PublicationID:        normalized.PublicationID,
		PublicationReceipt:   plan.receipt,
		Projection:           normalized.Projection,
		FinalizedAt:          normalized.FinalizedAt,
		NativeSession:        normalized.NativeSession,
		NativeSessionCarried: normalized.NativeSessionCarried,
	})
	if err != nil {
		return nil, err
	}
	if turn == nil || turn.ID != turnID || turn.Key != normalized.Key || turn.PublicationID != normalized.PublicationID || turn.ProjectionID != strings.TrimSpace(normalized.Projection.ID) {
		return nil, store.ConflictErrorf("session turn %q commit returned a different Session, publication or projection", turnID)
	}
	return s.completePersistedSessionTurnFinalization(ctx, *turn, fence, snapshot, &plan)
}

func (s *Store) ResumeSessionTurnFinalization(ctx context.Context, request store.ResumeSessionTurnFinalizationRequest) (*store.SessionTurn, error) {
	if s.sessionTurns == nil {
		return nil, ErrSessionTurnStoreNotConfigured
	}
	if s.outbox == nil {
		return nil, ErrOutboxStoreNotConfigured
	}
	if err := request.Key.Validate(); err != nil {
		return nil, err
	}
	turnID, err := request.Key.CanonicalID()
	if err != nil {
		return nil, err
	}
	request.PromptAttemptID = strings.TrimSpace(request.PromptAttemptID)
	if err := store.ValidateControlIdentifier("prompt attempt ID", request.PromptAttemptID); err != nil {
		return nil, err
	}
	if err := store.ValidateCanonicalDigest("session turn finalization digest", request.FinalizationDigest); err != nil {
		return nil, err
	}
	fence, snapshot, err := s.requireControllerEpoch(ctx, request.Fence)
	if err != nil {
		return nil, err
	}
	defer s.releaseControllerEpochMutation(snapshot)

	turn, err := s.sessionTurns.GetSessionTurn(ctx, turnID)
	if err != nil {
		return nil, err
	}
	if turn.State != store.SessionTurnFinalized || turn.Key != request.Key || turn.PromptAttemptID != request.PromptAttemptID || turn.FinalizationDigest != request.FinalizationDigest {
		return nil, store.ConflictErrorf("session turn %q does not match the persisted finalization recovery identity", turnID)
	}
	return s.completePersistedSessionTurnFinalization(ctx, *turn, fence, snapshot, nil)
}

func (s *Store) completePersistedSessionTurnFinalization(
	ctx context.Context,
	turn store.SessionTurn,
	fence store.ControllerEpochFence,
	snapshot epochSnapshot,
	precomputedPlan *crossStoreFinalizationPlan,
) (*store.SessionTurn, error) {
	if turn.State != store.SessionTurnFinalized || turn.FinalizedAt == nil {
		return nil, store.ConflictErrorf("session turn %q has no durable finalized receipt to resume", turn.ID)
	}
	projection, err := s.outbox.GetOutboxProjection(ctx, turn.ProjectionID)
	if err != nil {
		return nil, fmt.Errorf("load finalized SessionTurn projection: %w", err)
	}
	if projection == nil || projection.ID != turn.ProjectionID || projection.AggregateKind != sessionTurnAggregateKind || projection.AggregateID != turn.ID ||
		projection.ProjectionKind != turn.ProjectionKind || projection.PayloadDigest != turn.ProjectionDigest ||
		!projection.InitialAvailableAt.Equal(turn.ProjectionAvailableAt) {
		return nil, store.ConflictErrorf("outbox projection %q does not match persisted session turn %q", turn.ProjectionID, turn.ID)
	}
	sessionObject, attempt, err := s.loadCommittedTurnBindings(ctx, turn, snapshot.batch)
	if err != nil {
		return nil, err
	}
	control := sessionControlFromObject(sessionObject)
	expectedLeaseRequestDigest, err := store.SessionMutationLeaseRequestDigest(
		turn.Key.SessionUID, turn.Key.LeaseGeneration, turn.Key.TaskUID, turn.Key.Attempt, turn.Key.PromptID, attempt.RequestDigest,
	)
	if err != nil {
		return nil, fmt.Errorf("derive finalized Session Lease request digest: %w", err)
	}
	if control.LeaseGeneration > turn.Key.LeaseGeneration {
		if err := s.activatePersistedSessionTurnProjection(ctx, turn, projection, fence); err != nil {
			return nil, err
		}
		return &turn, nil
	}
	if !sessionControlAlreadyFinalized(control, turn.ID, turn.FinalizationDigest) {
		if !sessionLeaseMatchesKey(control.Lease, turn.Key) {
			return nil, store.ConflictErrorf("session turn %q recovery is fenced by a different Kubernetes Session lease", turn.ID)
		}
		if err := s.verifyMirroredSessionLease(ctx, sessionObject, *control.Lease); err != nil {
			return nil, err
		}
	}

	projection.AvailableAt = turn.ProjectionAvailableAt
	request := store.FinalizeSessionTurnRequest{
		Key:                    turn.Key,
		Fence:                  fence,
		ExpectedSessionVersion: control.Version,
		ExpectedTurnVersion:    turn.Version,
		FinalizationDigest:     turn.FinalizationDigest,
		TerminalKind:           turn.TerminalKind,
		TerminalContent:        turn.TerminalContent,
		PublicationID:          turn.PublicationID,
		Projection:             *projection,
		FinalizedAt:            turn.FinalizedAt.UTC(),
	}
	if err := validatePromptAttemptForCrossStoreFinalization(*attempt, request); err != nil {
		return nil, err
	}
	plan := crossStoreFinalizationPlan{}
	if precomputedPlan == nil {
		plan, err = s.buildCrossStoreFinalizationPlan(ctx, control, *attempt, request)
		if err != nil {
			return nil, err
		}
	} else {
		plan = *precomputedPlan
	}
	if !reflect.DeepEqual(turn.PublicationReceipt, plan.receipt) {
		return nil, store.ConflictErrorf("session turn %q has a different publication receipt snapshot", turn.ID)
	}

	if plan.publication != nil {
		if err := s.finalizeBranchClaimForSessionTurn(ctx, *plan.publication, plan.verifiedBaseline, plan.availability, plan.blockReason, request, fence, snapshot); err != nil {
			return nil, err
		}
	}
	updatedSession, err := s.finalizeSessionControlForTurn(ctx, sessionObject, control, turn, plan, request, fence, snapshot)
	if err != nil {
		return nil, err
	}
	if err := s.releaseFinalizedSessionLease(ctx, updatedSession, turn.Key, expectedLeaseRequestDigest); err != nil {
		return nil, err
	}
	if err := s.activatePersistedSessionTurnProjection(ctx, turn, projection, fence); err != nil {
		return nil, err
	}
	return &turn, nil
}

func (s *Store) loadCommittedTurnBindings(ctx context.Context, turn store.SessionTurn, batch *epochMutationBatch) (*corev1alpha1.RuntimeSessionControl, *store.PromptAttempt, error) {
	if batch == nil || batch.sessions.done == nil {
		object, err := s.findSessionControlByUID(ctx, turn.Key.SessionUID)
		if err != nil {
			return nil, nil, err
		}
		attempt, err := s.loadSessionTurnPromptAttempt(ctx, turn)
		return object, attempt, err
	}
	var attempt *store.PromptAttempt
	var promptErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		attempt, promptErr = s.loadSessionTurnPromptAttempt(ctx, turn)
	})
	object, err := s.readCommittedSession(ctx, turn.Key.SessionUID, &batch.afterCommit)
	wg.Wait()
	if err != nil {
		return nil, nil, err
	}
	return object, attempt, promptErr
}

func (s *Store) readCommittedSession(ctx context.Context, sessionUID string, inventory *sessionInventory) (*corev1alpha1.RuntimeSessionControl, error) {
	read, err := inventory.next(ctx)
	if err != nil {
		return nil, err
	}
	return s.readSessionControlByUID(ctx, sessionUID, read)
}

func (s *Store) activatePersistedSessionTurnProjection(
	ctx context.Context,
	turn store.SessionTurn,
	projection *store.OutboxProjection,
	fence store.ControllerEpochFence,
) error {
	if projection == nil || turn.FinalizedAt == nil {
		return store.ConflictErrorf("session turn %q lacks its persisted projection activation identity", turn.ID)
	}
	projection.AvailableAt = turn.ProjectionAvailableAt
	_, err := s.sessionTurns.ActivateSessionTurnProjection(ctx, store.ActivateSessionTurnProjectionRequest{
		TurnID:                 turn.ID,
		ProjectionID:           turn.ProjectionID,
		Fence:                  fence,
		FinalizationDigest:     turn.FinalizationDigest,
		ExpectedAggregateKind:  sessionTurnAggregateKind,
		ExpectedProjectionKind: turn.ProjectionKind,
		ExpectedPayloadDigest:  turn.ProjectionDigest,
		AvailableAt:            turn.ProjectionAvailableAt,
		UpdatedAt:              *turn.FinalizedAt,
	})
	return err
}

const sessionTurnAggregateKind = "SessionTurn"

func (s *Store) loadSessionTurnPromptAttempt(ctx context.Context, turn store.SessionTurn) (*store.PromptAttempt, error) {
	attempt, err := s.GetPromptAttempt(ctx, turn.PromptAttemptID)
	if err != nil {
		return nil, fmt.Errorf("session turn prompt attempt: %w", err)
	}
	if err := validateSessionTurnPromptBinding(*attempt, turn.Key); err != nil {
		return nil, err
	}
	return attempt, nil
}

type crossStoreFinalizationPlan struct {
	publication      *store.Publication
	receipt          *store.PublicationReceipt
	verifiedBaseline *store.VerifiedBranchBaseline
	availability     store.SessionAvailability
	blockReason      string
}

//nolint:gocyclo // Finalization keeps publication receipt and blocking decisions in one atomic plan.
func (s *Store) buildCrossStoreFinalizationPlan(
	ctx context.Context,
	control store.SessionControl,
	attempt store.PromptAttempt,
	request store.FinalizeSessionTurnRequest,
) (crossStoreFinalizationPlan, error) {
	plan := crossStoreFinalizationPlan{availability: store.SessionAvailable, blockReason: request.BlockReason}
	if control.VerifiedBaseline != nil {
		copyValue := *control.VerifiedBaseline
		plan.verifiedBaseline = &copyValue
	}
	if request.PublicationID == "" {
		if request.VerifiedBaseline != nil {
			return crossStoreFinalizationPlan{}, store.ValidationErrorf("verified baseline advancement requires a publication receipt")
		}
		if plan.blockReason != "" {
			return crossStoreFinalizationPlan{}, store.ValidationErrorf("session reconciliation blocking requires a publication receipt")
		}
		return plan, nil
	}

	publication, err := s.GetPublication(ctx, request.PublicationID)
	if err != nil {
		return crossStoreFinalizationPlan{}, fmt.Errorf("finalize publication: %w", err)
	}
	if publication.TaskUID != request.Key.TaskUID || publication.Attempt != request.Key.Attempt || publication.PromptID != request.Key.PromptID ||
		(publication.SessionUID != "" && publication.SessionUID != request.Key.SessionUID) || !store.IsTerminalPublicationState(publication.State) {
		return crossStoreFinalizationPlan{}, store.ConflictErrorf("publication %q does not match the terminal session turn identity/state", publication.ID)
	}
	expectedDelivery, err := promptDeliveryStateForPublicationKube(publication.State)
	if err != nil {
		return crossStoreFinalizationPlan{}, err
	}
	if attempt.DeliveryState != expectedDelivery {
		return crossStoreFinalizationPlan{}, store.ConflictErrorf("prompt attempt delivery state %s does not match publication state %s", attempt.DeliveryState, publication.State)
	}
	receipt := publicationReceiptKube(*publication)
	plan.publication = publication
	plan.receipt = &receipt
	derivedBaseline, unresolved, err := finalizationPublicationBaselineKube(*publication)
	if err != nil {
		return crossStoreFinalizationPlan{}, err
	}
	if derivedBaseline != nil {
		if request.VerifiedBaseline != nil && !reflect.DeepEqual(*request.VerifiedBaseline, *derivedBaseline) {
			return crossStoreFinalizationPlan{}, store.ConflictErrorf("requested verified baseline does not match independent publication receipt")
		}
		plan.verifiedBaseline = derivedBaseline
	}
	if unresolved {
		expectedBlockReason := sessionPublicationBlockReason(*publication)
		if plan.blockReason == "" {
			plan.blockReason = expectedBlockReason
		} else if plan.blockReason != expectedBlockReason {
			return crossStoreFinalizationPlan{}, store.ConflictErrorf("session block reason does not match the durable publication outcome")
		}
	}
	if plan.blockReason != "" {
		plan.availability = store.SessionReconciliationBlocked
	}
	return plan, nil
}

func sessionPublicationBlockReason(publication store.Publication) string {
	reason := strings.TrimSpace(publication.TerminalReason)
	if reason == "" {
		reason = fmt.Sprintf("publication %s remains unresolved", publication.ID)
	}
	return reason
}

func (s *Store) finalizeBranchClaimForSessionTurn(ctx context.Context, publication store.Publication, baseline *store.VerifiedBranchBaseline, availability store.SessionAvailability, blockReason string, request store.FinalizeSessionTurnRequest, fence store.ControllerEpochFence, snapshot epochSnapshot) error {
	object, err := s.getBranchClaimObject(ctx, publication.BranchClaimID)
	if err != nil {
		return err
	}
	claim := branchClaimFromObject(object)
	newRemote := claim.LastVerified
	claimAvailability := store.BranchClaimAvailable
	relatedPublicationID := ""
	if baseline != nil {
		newRemote = store.RemoteRefState{SHA: baseline.SHA}
	}
	if availability == store.SessionReconciliationBlocked {
		claimAvailability = store.BranchClaimReconciliationBlocked
		relatedPublicationID = publication.ID
	}
	operationID := "finalize:" + publication.ID
	if claim.LastOperationID == operationID {
		if claim.LastOperationDigest == request.FinalizationDigest && claim.Generation == publication.BranchClaimGeneration && claim.LastVerified.Equal(newRemote) && claim.Availability == claimAvailability && claim.BlockedReason == blockReason && claim.RelatedPublicationID == relatedPublicationID {
			return nil
		}
		return store.ConflictErrorf("branch finalization operation %q was already applied with different target values", operationID)
	}
	if claim.Generation != publication.BranchClaimGeneration || claim.RepositoryID != publication.TargetRepositoryID || claim.Ref != publication.TargetRef || !claim.LastVerified.Equal(publication.Baseline) || claim.Availability != store.BranchClaimAvailable {
		return store.ConflictErrorf("branch claim %q no longer matches publication finalization baseline/generation", claim.ID)
	}
	updated := object.DeepCopy()
	remote := remoteRefToAPI(newRemote)
	updated.Status.LastVerified = &remote
	updated.Status.Availability = corev1alpha1.BranchClaimAvailability(claimAvailability)
	updated.Status.BlockedReason = blockReason
	updated.Status.RelatedPublicationID = relatedPublicationID
	setMutationStatus(&updated.Status.ControlRecordMutationStatus, fence, snapshot, claim.Version+1, operationID, request.FinalizationDigest, claim.CreatedAt, request.FinalizedAt)
	if err := s.client.Status().Update(ctx, updated); err != nil {
		return mapKubernetesError("finalize SessionTurn branch claim", err)
	}
	return nil
}

func (s *Store) finalizeSessionControlForTurn(ctx context.Context, original *corev1alpha1.RuntimeSessionControl, control store.SessionControl, turn store.SessionTurn, plan crossStoreFinalizationPlan, request store.FinalizeSessionTurnRequest, fence store.ControllerEpochFence, snapshot epochSnapshot) (*corev1alpha1.RuntimeSessionControl, error) {
	operationID := "finalize:" + turn.ID
	if control.LastOperationID == operationID {
		if sessionFinalizationTargetMatches(control, plan, request.FinalizationDigest, turn.PromptAttemptID, request.PublicationID) {
			return original, nil
		}
		return nil, store.ConflictErrorf("session finalization operation %q was already applied with different target values", operationID)
	}
	if control.Version != request.ExpectedSessionVersion || !sessionLeaseMatchesKey(control.Lease, request.Key) {
		return nil, store.ConflictErrorf("session turn %q finalization is fenced by a different Kubernetes Session version or lease", turn.ID)
	}
	updated := original.DeepCopy()
	updated.Status.Availability = corev1alpha1.RuntimeSessionControlAvailability(plan.availability)
	updated.Status.MutationLease = nil
	updated.Status.BlockedReason = plan.blockReason
	updated.Status.RelatedPromptAttemptID = ""
	updated.Status.RelatedPublicationID = ""
	if plan.availability == store.SessionReconciliationBlocked {
		updated.Status.RelatedPromptAttemptID = turn.PromptAttemptID
		updated.Status.RelatedPublicationID = request.PublicationID
	}
	updated.Status.VerifiedBaseline = verifiedBaselineToAPI(plan.verifiedBaseline)
	setMutationStatus(&updated.Status.ControlRecordMutationStatus, fence, snapshot, control.Version+1, operationID, request.FinalizationDigest, control.CreatedAt, request.FinalizedAt)
	if err := s.client.Status().Update(ctx, updated); err != nil {
		return nil, mapKubernetesError("finalize SessionTurn SessionControl", err)
	}
	return updated, nil
}

func sessionFinalizationTargetMatches(control store.SessionControl, plan crossStoreFinalizationPlan, finalizationDigest, promptAttemptID, publicationID string) bool {
	if control.LastOperationDigest != finalizationDigest || control.Lease != nil || control.Availability != plan.availability || control.BlockedReason != plan.blockReason || !reflect.DeepEqual(control.VerifiedBaseline, plan.verifiedBaseline) {
		return false
	}
	if plan.availability == store.SessionAvailable {
		return control.RelatedPromptAttemptID == "" && control.RelatedPublicationID == ""
	}
	return control.RelatedPromptAttemptID == promptAttemptID && control.RelatedPublicationID == publicationID
}

func (s *Store) releaseFinalizedSessionLease(ctx context.Context, object *corev1alpha1.RuntimeSessionControl, key store.SessionTurnKey, requestDigest string) error {
	if err := store.ValidateCanonicalDigest("finalized Session Lease request digest", requestDigest); err != nil {
		return err
	}
	lease, state, err := s.getSessionLease(ctx, object.Namespace, object.Spec.SessionName, object.Spec.SessionUID)
	if err != nil {
		return err
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
		if state.Mode == leaseModeEmpty && state.Generation == key.LeaseGeneration {
			return nil
		}
		return store.ConflictErrorf("finalized Session Lease has unexpected empty-state generation")
	}
	if state.Mode != leaseModeMutation || state.Generation != key.LeaseGeneration || state.TaskUID != key.TaskUID || state.Attempt != key.Attempt || state.PromptID != key.PromptID || state.RequestDigest != requestDigest {
		return store.ConflictErrorf("session mutation Lease no longer matches finalized turn")
	}
	updated := lease.DeepCopy()
	clearSessionLease(updated, state.Generation)
	if err := s.client.Update(ctx, updated); err != nil {
		return mapKubernetesError("release finalized Session mutation Lease", err)
	}
	return nil
}

func (s *Store) findSessionControlByUID(ctx context.Context, sessionUID string) (*corev1alpha1.RuntimeSessionControl, error) {
	return s.lookupSessionControlByUID(ctx, sessionUID, nil)
}

func (s *Store) lookupSessionControlByUID(ctx context.Context, sessionUID string, batch *epochMutationBatch) (*corev1alpha1.RuntimeSessionControl, error) {
	var read *mutationRead[*corev1alpha1.RuntimeSessionControlList]
	if batch != nil {
		read = &batch.sessions
	}
	return s.readSessionControlByUID(ctx, sessionUID, read)
}

func (s *Store) readSessionControlByUID(ctx context.Context, sessionUID string, read *mutationRead[*corev1alpha1.RuntimeSessionControlList]) (*corev1alpha1.RuntimeSessionControl, error) {
	list, err := read.load(ctx, s, &corev1alpha1.RuntimeSessionControlList{})
	if err != nil {
		return nil, mapKubernetesError("list runtime session controls", err)
	}
	var match *corev1alpha1.RuntimeSessionControl
	for i := range list.Items {
		if list.Items[i].Spec.SessionUID != sessionUID {
			continue
		}
		if match != nil {
			return nil, store.ConflictErrorf("multiple RuntimeSessionControls exist for Session UID %q", sessionUID)
		}
		match = list.Items[i].DeepCopy()
	}
	if match == nil {
		return nil, store.ErrNotFound
	}
	return match, nil
}

func normalizeCrossStoreFinalizationRequest(request store.FinalizeSessionTurnRequest) (store.FinalizeSessionTurnRequest, string, error) {
	if err := request.Key.Validate(); err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	turnID, err := request.Key.CanonicalID()
	if err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	fence, err := store.NormalizeEpochFence(request.Fence)
	if err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	request.Fence = fence
	if request.ExpectedSessionVersion < 1 || request.ExpectedTurnVersion < 1 {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("expected session and turn versions must be at least 1")
	}
	if err := store.ValidateCanonicalDigest("session turn finalization digest", request.FinalizationDigest); err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	if request.TerminalKind != store.SessionTurnAssistantResult && request.TerminalKind != store.SessionTurnOutcomeMarker {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("unsupported session turn terminal kind %q", request.TerminalKind)
	}
	if request.TerminalKind == store.SessionTurnOutcomeMarker && strings.TrimSpace(request.TerminalContent) == "" {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("outcome-marker finalization requires explicit marker content")
	}
	if request.SkipTranscriptAppend && request.SkipUserPromptAppend {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("session turn cannot combine full transcript suppression with user-prompt-only suppression")
	}
	if request.NativeSessionCarried && (request.NativeSession == nil || request.TerminalKind != store.SessionTurnOutcomeMarker) {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("carried native checkpoint requires the existing record and an outcome-marker finalization")
	}
	if request.NativeSession != nil && (request.SkipTranscriptAppend || !request.NativeSessionCarried && request.TerminalKind != store.SessionTurnAssistantResult) {
		return store.FinalizeSessionTurnRequest{}, "", store.ValidationErrorf("native capture requires canonical assistant-result finalization; native state cannot skip transcript append")
	}
	if err := store.ValidateControlText("session turn terminal content", request.TerminalContent); err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	request.PublicationID = strings.TrimSpace(request.PublicationID)
	if request.PublicationID != "" {
		if err := store.ValidateControlIdentifier("publication ID", request.PublicationID); err != nil {
			return store.FinalizeSessionTurnRequest{}, "", err
		}
	}
	request.BlockReason = strings.TrimSpace(request.BlockReason)
	if err := store.ValidateControlReason("session block reason", request.BlockReason); err != nil {
		return store.FinalizeSessionTurnRequest{}, "", err
	}
	if request.VerifiedBaseline != nil {
		copyValue := *request.VerifiedBaseline
		request.VerifiedBaseline = &copyValue
		if err := validateVerifiedBaseline(copyValue); err != nil {
			return store.FinalizeSessionTurnRequest{}, "", err
		}
	}
	request.FinalizedAt = store.NormalizeControlTime(request.FinalizedAt)
	return request, turnID, nil
}

func validateSessionTurnPromptBinding(attempt store.PromptAttempt, key store.SessionTurnKey) error {
	if attempt.Key.TaskUID != key.TaskUID || attempt.Key.Attempt != key.Attempt || attempt.Key.PromptID != key.PromptID || attempt.SessionUID != key.SessionUID || attempt.SessionLeaseGeneration != key.LeaseGeneration {
		return store.ConflictErrorf("session turn prompt attempt does not match the fenced SessionTurn identity")
	}
	return nil
}

func validatePromptAttemptForCrossStoreFinalization(attempt store.PromptAttempt, request store.FinalizeSessionTurnRequest) error {
	if err := validateSessionTurnPromptBinding(attempt, request.Key); err != nil {
		return err
	}
	if !store.IsTerminalPromptExecutionState(attempt.ExecutionState) {
		return store.ConflictErrorf("prompt attempt %q execution is not terminal: %s", attempt.ID, attempt.ExecutionState)
	}
	if !store.IsTerminalPromptDeliveryState(attempt.DeliveryState) {
		return store.ConflictErrorf("prompt attempt %q delivery is not terminal: %s", attempt.ID, attempt.DeliveryState)
	}
	if request.TerminalKind == store.SessionTurnAssistantResult && attempt.ExecutionState != store.PromptExecutionSucceeded {
		return store.ValidationErrorf("assistant-result finalization requires succeeded prompt execution, got %s", attempt.ExecutionState)
	}
	if request.PublicationID == "" {
		switch attempt.DeliveryState {
		case store.PromptDeliveryNotRequested, store.PromptDeliveryReadValidated, store.PromptDeliveryNoChange,
			store.PromptDeliveryReadOnlyWorkspaceModified, store.PromptDeliveryCredentialBlocked, store.PromptDeliveryConflict:
			return nil
		case store.PromptDeliveryValidating, store.PromptDeliveryPreparing, store.PromptDeliveryPrepared,
			store.PromptDeliveryPublishing, store.PromptDeliveryVerifying, store.PromptDeliveryVerifiedExact,
			store.PromptDeliveryDeliveredSuperseded, store.PromptDeliveryCancelledBeforePublish,
			store.PromptDeliveryPublicationOutcomeUnknown:
		}
		return store.ConflictErrorf("prompt attempt delivery state %s requires a matching publication receipt", attempt.DeliveryState)
	}
	return nil
}

func promptDeliveryStateForPublicationKube(state store.PublicationState) (store.PromptDeliveryState, error) {
	switch state {
	case store.PublicationVerifiedExact:
		return store.PromptDeliveryVerifiedExact, nil
	case store.PublicationDeliveredSuperseded:
		return store.PromptDeliveryDeliveredSuperseded, nil
	case store.PublicationCancelledBeforePublish:
		return store.PromptDeliveryCancelledBeforePublish, nil
	case store.PublicationDeliveryConflict, store.PublicationPreparationFailed:
		return store.PromptDeliveryConflict, nil
	case store.PublicationCredentialBlocked:
		return store.PromptDeliveryCredentialBlocked, nil
	case store.PublicationOutcomeUnknown:
		return store.PromptDeliveryPublicationOutcomeUnknown, nil
	case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
		store.PublicationVerifying:
	}
	return "", store.ValidationErrorf("publication state %s cannot finalize a session turn", state)
}

func finalizationPublicationBaselineKube(publication store.Publication) (*store.VerifiedBranchBaseline, bool, error) {
	switch publication.State {
	case store.PublicationVerifiedExact:
		if publication.PreparedReceipt == nil || publication.VerificationReceipt == nil {
			return nil, false, store.ValidationErrorf("verified publication lacks exact receipts")
		}
		return &store.VerifiedBranchBaseline{RepositoryID: publication.TargetRepositoryID, Ref: publication.TargetRef, SHA: publication.PreparedReceipt.CommitSHA}, false, nil
	case store.PublicationDeliveredSuperseded:
		if publication.VerificationReceipt == nil || publication.VerificationReceipt.ObservedRemote.Absent || publication.VerificationReceipt.ObservedRemote.SHA == "" {
			return nil, false, store.ValidationErrorf("superseded publication lacks observed descendant receipt")
		}
		return &store.VerifiedBranchBaseline{RepositoryID: publication.TargetRepositoryID, Ref: publication.TargetRef, SHA: publication.VerificationReceipt.ObservedRemote.SHA}, false, nil
	case store.PublicationOutcomeUnknown, store.PublicationDeliveryConflict:
		return nil, true, nil
	case store.PublicationPreparing, store.PublicationPrepared, store.PublicationPublishing,
		store.PublicationVerifying, store.PublicationCancelledBeforePublish,
		store.PublicationCredentialBlocked, store.PublicationPreparationFailed:
	}
	return nil, false, nil
}

func publicationReceiptKube(publication store.Publication) store.PublicationReceipt {
	return store.PublicationReceipt{
		PublicationID: publication.ID,
		Generation:    publication.Generation,
		State:         publication.State,
		Prepared:      publication.PreparedReceipt,
		Publish:       publication.PublishReceipt,
		Verification:  publication.VerificationReceipt,
		PullRequest:   publication.PullRequestReceipt,
	}
}

func sessionTurnRequestMatchesFinalized(turn store.SessionTurn, request store.FinalizeSessionTurnRequest) bool {
	availableAt := request.Projection.AvailableAt
	if availableAt.IsZero() {
		availableAt = request.FinalizedAt
	}
	return turn.FinalizationDigest == request.FinalizationDigest && turn.TerminalKind == request.TerminalKind && turn.TerminalContent == request.TerminalContent && turn.PublicationID == request.PublicationID &&
		turn.NativeSessionDigest == store.NativeSessionCaptureDigest(request.NativeSession) &&
		turn.ProjectionID == request.Projection.ID && turn.ProjectionKind == request.Projection.ProjectionKind && turn.ProjectionDigest == request.Projection.PayloadDigest && turn.ProjectionAvailableAt.Equal(availableAt)
}

func sessionControlAlreadyFinalized(control store.SessionControl, turnID, digest string) bool {
	return control.LastOperationID == "finalize:"+turnID && control.LastOperationDigest == digest && control.Lease == nil
}

func sessionLeaseMatchesKey(lease *store.SessionMutationLease, key store.SessionTurnKey) bool {
	return lease != nil && lease.Generation == key.LeaseGeneration && lease.TaskUID == key.TaskUID && lease.Attempt == key.Attempt && lease.PromptID == key.PromptID
}
