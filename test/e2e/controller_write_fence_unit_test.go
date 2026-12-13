//go:build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestControllerWriteFencesOpen(t *testing.T) {
	running := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orka-controller-manager-new"}}
	terminating := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orka-controller-manager-old",
		DeletionTimestamp: &metav1.Time{}}}
	acks := func(epochs ...int64) []corev1alpha1.StorageEpochAcknowledgement {
		out := make([]corev1alpha1.StorageEpochAcknowledgement, 0, len(epochs))
		for i, epoch := range epochs {
			out = append(out, corev1alpha1.StorageEpochAcknowledgement{
				Contract: []string{storagev1.ArtifactsContract, storagev1.StateContract}[i], DatasetID: "dataset", Epoch: epoch})
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		status corev1alpha1.ControllerEpochStatus
		pods   []corev1.Pod
		refuse string
	}{
		{name: "restarted controller took over every dataset",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 7, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs: acks(7, 7)},
			pods: []corev1.Pod{running}},
		{name: "previous controller still holds the epoch",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 6, HolderID: "orka-controller-manager-old-inc",
				StorageEpochs: acks(6, 6)},
			pods: []corev1.Pod{running, terminating}, refuse: "not by a running controller pod"},
		{name: "epoch advanced before the storage takeover",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 7, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs: acks(7, 6)},
			pods: []corev1.Pod{running}, refuse: "acknowledges epoch 6"},
		{name: "no storage acknowledgement yet",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 1, HolderID: "orka-controller-manager-new-inc"},
			pods:   []corev1.Pod{running}, refuse: "no state.v1 acknowledgement"},
		{name: "only the artifacts dataset acknowledged a fresh installation",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 1, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs: acks(1)},
			pods: []corev1.Pod{running}, refuse: "no state.v1 acknowledgement"},
		{name: "only the state dataset acknowledged a fresh installation",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 1, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs: []corev1alpha1.StorageEpochAcknowledgement{
					{Contract: storagev1.StateContract, DatasetID: "dataset", Epoch: 1}}},
			pods: []corev1.Pod{running}, refuse: "no artifacts.v1 acknowledgement"},
		{name: "storage held for recovery",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 7, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs:   acks(7, 7),
				StorageRecovery: &corev1alpha1.StorageRecoveryHold{ID: "hold", Reason: "EpochRegressed"}},
			pods: []corev1.Pod{running}, refuse: "held for recovery"},
		{name: "no running controller pod",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 7, HolderID: "orka-controller-manager-new-inc",
				StorageEpochs: acks(7, 7)},
			refuse: "not by a running controller pod"},
		{name: "holder name only shares a prefix with the pod",
			status: corev1alpha1.ControllerEpochStatus{Epoch: 7, HolderID: "orka-controller-manager-newer-inc",
				StorageEpochs: acks(7, 7)},
			pods: []corev1.Pod{running}, refuse: "not by a running controller pod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := controllerWriteFencesOpen(corev1alpha1.ControllerEpoch{Status: tc.status}, tc.pods)
			switch {
			case tc.refuse == "" && err != nil:
				t.Fatalf("open fences refused: %v", err)
			case tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)):
				t.Fatalf("want refusal containing %q, got %v", tc.refuse, err)
			}
		})
	}
}
