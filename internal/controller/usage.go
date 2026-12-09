package controller

import (
	"context"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/usage"
)

const maxUsageRetainedCacheEntries = 4096

type usageTaskRetentionKey struct {
	namespace        string
	taskName         string
	sessionName      string
	parentTaskUID    string
	phase            string
	phaseAttempt     int32
	runtime          string
	startedAt        int64
	phaseObservedAt  int64
	gatewayNamespace string
	gatewayNSUID     string
	gatewayName      string
	gatewayUID       string
	requesterIssuer  string
	requesterSubject string
	ahpTurn          bool
	deleting         bool
}

func usageTaskRetentionKeyFor(task *corev1alpha1.Task, snapshot store.UsageTask) usageTaskRetentionKey {
	key := usageTaskRetentionKey{
		namespace:       snapshot.Namespace,
		taskName:        snapshot.TaskName,
		sessionName:     snapshot.SessionName,
		parentTaskUID:   snapshot.ParentTaskUID,
		phase:           snapshot.Phase,
		phaseAttempt:    snapshot.PhaseAttempt,
		runtime:         snapshot.Runtime,
		startedAt:       snapshot.StartedAt.UTC().UnixNano(),
		phaseObservedAt: snapshot.PhaseObservedAt.UTC().UnixNano(),
		ahpTurn:         snapshot.AHPTurn,
		deleting:        !task.DeletionTimestamp.IsZero(),
	}
	if snapshot.GatewayOwner != nil {
		key.gatewayNamespace = snapshot.GatewayOwner.Namespace
		key.gatewayNSUID = snapshot.GatewayOwner.NamespaceUID
		key.gatewayName = snapshot.GatewayOwner.Name
		key.gatewayUID = snapshot.GatewayOwner.UID
	}
	if snapshot.Requester != nil {
		key.requesterIssuer = snapshot.Requester.Issuer
		key.requesterSubject = snapshot.Requester.Subject
	}
	return key
}

func usageTaskSnapshotHasStableTimestamp(task *corev1alpha1.Task) bool {
	if !task.DeletionTimestamp.IsZero() && !task.Status.Phase.IsTerminal() {
		return true
	}
	if task.Status.CompletionTime != nil {
		return true
	}
	switch task.Status.Phase {
	case "", corev1alpha1.TaskPhasePending:
		return true
	case corev1alpha1.TaskPhaseRunning:
		return task.Status.StartTime != nil
	case corev1alpha1.TaskPhaseFinalizing:
		return task.Status.ExecutionOutcome != nil && !task.Status.ExecutionOutcome.RecordedAt.IsZero()
	default:
		return false
	}
}

func (r *TaskReconciler) hasRetainedUsageTask(uid types.UID, key usageTaskRetentionKey) bool {
	r.usageRetainedMu.Lock()
	defer r.usageRetainedMu.Unlock()
	if r.usageRetained == nil {
		return false
	}
	existing, ok := r.usageRetained[uid]
	return ok && existing == key
}

func (r *TaskReconciler) recordRetainedUsageTask(uid types.UID, key usageTaskRetentionKey) {
	r.usageRetainedMu.Lock()
	defer r.usageRetainedMu.Unlock()
	if r.usageRetained == nil {
		r.usageRetained = make(map[types.UID]usageTaskRetentionKey)
	}
	if len(r.usageRetained) >= maxUsageRetainedCacheEntries {
		clear(r.usageRetained)
	}
	r.usageRetained[uid] = key
}

func usageTaskSnapshot(task *corev1alpha1.Task) store.UsageTask {
	phase := task.Status.Phase
	if phase == "" {
		phase = corev1alpha1.TaskPhasePending
	}
	result := store.UsageTask{Namespace: task.Namespace, TaskUID: string(task.UID), TaskName: task.Name,
		Phase: string(phase), PhaseAttempt: task.Status.Attempts, Runtime: string(task.Spec.Type), StartedAt: task.CreationTimestamp.Time}
	result.PhaseObservedAt = time.Now().UTC()
	if phase == corev1alpha1.TaskPhasePending {
		result.PhaseObservedAt = task.CreationTimestamp.Time
		if retry := meta.FindStatusCondition(task.Status.Conditions, ConditionTypeJobCreated); retry != nil &&
			retry.Status == metav1.ConditionFalse && retry.Reason == taskRetryPendingReason && !retry.LastTransitionTime.IsZero() {
			result.PhaseObservedAt = retry.LastTransitionTime.Time
		}
	}
	if phase == corev1alpha1.TaskPhaseRunning && task.Status.StartTime != nil {
		result.PhaseObservedAt = task.Status.StartTime.Time
	}
	if outcome := task.Status.ExecutionOutcome; phase == corev1alpha1.TaskPhaseFinalizing && outcome != nil && !outcome.RecordedAt.IsZero() {
		result.PhaseObservedAt = outcome.RecordedAt.Time
	}
	if task.Status.CompletionTime != nil {
		result.PhaseObservedAt = task.Status.CompletionTime.Time
	}
	if !task.DeletionTimestamp.IsZero() && !phase.IsTerminal() {
		result.Phase = string(corev1alpha1.TaskPhaseCancelled)
		result.PhaseObservedAt = task.DeletionTimestamp.Time
		if outcome := task.Status.ExecutionOutcome; outcome != nil {
			result.Phase = string(outcome.Phase)
			if !outcome.RecordedAt.IsZero() {
				result.PhaseObservedAt = outcome.RecordedAt.Time
			}
		}
	}
	if task.Spec.SessionRef != nil {
		result.SessionName = task.Spec.SessionRef.Name
	}
	if owner := metav1.GetControllerOf(task); owner != nil && owner.Kind == taskResourceKind && owner.APIVersion == corev1alpha1.GroupVersion.String() {
		result.ParentTaskUID = string(owner.UID)
	}
	if owner, ok := gateway.TaskOwner(task); ok {
		result.GatewayOwner = &store.UsageGatewayOwner{Namespace: owner.GatewayNamespace, NamespaceUID: owner.NamespaceUID,
			Name: owner.GatewayName, UID: owner.GatewayUID}
	}
	result.AHPTurn = task.Labels[labels.LabelAHPTurn] == labels.LabelAHPTurnValue
	ahpSession := strings.HasPrefix(strings.TrimSpace(result.SessionName), labels.AHPNamePrefix)
	if requester := task.Spec.RequestedBy; requester != nil && (result.AHPTurn || ahpSession) {
		result.Requester = &store.UsageRequester{Issuer: requester.Issuer, Subject: requester.Subject}
	}
	return result
}

func (r *TaskReconciler) retainUsageTask(ctx context.Context, task *corev1alpha1.Task) error {
	usageStore, ok := r.ExecutionEventStore.(store.UsageStore)
	if !ok || task.UID == "" || task.Spec.Schedule != "" {
		return nil
	}
	snapshot := usageTaskSnapshot(task)
	cacheable := usageTaskSnapshotHasStableTimestamp(task)
	var key usageTaskRetentionKey
	if cacheable {
		key = usageTaskRetentionKeyFor(task, snapshot)
		if r.hasRetainedUsageTask(task.UID, key) {
			return nil
		}
	}
	uid, err := usage.NamespaceUIDForObject(ctx, uncachedReader(r.APIReader, r.Client), task)
	if err != nil {
		return err
	}
	snapshot.NamespaceUID = uid
	if err := usageStore.RegisterUsageTask(ctx, snapshot); err != nil {
		return err
	}
	if cacheable {
		r.recordRetainedUsageTask(task.UID, key)
	}
	return nil
}

type taskTokenUsageReader interface {
	TaskTokenUsage(ctx context.Context, namespace, taskUID string) (int64, int64, error)
}

func (r *TaskReconciler) sessionTokenUsage(ctx context.Context, task *corev1alpha1.Task) (int64, int64, error) {
	if r.SessionManager == nil || task.Spec.SessionRef == nil || task.Spec.Type == corev1alpha1.TaskTypeAgent {
		return 0, 0, nil
	}
	reader, ok := r.ExecutionEventStore.(taskTokenUsageReader)
	if !ok || task.UID == "" {
		return 0, 0, nil
	}
	return reader.TaskTokenUsage(ctx, task.Namespace, string(task.UID))
}

func (r *RepositoryMonitorReconciler) prepareMonitorUsageWork(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, repository, kind string, number int64) (string, error) {
	usageStore, ok := r.Store.(store.UsageStore)
	if !ok || monitor.UID == "" {
		return "", nil
	}
	id := store.UsageWorkID(monitor.Namespace, string(monitor.UID), repository, kind, number)
	uid, err := usage.NamespaceUIDForObject(ctx, uncachedReader(r.APIReader, r.Client), monitor)
	if err != nil {
		return "", err
	}
	err = usageStore.RegisterUsageWork(ctx, store.UsageWorkRequest{ID: id, Namespace: monitor.Namespace, NamespaceUID: uid, MonitorName: monitor.Name,
		MonitorUID: string(monitor.UID), Repository: repository, Kind: kind, Number: number, StartedAt: time.Now().UTC()})
	return id, err
}

func (r *RepositoryMonitorReconciler) retainMonitorUsageTask(ctx context.Context, task *corev1alpha1.Task, workID, role string, prNumber int64) error {
	usageStore, ok := r.Store.(store.UsageStore)
	if !ok || workID == "" || task.UID == "" {
		return nil
	}
	snapshot := usageTaskSnapshot(task)
	snapshot.WorkID, snapshot.Role, snapshot.PRNumber = workID, role, prNumber
	return usageStore.RegisterUsageTask(ctx, snapshot)
}
