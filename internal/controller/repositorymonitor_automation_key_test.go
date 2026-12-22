package controller

import (
	"context"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryMonitorAutomaticRepairKeyWithoutRepairerAgent(t *testing.T) {
	t.Parallel()
	monitor, _ := repositoryMonitorInventoryTestObjects("key-no-repairer")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head"}
	for _, repairer := range []*corev1alpha1.AgentReference{nil, {Name: " "}} {
		monitor.Spec.Agents.Repairer = repairer
		key, err := r.repositoryMonitorAutomaticRepairKey(context.Background(), monitor, pr, repositoryMonitorCommandIntentFixCI, 0, 0)
		require.NoError(t, err)
		require.NotEmpty(t, key)
	}
}
