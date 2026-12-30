package controller

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	TeammateFinalizer       = "core.orka.ai/teammate-inbox"
	TeammateTaskLabel       = "orka.ai/teammate"
	TeammateEntryAnnotation = "orka.ai/teammate-entry"
	TeammateOnlyAnnotation  = "orka.ai/teammate-only"
	TeammateTurnPrompt      = "This Task runs only as a verified Teammate turn. If this is the only instruction you received, stop without taking any action."

	teammateKind = "Teammate"

	teammateConditionReady         = "Ready"
	teammateConditionSuspended     = "Suspended"
	teammateConditionLimitsApplied = "LimitsApplied"
	teammateConditionWake          = "Wake"
	teammateConditionRecordsPurged = "RecordsPurged"

	teammateReasonReady                  = "Ready"
	teammateReasonNotSuspended           = "NotSuspended"
	teammateReasonSuspended              = "Suspended"
	teammateReasonDisabled               = "Disabled"
	teammateReasonDraining               = "Draining"
	teammateReasonRetiring               = "Retiring"
	teammateReasonStoreUnavailable       = "StoreUnavailable"
	teammateReasonStorageHeld            = "StorageHeld"
	teammateReasonControllerNotReady     = "ControllerNotReady"
	teammateReasonClaimConflict          = "ClaimConflict"
	teammateReasonClaimLost              = "ClaimLost"
	teammateReasonRecordsPurged          = "RecordsPurged"
	teammateReasonReconcileError         = "ReconcileError"
	teammateReasonInUse                  = "InUse"
	teammateReasonReferenceNotFound      = "ReferenceNotFound"
	teammateReasonResourceReplaced       = "ResourceReplaced"
	teammateReasonServiceAccountToken    = "ServiceAccountTokenMounted"
	teammateReasonCharterMismatch        = "CharterMismatch"
	teammateReasonInvalidPurview         = "InvalidPurview"
	teammateReasonInvalidSchedule        = "InvalidSchedule"
	teammateReasonOwnerNotEligible       = "OwnerNotEligible"
	teammateReasonEligibilityUnavailable = "EligibilityUnavailable"
	teammateReasonRuntimeIncompatible    = "RuntimeIncompatible"
	teammateReasonRuntimeUnavailable     = "RuntimeUnavailable"
	teammateReasonTurnSettling           = "TurnSettling"
	teammateReasonTaskConflict           = "TaskConflict"
	teammateReasonLimitsApplied          = "LimitsApplied"
	teammateReasonLimitsPending          = "LimitsPending"
	teammateReasonWakeQueued             = "Queued"
	teammateReasonWakeMissed             = "Missed"
	teammateReasonWakeLimited            = "LimitReached"

	teammatePollInterval     = 5 * time.Second
	teammateConflictInterval = time.Second
	teammateBlockedInterval  = 15 * time.Second
)

type TeammateBlockedError struct {
	Reason     string
	Message    string
	RetryAfter time.Duration
	Cause      error
}

func (e *TeammateBlockedError) Error() string { return e.Message }

func teammateBlocked(reason, message string) error {
	return &TeammateBlockedError{Reason: reason, Message: message}
}

func teammateBlockedBy(cause error, reason, message string) error {
	return &TeammateBlockedError{Reason: reason, Message: message, Cause: cause}
}

type TeammateEpochs interface {
	CurrentFence(ctx context.Context) (store.ControllerEpochFence, error)
	AdmitWork(ctx context.Context, create func(context.Context) error) error
}

type TeammateHooks struct {
	Eligible       func(ctx context.Context, teammate *corev1alpha1.Teammate) error
	RuntimeReady   func(ctx context.Context, teammate *corev1alpha1.Teammate, agent *corev1alpha1.Agent) error
	TurnSettled    func(ctx context.Context, teammate *corev1alpha1.Teammate, turn storagev1.TeammateTurn, task *corev1alpha1.Task) (bool, error)
	RecordsRemoved func(ctx context.Context, teammate *corev1alpha1.Teammate) (bool, error)
}

type TeammateReconciler struct {
	client.Client
	APIReader      client.Reader
	Scheme         *runtime.Scheme
	Inbox          storagev1.TeammateInboxStore
	Epochs         TeammateEpochs
	Hooks          TeammateHooks
	Enabled        bool
	WatchNamespace string
	Now            func() time.Time
}

type teammatePass struct {
	*TeammateReconciler
	teammate *corev1alpha1.Teammate
	recorded corev1alpha1.TeammateStatus
	now      time.Time
	nextWake time.Time
	fence    store.ControllerEpochFence
	claim    storagev1.TeammateClaim
	observed bool
	stopping bool
}

// +kubebuilder:rbac:groups=core.orka.ai,resources=teammates,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=core.orka.ai,resources=teammates/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.orka.ai,resources=teammates/finalizers,verbs=update

func (r *TeammateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	teammate := &corev1alpha1.Teammate{}
	if err := r.reader().Get(ctx, req.NamespacedName, teammate); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := teammate.Status.DeepCopy()
	pass := &teammatePass{TeammateReconciler: r, teammate: teammate, recorded: *before, now: r.clock()}
	if !teammate.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(teammate, TeammateFinalizer) {
			return ctrl.Result{}, nil
		}
		err := pass.retire(ctx)
		if err == nil {
			return ctrl.Result{}, nil
		}
		return pass.publish(ctx, before, err)
	}
	err := pass.open(ctx)
	if err == nil {
		err = pass.reconcileLive(ctx)
	}
	return pass.publish(ctx, before, err)
}

func (r *TeammateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1alpha1.Teammate{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetDeletionTimestamp() == nil && e.ObjectNew.GetDeletionTimestamp() != nil
		}}))).
		Owns(&corev1alpha1.Task{}).
		Named("teammate").
		Complete(r)
}

func (r *TeammateReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *TeammateReconciler) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (p *teammatePass) reconcileLive(ctx context.Context) error {
	if p.claim.State == teammateClaimRetiring {
		return teammateBlocked(teammateReasonRetiring, "The Teammate claim is retiring")
	}
	p.stopping = p.teammate.Spec.Suspend || !p.Enabled
	if p.stopping {
		return p.suspend(ctx)
	}
	return p.serve(ctx)
}

func (p *teammatePass) serve(ctx context.Context) error {
	switch p.claim.State {
	case "", teammateClaimPending:
		if err := p.acquire(ctx); err != nil {
			return err
		}
	case teammateClaimSuspended:
		if err := p.resume(ctx); err != nil {
			return err
		}
	}
	if p.claim.State != teammateClaimHeld {
		return storagev1.ErrConflict
	}
	turn, active, err := p.activeTurn(ctx)
	if err != nil {
		return err
	}
	if active {
		finished, err := p.settleTurn(ctx, turn, false)
		if err != nil {
			return err
		}
		active = !finished
	}
	references, err := p.qualify(ctx)
	if err != nil {
		return err
	}
	if err := p.refreshLimits(ctx); err != nil {
		return err
	}
	if err := p.wake(ctx); err != nil {
		return err
	}
	if !active {
		turn, active, err = p.claimTurn(ctx)
		if err != nil || !active {
			return err
		}
	}
	if turn.State != teammateTurnClaimed || turn.TaskUID != "" {
		return nil
	}
	return p.dispatch(ctx, turn, references)
}

func (p *teammatePass) publish(ctx context.Context, before *corev1alpha1.TeammateStatus, cause error) (ctrl.Result, error) {
	if apierrors.IsConflict(cause) {
		return ctrl.Result{RequeueAfter: teammateConflictInterval}, nil
	}
	status := &p.teammate.Status
	status.ObservedGeneration = p.teammate.Generation
	status.TeammateUID = string(p.teammate.UID)
	if p.observed {
		status.AgentUID = p.claim.AgentUID
		status.ServiceAccountUID = p.claim.ServiceAccountUID
		status.ActiveEntryID = p.claim.ActiveEntryID
		status.ClaimGeneration = p.claim.Generation
		status.StopGeneration = p.claim.StopGeneration
		status.Epoch = p.claim.Epoch
		status.Queued = p.claim.Queued
		p.setSuspendedCondition()
	}
	reason, message, retryAfter, returned := classifyTeammateError(cause)
	if failure := teammateReadFailure(cause, reason); failure != nil {
		log.FromContext(ctx).Error(failure, "Teammate is blocked", "reason", reason, "message", message)
	}
	ready := metav1.ConditionFalse
	if cause == nil {
		ready = metav1.ConditionTrue
	}
	p.setCondition(teammateConditionReady, ready, reason, message)
	if !equality.Semantic.DeepEqual(before, status) {
		if err := p.Status().Update(ctx, p.teammate); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: teammateConflictInterval}, nil
			}
			return ctrl.Result{}, errors.Join(returned, client.IgnoreNotFound(err))
		}
	}
	if returned != nil {
		return ctrl.Result{}, returned
	}
	if !p.nextWake.IsZero() {
		if until := p.nextWake.Sub(p.now); until > 0 {
			retryAfter = min(retryAfter, until)
		}
	}
	return ctrl.Result{RequeueAfter: retryAfter}, nil
}

func (p *teammatePass) setCondition(conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&p.teammate.Status.Conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: sanitizeStatusMessage(message),
		ObservedGeneration: p.teammate.Generation, LastTransitionTime: metav1.NewTime(p.now),
	})
}

func (p *teammatePass) setSuspendedCondition() {
	drained := p.claim.ActiveEntryID == ""
	switch {
	case p.claim.State == teammateClaimRetiring:
		return
	case p.claim.State == teammateClaimSuspended && drained,
		p.stopping && drained && p.claim.State != teammateClaimHeld:
		p.setCondition(teammateConditionSuspended, metav1.ConditionTrue, teammateReasonSuspended,
			"No turn or claim is outstanding")
	case p.stopping || p.claim.State == teammateClaimSuspended:
		p.setCondition(teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining,
			"Outstanding work is being settled")
	default:
		p.setCondition(teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended,
			"The Teammate is not suspended")
	}
}

func teammateReadFailure(err error, reason string) error {
	if blocked, ok := errors.AsType[*TeammateBlockedError](err); ok {
		return blocked.Cause
	}
	if reason == teammateReasonStoreUnavailable {
		return err
	}
	return nil
}

func classifyTeammateError(err error) (reason, message string, retryAfter time.Duration, returned error) {
	if err == nil {
		return teammateReasonReady, "The Teammate accepts messages and turns", teammatePollInterval, nil
	}
	if blocked, ok := errors.AsType[*TeammateBlockedError](err); ok {
		retryAfter = blocked.RetryAfter
		if retryAfter <= 0 {
			retryAfter = teammateBlockedInterval
		}
		return blocked.Reason, blocked.Message, retryAfter, nil
	}
	switch {
	case errors.Is(err, store.ErrStorageRecoveryRequired), errors.Is(err, storagev1.ErrNotReady):
		return teammateReasonStorageHeld, "Storage is not admitting work", storageHoldRequeue, nil
	case errors.Is(err, storagev1.ErrFenced):
		return teammateReasonControllerNotReady, "The controller epoch changed", teammateConflictInterval, nil
	case errors.Is(err, storagev1.ErrConflict), errors.Is(err, storagev1.ErrPreconditionFailed):
		return teammateReasonClaimConflict, "The private inbox changed and is being read again", teammateConflictInterval, nil
	case errors.Is(err, storagev1.ErrUnavailable), errors.Is(err, storagev1.ErrOutcomeUnknown), errors.Is(err, storagev1.ErrIncompatible):
		return teammateReasonStoreUnavailable, "The private inbox is unavailable", teammateBlockedInterval, nil
	}
	return teammateReasonReconcileError, "Reconciliation failed and will be retried", 0, err
}
