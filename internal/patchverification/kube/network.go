package kube

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func validationNetworkPolicy(task *corev1alpha1.Task, jobName string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: task.Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{validationJobLabel: jobName}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		}}
}

func (s *Service) verifyExistingNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, jobName string) error {
	expected := validationNetworkPolicy(task, jobName)
	stored := &networkingv1.NetworkPolicy{}
	if err := s.reader.Get(ctx, client.ObjectKeyFromObject(expected), stored); err != nil {
		return err
	}
	if !metav1.IsControlledBy(stored, task) || !reflect.DeepEqual(stored.Spec, expected.Spec) {
		return fmt.Errorf("validation NetworkPolicy identity or deny-all specification changed")
	}
	return nil
}

func (s *Service) verifyDispatchedNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, jobName, missingReason string) (string, error) {
	if err := s.verifyExistingNetworkPolicy(ctx, task, jobName); err != nil {
		if apierrors.IsNotFound(err) {
			return missingReason, nil
		}
		if !IsTransientError(err) {
			return "validation NetworkPolicy identity or deny-all specification changed", nil
		}
		return "", err
	}
	return "", nil
}

func (s *Service) ensureNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, job *batchv1.Job) error {
	policy := validationNetworkPolicy(task, job.Name)
	if err := s.OwnObject(task, policy); err != nil {
		return err
	}
	if err := s.client.Create(ctx, policy); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return s.verifyExistingNetworkPolicy(ctx, task, job.Name)
}

func (s *Service) checkCanary(ctx context.Context) error {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(s.config.CanaryHost, strconv.Itoa(s.config.CanaryPort)))
	if err != nil {
		return fmt.Errorf("network enforcement canary is unavailable")
	}
	return connection.Close()
}

func (s *Service) OwnObject(task *corev1alpha1.Task, object client.Object) error {
	return controllerutil.SetControllerReference(task, object, s.scheme)
}
