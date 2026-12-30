package controller

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestTeammateLogsWhyAReadBlockedIt(t *testing.T) {
	t.Parallel()
	const cause = "dial tcp 10.0.0.7:7443: connection refused"
	for name, tc := range map[string]struct {
		breakIt func(*teammateHarness)
		reason  string
		logged  bool
	}{
		"inbox": {
			breakIt: func(h *teammateHarness) {
				h.inbox.fail[teammateActionInspect] = fmt.Errorf("%w: %s", storagev1.ErrUnavailable, cause)
			},
			reason: teammateReasonStoreUnavailable, logged: true,
		},
		"eligibility": {
			breakIt: func(h *teammateHarness) { h.eligible = teammateEligibilityBlocked(errors.New(cause)) },
			reason:  teammateReasonEligibilityUnavailable, logged: true,
		},
		"inbox during eligibility": {
			breakIt: func(h *teammateHarness) { h.eligible = teammateInboxBlocked(errors.New(cause)) },
			reason:  teammateReasonStoreUnavailable, logged: true,
		},
		"owner not enrolled": {
			breakIt: func(h *teammateHarness) { h.eligible = teammateBlocked(teammateReasonOwnerNotEligible, "not enrolled") },
			reason:  teammateReasonOwnerNotEligible,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateHarness(t)
			tc.breakIt(h)
			logged := &approvalFailureLog{}
			_, err := h.reconciler.Reconcile(logged.context(t), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: teammateTestNamespace, Name: teammateTestName},
			})
			require.NoError(t, err)
			h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, tc.reason)
			lines := strings.Join(logged.lines, "\n")
			require.Equal(t, tc.logged, strings.Contains(lines, cause), lines)
			require.Equal(t, tc.logged, strings.Contains(lines, "Teammate is blocked"), lines)
			require.NotContains(t, teammateConditionMessages(h.teammate(t)), cause)
		})
	}
}

func teammateConditionMessages(teammate *corev1alpha1.Teammate) string {
	messages := make([]string, 0, len(teammate.Status.Conditions))
	for _, condition := range teammate.Status.Conditions {
		messages = append(messages, condition.Message)
	}
	return strings.Join(messages, "\n")
}
