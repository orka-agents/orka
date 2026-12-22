package api

import (
	"context"
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
)

const repositoryMonitorCommentRequesterStatusTimeout = 5 * time.Second

func (h *Handlers) reportRepositoryMonitorCommentRequesters(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, kind string, admitted bool, checkErr error) {
	if monitor.Spec.Triggers.GitHub.Comments.Requesters == nil &&
		meta.FindStatusCondition(monitor.Status.Conditions, controller.RepositoryMonitorCommentRequestersConditionType) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, repositoryMonitorCommentRequesterStatusTimeout)
	defer cancel()
	reader := h.uncachedReader()
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &corev1alpha1.RepositoryMonitor{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(monitor), current); err != nil {
			return err
		}
		if current.UID != monitor.UID || current.Generation != monitor.Generation || !current.DeletionTimestamp.IsZero() {
			return nil
		}
		before := current.DeepCopy()
		controller.ApplyRepositoryMonitorCommentRequestersCondition(current, kind, admitted, checkErr)
		if reflect.DeepEqual(before.Status, current.Status) {
			return nil
		}
		return h.client.Status().Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "failed to report comment requester availability", "namespace", monitor.Namespace, "repositoryMonitor", monitor.Name)
	}
}
