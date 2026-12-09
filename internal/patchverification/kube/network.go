package kube

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type validationNetworkIsolationError struct {
	reason string
}

func (e validationNetworkIsolationError) Error() string { return e.reason }

func networkIsolationFailureReason(err error, fallback string) string {
	var isolationErr validationNetworkIsolationError
	if errors.As(err, &isolationErr) && isolationErr.reason != "" {
		return isolationErr.reason
	}
	return fallback
}

func validationNetworkPolicy(task *corev1alpha1.Task, jobName string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: task.Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{validationJobLabel: jobName}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		}}
}

func candidateValidationPodLabelSets(job *batchv1.Job, pod *corev1.Pod) []labels.Set {
	base := maps.Clone(job.Spec.Template.Labels)
	if base == nil {
		base = map[string]string{}
	}
	uid := string(job.UID)
	if uid == "" {
		uid = "pending"
	}
	projected := maps.Clone(base)
	projected["job-name"] = job.Name
	projected["batch.kubernetes.io/job-name"] = job.Name
	projected["controller-uid"] = uid
	projected["batch.kubernetes.io/controller-uid"] = uid
	sets := []labels.Set{labels.Set(base), labels.Set(projected)}
	if pod != nil && len(pod.Labels) > 0 {
		sets = append(sets, labels.Set(pod.Labels))
	}
	return sets
}

func (s *Service) verifyNoOverlappingNetworkPolicies(ctx context.Context, namespace, jobName string, candidateSets []labels.Set) error {
	policies := &networkingv1.NetworkPolicyList{}
	if err := s.reader.List(ctx, policies, client.InNamespace(namespace)); err != nil {
		return err
	}
	for _, policy := range policies.Items {
		if policy.Name == jobName {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return validationNetworkIsolationError{reason: "invalid NetworkPolicy selector in validation namespace"}
		}
		if len(policy.Spec.Ingress) == 0 && len(policy.Spec.Egress) == 0 {
			continue
		}
		for _, candidate := range candidateSets {
			if selector.Matches(candidate) {
				return validationNetworkIsolationError{reason: "overlapping NetworkPolicy grants ingress or egress to validation Pod"}
			}
		}
	}
	return nil
}

func (s *Service) verifyExistingNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, job *batchv1.Job, pod *corev1.Pod) error {
	expected := validationNetworkPolicy(task, job.Name)
	stored := &networkingv1.NetworkPolicy{}
	if err := s.reader.Get(ctx, client.ObjectKeyFromObject(expected), stored); err != nil {
		return err
	}
	if !metav1.IsControlledBy(stored, task) || !reflect.DeepEqual(stored.Spec, expected.Spec) {
		return validationNetworkIsolationError{reason: "validation NetworkPolicy identity or deny-all specification changed"}
	}
	return s.verifyNoOverlappingNetworkPolicies(ctx, task.Namespace, job.Name, candidateValidationPodLabelSets(job, pod))
}

func (s *Service) verifyDispatchedNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, job *batchv1.Job, pod *corev1.Pod, missingReason string) (string, error) {
	if err := s.verifyExistingNetworkPolicy(ctx, task, job, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return missingReason, nil
		}
		if !IsTransientError(err) {
			return networkIsolationFailureReason(err, "validation NetworkPolicy identity or deny-all specification changed"), nil
		}
		return "", err
	}
	return "", nil
}

func (s *Service) ensureNetworkPolicy(ctx context.Context, task *corev1alpha1.Task, job *batchv1.Job, pod *corev1.Pod) error {
	if err := s.verifyNoOverlappingNetworkPolicies(ctx, task.Namespace, job.Name, candidateValidationPodLabelSets(job, pod)); err != nil {
		return err
	}
	policy := validationNetworkPolicy(task, job.Name)
	if err := s.OwnObject(task, policy); err != nil {
		return err
	}
	if err := s.client.Create(ctx, policy); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return s.verifyExistingNetworkPolicy(ctx, task, job, pod)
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
