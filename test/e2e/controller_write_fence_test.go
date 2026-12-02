//go:build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/test/utils"
)

const controllerWriteFenceTimeout = 3 * time.Minute

func waitControllerWriteFencesOpen() {
	GinkgoHelper()
	deadline := time.Now().Add(controllerWriteFenceTimeout)
	for {
		_, err := liveControllerEpoch()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			dumpControllerManagerDiagnostics()
			Fail(fmt.Sprintf("the restarted controller did not open its storage write fences within %s: %v",
				controllerWriteFenceTimeout, err))
		}
		time.Sleep(time.Second)
	}
}

func liveControllerEpoch() (corev1alpha1.ControllerEpoch, error) {
	output, err := utils.Run(exec.Command("kubectl", "get", "pods", "-l", "control-plane=controller-manager",
		"-n", namespace, "-o", "json"))
	if err != nil {
		return corev1alpha1.ControllerEpoch{}, fmt.Errorf("list controller pods: %w", err)
	}
	var pods corev1.PodList
	if err := json.Unmarshal([]byte(output), &pods); err != nil {
		return corev1alpha1.ControllerEpoch{}, fmt.Errorf("decode controller pods: %w", err)
	}
	output, err = utils.Run(exec.Command("kubectl", "get", "controllerepoch", "-n", namespace, "-o", "json"))
	if err != nil {
		return corev1alpha1.ControllerEpoch{}, fmt.Errorf("list controller epochs: %w", err)
	}
	var epochs corev1alpha1.ControllerEpochList
	if err := json.Unmarshal([]byte(output), &epochs); err != nil {
		return corev1alpha1.ControllerEpoch{}, fmt.Errorf("decode controller epochs: %w", err)
	}
	index := slices.IndexFunc(epochs.Items, func(epoch corev1alpha1.ControllerEpoch) bool {
		return epoch.Spec.Name == storagev1.DefaultControllerEpochName
	})
	if index < 0 {
		return corev1alpha1.ControllerEpoch{}, fmt.Errorf("no ControllerEpoch named %q", storagev1.DefaultControllerEpochName)
	}
	return epochs.Items[index], controllerWriteFencesOpen(epochs.Items[index], pods.Items)
}

func controllerWriteFencesOpen(epoch corev1alpha1.ControllerEpoch, pods []corev1.Pod) error {
	status := epoch.Status
	if hold := status.StorageRecovery; hold != nil {
		return fmt.Errorf("storage is held for recovery (%s): %s", hold.Reason, hold.Message)
	}
	if status.Epoch == 0 || status.HolderID == "" {
		return errors.New("no controller holds the epoch yet")
	}
	if !slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
		return pod.DeletionTimestamp == nil && strings.HasPrefix(status.HolderID, pod.Name+"-")
	}) {
		return fmt.Errorf("epoch %d is held by %q, not by a running controller pod", status.Epoch, status.HolderID)
	}
	for _, contract := range []string{storagev1.StateContract, storagev1.ArtifactsContract} {
		if !slices.ContainsFunc(status.StorageEpochs, func(ack corev1alpha1.StorageEpochAcknowledgement) bool {
			return ack.Contract == contract
		}) {
			return fmt.Errorf("epoch %d has no %s acknowledgement yet", status.Epoch, contract)
		}
	}
	for _, ack := range status.StorageEpochs {
		if ack.Epoch != status.Epoch {
			return fmt.Errorf("the %s dataset acknowledges epoch %d, not the held epoch %d",
				ack.Contract, ack.Epoch, status.Epoch)
		}
	}
	return nil
}
