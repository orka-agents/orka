package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	pv "github.com/orka-agents/orka/internal/patchverification"
)

func (s *Service) reconcileSubmission(ctx context.Context, submission *pv.KubernetesSubmission) error {
	if submission.State == pv.SubmissionCancelling {
		if err := s.recoverCancelledPreparation(ctx, submission); err != nil {
			return err
		}
		if submission.Binding != nil {
			if _, err := s.store.CancelPatchVerificationRun(ctx, *submission.Binding); err != nil {
				return err
			}
		}
		done, err := s.cleanupSubmission(ctx, submission, "validation was cancelled")
		if err != nil || !done {
			return err
		}
		return s.store.CompleteKubernetesValidationSubmission(ctx, submission.Namespace, submission.RequestID, "validation was cancelled")
	}
	if err := s.validatePreparationOwner(ctx, submission); err != nil {
		if !errors.Is(err, pv.ErrBinding) {
			return err
		}
		return s.failSubmission(ctx, submission, "validation preparation or parent identity is unavailable")
	}
	if time.Since(submission.CreatedAt) > s.config.RunTimeout {
		return s.failSubmission(ctx, submission, "validation exceeded its whole-run deadline")
	}
	if submission.State == pv.SubmissionPreparing {
		return s.prepareSubmission(ctx, submission)
	}
	if submission.State != pv.SubmissionRunning || submission.Binding == nil {
		return fmt.Errorf("validation submission has no execution binding")
	}
	record, err := s.store.GetPatchVerificationRun(ctx, submission.RunID)
	if err != nil && !errors.Is(err, pv.ErrIntegrity) {
		return err
	}
	if record == nil {
		return fmt.Errorf("validation evidence record is unavailable")
	}
	if record.State != pv.RunRunning {
		done, err := s.cleanupSubmission(ctx, submission, "")
		if err != nil || !done {
			return err
		}
		return s.store.CompleteKubernetesValidationSubmission(ctx, submission.Namespace, submission.RequestID, "")
	}
	if len(pv.MissingRequirements(submission.Manifest.Environment)) != 0 {
		_, err := s.store.FinalizePatchVerificationRun(ctx, *submission.Binding)
		return err
	}
	return s.advanceChecks(ctx, submission, record)
}

func (s *Service) recoverCancelledPreparation(ctx context.Context, submission *pv.KubernetesSubmission) error {
	if submission.Binding != nil || submission.OriginalTaskUID == "" ||
		(submission.Manifest.Action == pv.VerifyPatch && submission.PatchedTaskUID == "") {
		return nil
	}
	binding, err := pv.NewRunBinding(submission.Manifest, submission.AttemptID, submission.OriginalTaskUID, submission.PatchedTaskUID)
	if err != nil {
		return err
	}
	if _, err := s.store.GetPatchVerificationRun(ctx, binding.RunID); err != nil {
		if errors.Is(err, pv.ErrRunNotFound) {
			return nil
		}
		return err
	}
	if _, err := s.store.CancelPatchVerificationRun(ctx, binding); err != nil {
		return err
	}
	if err := s.store.AttachCancelledKubernetesValidationRun(ctx, submission.Namespace, submission.RequestID, binding); err != nil {
		return err
	}
	submission.Binding, submission.RunID = &binding, binding.RunID
	return nil
}

func (s *Service) advanceChecks(ctx context.Context, submission *pv.KubernetesSubmission, record *pv.Record) error {
	for _, side := range pv.ActionSides(submission.Manifest.Action) {
		if side == pv.Patched {
			observations := make([]pv.Observation, 0, len(record.Evidence))
			for _, evidence := range record.Evidence {
				observations = append(observations, evidence.Observation)
			}
			if !pv.OriginalReady(submission.Manifest, *submission.Binding, observations) {
				_, err := s.store.FinalizePatchVerificationRun(ctx, *submission.Binding)
				return err
			}
		}
		name := submission.OriginalTaskName
		if side == pv.Patched {
			name = submission.PatchedTaskName
		}
		task := &corev1alpha1.Task{}
		if err := s.reader.Get(ctx, client.ObjectKey{Namespace: submission.Namespace, Name: name}, task); err != nil {
			if apierrors.IsNotFound(err) {
				return s.failSubmission(ctx, submission, "bound validation Task disappeared")
			}
			return err
		}
		if err := s.validateTask(submission, task); err != nil {
			return s.failSubmission(ctx, submission, "bound validation Task identity changed")
		}
		if !task.DeletionTimestamp.IsZero() || task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
			return s.store.RequestKubernetesValidationCancellation(ctx, submission.Namespace, submission.RequestID)
		}
		if pv.IsFullCheckoutManifest(submission.Manifest) {
			dispatch, err := s.store.GetKubernetesValidationDispatch(ctx, submission.RunID, side, pv.SideDispatchCheckID)
			if errors.Is(err, pv.ErrRunNotFound) {
				return s.createSideJob(ctx, submission, task, side)
			}
			if err != nil {
				return err
			}
			switch dispatch.State {
			case pv.DispatchPlanned:
				return s.resumePlannedSideJob(ctx, submission, task, dispatch)
			case pv.DispatchCreated, pv.DispatchObserved:
				_, err := s.observeSideJob(ctx, submission, task, dispatch)
				return err
			case pv.DispatchRecorded:
				continue
			case pv.DispatchFailed:
				return s.failSubmission(ctx, submission, dispatch.Failure)
			default:
				return s.failSubmission(ctx, submission, "validation dispatch has an unsupported state")
			}
		}
		for _, check := range submission.Manifest.Checks {
			dispatch, err := s.store.GetKubernetesValidationDispatch(ctx, submission.RunID, side, check.ID)
			if errors.Is(err, pv.ErrRunNotFound) {
				return s.createCheckJob(ctx, submission, task, side, check)
			}
			if err != nil {
				return err
			}
			switch dispatch.State {
			case pv.DispatchPlanned:
				return s.resumePlannedJob(ctx, submission, task, check, dispatch)
			case pv.DispatchCreated, pv.DispatchObserved:
				_, err := s.observeCheckJob(ctx, submission, task, check, dispatch)
				return err
			case pv.DispatchRecorded:
				continue
			case pv.DispatchFailed:
				return s.failSubmission(ctx, submission, dispatch.Failure)
			default:
				return s.failSubmission(ctx, submission, "validation dispatch has an unsupported state")
			}
		}
	}
	_, err := s.store.FinalizePatchVerificationRun(ctx, *submission.Binding)
	return err
}

func (s *Service) createCheckJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, side string, check pv.Check) error {
	if s.renderJob == nil {
		return fmt.Errorf("validation Job renderer is unavailable")
	}
	job, err := s.renderJob(ctx, task)
	if err != nil {
		return err
	}
	expected, err := s.buildCheckJob(submission, task, check)
	if err != nil {
		return err
	}
	if job == nil || job.Name != expected.Name || job.Namespace != expected.Namespace ||
		!metav1.IsControlledBy(job, task) || !jobExecutionMatches(expected, job) {
		return fmt.Errorf("validation Job renderer changed the bound workload")
	}
	spec, err := json.Marshal(job.Spec)
	if err != nil {
		return err
	}
	dispatch := pv.KubernetesDispatch{RunID: submission.RunID, Side: side, CheckID: check.ID,
		JobName: job.Name, SpecDigest: pv.Digest(spec), State: pv.DispatchPlanned}
	if err := s.store.CreateKubernetesValidationDispatch(ctx, dispatch); err != nil {
		return err
	}
	return s.resumePlannedJob(ctx, submission, task, check, &dispatch)
}

func (s *Service) resumePlannedJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, check pv.Check, dispatch *pv.KubernetesDispatch) error {
	job, err := s.buildCheckJob(submission, task, check)
	if err != nil {
		return err
	}
	spec, err := json.Marshal(job.Spec)
	if err != nil || pv.Digest(spec) != dispatch.SpecDigest {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "frozen Job specification changed")
	}
	existing := &batchv1.Job{}
	err = s.reader.Get(ctx, client.ObjectKeyFromObject(job), existing)
	if err == nil {
		if existing.UID == "" || !metav1.IsControlledBy(existing, task) || !jobExecutionMatches(job, existing) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "existing Job identity or execution specification changed")
		}
		if failureReason, netErr := s.verifyDispatchedNetworkPolicy(ctx, task, existing, nil, "validation NetworkPolicy disappeared after Job dispatch"); netErr != nil || failureReason != "" {
			if netErr != nil {
				return netErr
			}
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, failureReason)
		}
		return s.store.MarkKubernetesValidationDispatchCreated(ctx, dispatch.RunID, dispatch.Side, check.ID, string(existing.UID))
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	if submission.Manifest.Environment.Profile == pv.LocalServices {
		if err := s.checkCanary(ctx); err != nil {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "trusted network canary is not reachable from the controller")
		}
	}
	bundle, err := s.validationInputBundle(submission, dispatch.Side, check.ID)
	if err != nil {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "input bundle creation failed")
	}
	input := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-input", Namespace: job.Namespace},
		Immutable: new(true), BinaryData: map[string][]byte{"bundle.gz": bundle}}
	if err := s.OwnObject(task, input); err != nil {
		return err
	}
	if err := s.client.Create(ctx, input); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if preparedSubmission(submission) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID,
				"accepted validation Job admission cannot be replayed")
		}
		stored := &corev1.ConfigMap{}
		if err := s.reader.Get(ctx, client.ObjectKeyFromObject(input), stored); err != nil {
			return err
		}
		if !metav1.IsControlledBy(stored, task) || !ptr.Deref(stored.Immutable, false) ||
			!reflect.DeepEqual(stored.BinaryData, input.BinaryData) || len(stored.Data) != 0 {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "input ConfigMap identity changed")
		}
	}
	if err := s.ensureNetworkPolicy(ctx, task, job, nil); err != nil {
		if permanentAPIError(err) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID,
				networkIsolationFailureReason(err, "Kubernetes rejected network isolation policy"))
		}
		return err
	}
	if err := s.client.Create(ctx, job); err != nil {
		if permanentAPIError(err) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "Kubernetes rejected validation Job admission")
		}
		return err
	}

	if job.UID == "" {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "Kubernetes API returned Job without UID")
	}
	return s.store.MarkKubernetesValidationDispatchCreated(ctx, dispatch.RunID, dispatch.Side, check.ID, string(job.UID))
}

func (s *Service) observeCheckJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, check pv.Check, dispatch *pv.KubernetesDispatch) (ctrl.Result, error) {
	job := &batchv1.Job{}
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: dispatch.JobName}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "created Job disappeared")
		}
		return ctrl.Result{}, err
	}
	if string(job.UID) != dispatch.JobUID || !metav1.IsControlledBy(job, task) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "Job identity changed")
	}
	expected, err := s.buildCheckJob(submission, task, check)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !jobExecutionMatches(expected, job) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "Job execution specification changed")
	}
	pods := &corev1.PodList{}
	if err := s.reader.List(ctx, pods, client.InNamespace(task.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return ctrl.Result{}, err
	}
	var observedPod *corev1.Pod
	if len(pods.Items) == 1 {
		observedPod = &pods.Items[0]
	}
	if failureReason, netErr := s.verifyDispatchedNetworkPolicy(ctx, task, job, observedPod, "validation NetworkPolicy disappeared during execution"); netErr != nil || failureReason != "" {
		if netErr != nil {
			return ctrl.Result{}, netErr
		}
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, failureReason)
	}
	if len(pods.Items) == 0 {
		if job.Status.Failed > 0 || time.Since(job.CreationTimestamp.Time) > time.Duration(check.TimeoutSeconds+150)*time.Second {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "Job failed without a usable Pod")
		}
		return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
	}
	if len(pods.Items) != 1 {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "Job created multiple Pods")
	}
	pod := &pods.Items[0]
	if !metav1.IsControlledBy(pod, job) || !labelsMatch(expected.Spec.Template.Labels, pod.Labels) ||
		!podExecutionMatches(expected.Spec.Template.Spec, pod.Spec) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "Pod identity or security spec changed")
	}
	status, terminated := validationContainerStatus(pod)
	if !terminated {
		if pod.Status.Phase == corev1.PodFailed || time.Since(job.CreationTimestamp.Time) > time.Duration(check.TimeoutSeconds+150)*time.Second {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "Pod setup or execution deadline failed")
		}
		return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
	}
	if !runtimeIdentityMatches(submission, status, pod) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "runtime image identity mismatch")
	}
	if dispatch.State == pv.DispatchObserved && (dispatch.PodUID != string(pod.UID) || dispatch.ContainerID != status.ContainerID) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, check.ID, "observed Pod identity changed")
	}
	if dispatch.State == pv.DispatchCreated {
		if err := s.store.MarkKubernetesValidationDispatchObserved(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, dispatch.JobUID, string(pod.UID), status.ContainerID); err != nil {
			return ctrl.Result{}, err
		}
		dispatch.PodUID, dispatch.ContainerID, dispatch.State = string(pod.UID), status.ContainerID, pv.DispatchObserved
	}
	return s.recordPodEvidence(ctx, submission, task, check, dispatch, pod, status)
}

func (s *Service) recordPodEvidence(
	ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, check pv.Check,
	dispatch *pv.KubernetesDispatch, pod *corev1.Pod, status corev1.ContainerStatus,
) (ctrl.Result, error) {
	report, err := s.readPodReport(ctx, pod.Namespace, pod.Name)
	if err != nil {
		if ctx.Err() != nil || IsTransientError(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "terminal Pod report unavailable")
	}
	if report.Version != pv.PodProtocolVersion || report.TaskUID != string(task.UID) || report.PodUID != string(pod.UID) ||
		report.Evidence.Observation.RunID != submission.RunID || report.Evidence.Observation.CheckID != check.ID ||
		report.Evidence.Observation.Side != dispatch.Side || report.Evidence.Observation.ImageID != submission.Manifest.Environment.ImageID {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, "terminal Pod report identity mismatch")
	}
	report.Evidence.Observation.JobUID = dispatch.JobUID
	report.Evidence.Observation.PodUID = string(pod.UID)
	report.Evidence.Observation.ContainerID = status.ContainerID
	if err := s.store.RecordPatchVerificationEvidence(ctx, *submission.Binding, report.Evidence); err != nil {
		return ctrl.Result{}, err
	}
	if err := s.store.MarkKubernetesValidationDispatchRecorded(ctx, dispatch.RunID, dispatch.Side, dispatch.CheckID, dispatch.JobUID, string(pod.UID)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
}

func (s *Service) createSideJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, side string) error {
	if s.renderJob == nil {
		return fmt.Errorf("validation Job renderer is unavailable")
	}
	job, err := s.renderJob(ctx, task)
	if err != nil {
		return err
	}
	expected, err := s.buildSideJob(submission, task)
	if err != nil {
		return err
	}
	if job == nil || job.Name != expected.Name || job.Namespace != expected.Namespace ||
		!metav1.IsControlledBy(job, task) || !jobExecutionMatches(expected, job) {
		return fmt.Errorf("validation Job renderer changed the bound workload")
	}
	spec, err := json.Marshal(job.Spec)
	if err != nil {
		return err
	}
	dispatch := pv.KubernetesDispatch{
		RunID: submission.RunID, Side: side, CheckID: pv.SideDispatchCheckID,
		JobName: job.Name, SpecDigest: pv.Digest(spec), State: pv.DispatchPlanned,
	}
	if err := s.store.CreateKubernetesValidationDispatch(ctx, dispatch); err != nil {
		return err
	}
	return s.resumePlannedSideJob(ctx, submission, task, &dispatch)
}

func (s *Service) resumePlannedSideJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, dispatch *pv.KubernetesDispatch) error {
	job, err := s.buildSideJob(submission, task)
	if err != nil {
		return err
	}
	spec, err := json.Marshal(job.Spec)
	if err != nil || pv.Digest(spec) != dispatch.SpecDigest {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "frozen Job specification changed")
	}
	existing := &batchv1.Job{}
	err = s.reader.Get(ctx, client.ObjectKeyFromObject(job), existing)
	if err == nil {
		if existing.UID == "" || !metav1.IsControlledBy(existing, task) || !jobExecutionMatches(job, existing) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "existing Job identity or execution specification changed")
		}
		return s.store.MarkKubernetesValidationDispatchCreated(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, string(existing.UID))
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	if s.config.CanaryHost != "" && s.config.CanaryPort > 0 {
		if err := s.checkCanary(ctx); err != nil {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "trusted network canary is not reachable from the controller")
		}
	}
	bundle, checkoutJSON, delta, err := s.validationSideInputData(submission, dispatch.Side, string(task.UID))
	if err != nil {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "side input bundle creation failed")
	}
	binaryData := map[string][]byte{"bundle.gz": bundle}
	if len(delta) > 0 {
		binaryData["delta.tar.gz"] = delta
	}
	input := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-input", Namespace: job.Namespace},
		Immutable:  new(true),
		BinaryData: binaryData,
		Data:       map[string]string{"checkout.json": string(checkoutJSON)},
	}
	if err := s.OwnObject(task, input); err != nil {
		return err
	}
	if err := s.client.Create(ctx, input); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if preparedSubmission(submission) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "accepted validation Job admission cannot be replayed")
		}
	}
	gateLabels := map[string]string{validationRequestLabel: submission.RequestID, validationJobLabel: job.Name}
	gate := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-gate", Namespace: job.Namespace, Labels: gateLabels},
		Data:       map[string]string{sideGateKey: sideGatePending},
	}
	if err := s.OwnObject(task, gate); err != nil {
		return err
	}
	if err := s.client.Create(ctx, gate); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	currentGate := &corev1.ConfigMap{}
	if err := s.reader.Get(ctx, client.ObjectKeyFromObject(gate), currentGate); err != nil {
		return err
	}
	if !metav1.IsControlledBy(currentGate, task) || !labelsMatch(gateLabels, currentGate.Labels) {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "side network gate is not controlled by validation Task")
	}
	if currentGate.Data[sideGateKey] != sideGatePending {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "side network gate was released before validation Job creation")
	}
	if err := s.client.Create(ctx, job); err != nil {
		if permanentAPIError(err) {
			return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Kubernetes rejected validation Job admission")
		}
		return err
	}
	if job.UID == "" {
		return s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Kubernetes API returned Job without UID")
	}
	return s.store.MarkKubernetesValidationDispatchCreated(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, string(job.UID))
}

const (
	sideGateKey     = "ready"
	sideGatePending = "false"
	sideGateReady   = "true"
)

func (s *Service) validateSideNetworkGate(submission *pv.KubernetesSubmission, task *corev1alpha1.Task, jobName string, gate *corev1.ConfigMap) bool {
	if gate == nil || !metav1.IsControlledBy(gate, task) ||
		!labelsMatch(map[string]string{validationRequestLabel: submission.RequestID, validationJobLabel: jobName}, gate.Labels) {
		return false
	}
	state := gate.Data[sideGateKey]
	return state == sideGatePending || state == sideGateReady
}

func (s *Service) releaseSideNetworkGate(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, jobName string) error {
	gate := &corev1.ConfigMap{}
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: jobName + "-gate"}, gate); err != nil {
		return err
	}
	if !s.validateSideNetworkGate(submission, task, jobName, gate) {
		return fmt.Errorf("side network gate is not controlled by validation Task")
	}
	if gate.Data[sideGateKey] == sideGateReady {
		return nil
	}
	base := gate.DeepCopy()
	if gate.Data == nil {
		gate.Data = make(map[string]string, 1)
	}
	gate.Data[sideGateKey] = sideGateReady
	return s.client.Patch(ctx, gate, client.MergeFrom(base))
}

func sideValidationContainerStarted(pod *corev1.Pod) bool {
	for _, st := range pod.Status.ContainerStatuses {
		if st.Name == validationContainerName && (st.State.Running != nil || st.State.Terminated != nil) {
			return true
		}
	}
	return false
}

func (s *Service) reconcileSideCheckoutGate(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, expected *batchv1.Job, pod *corev1.Pod) (string, error) {
	gate := &corev1.ConfigMap{}
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: expected.Name + "-gate"}, gate); err != nil {
		if apierrors.IsNotFound(err) {
			return "side network gate disappeared during execution", nil
		}
		return "", err
	}
	if !s.validateSideNetworkGate(submission, task, expected.Name, gate) {
		return "side network gate identity or state is invalid", nil
	}
	if gate.Data[sideGateKey] == sideGateReady || sideValidationContainerStarted(pod) {
		return s.verifyDispatchedNetworkPolicy(ctx, task, expected, pod, "validation NetworkPolicy disappeared after network gate release")
	}
	for _, initStatus := range pod.Status.InitContainerStatuses {
		if initStatus.Name == checkoutContainerName && initStatus.State.Terminated != nil {
			if initStatus.State.Terminated.ExitCode != 0 {
				return "side checkout or workspace delta preparation failed", nil
			}
			if err := s.ensureNetworkPolicy(ctx, task, expected, pod); err != nil {
				if permanentAPIError(err) {
					return networkIsolationFailureReason(err, "Kubernetes rejected network isolation policy"), nil
				}
				return "", err
			}
			if err := s.releaseSideNetworkGate(ctx, submission, task, expected.Name); err != nil {
				return "", err
			}
		}
	}
	return "", nil
}

func (s *Service) observeSideJob(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task, dispatch *pv.KubernetesDispatch) (ctrl.Result, error) {
	job := &batchv1.Job{}
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: dispatch.JobName}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "created Job disappeared")
		}
		return ctrl.Result{}, err
	}
	if string(job.UID) != dispatch.JobUID || !metav1.IsControlledBy(job, task) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Job identity changed")
	}
	expected, err := s.buildSideJob(submission, task)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !jobExecutionMatches(expected, job) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Job execution specification changed")
	}
	deadline := time.Duration(sideJobDeadlineSeconds(submission.Manifest, s.config.RunTimeout)+60) * time.Second
	pods := &corev1.PodList{}
	if err := s.reader.List(ctx, pods, client.InNamespace(task.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) == 0 {
		if job.Status.Failed > 0 || time.Since(job.CreationTimestamp.Time) > deadline {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Job failed without a usable Pod")
		}
		return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
	}
	if len(pods.Items) != 1 {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Job created multiple Pods")
	}
	pod := &pods.Items[0]
	if !metav1.IsControlledBy(pod, job) || !labelsMatch(expected.Spec.Template.Labels, pod.Labels) ||
		!podExecutionMatches(expected.Spec.Template.Spec, pod.Spec) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Pod identity or security spec changed")
	}
	if failureReason, gateErr := s.reconcileSideCheckoutGate(ctx, submission, task, expected, pod); gateErr != nil || failureReason != "" {
		if gateErr != nil {
			return ctrl.Result{}, gateErr
		}
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, failureReason)
	}
	status, terminated := validationContainerStatus(pod)
	if !terminated {
		if pod.Status.Phase == corev1.PodFailed || time.Since(job.CreationTimestamp.Time) > deadline {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "Pod setup or execution deadline failed")
		}
		return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
	}
	if !runtimeIdentityMatches(submission, status, pod) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "runtime image identity mismatch")
	}
	if dispatch.State == pv.DispatchObserved && (dispatch.PodUID != string(pod.UID) || dispatch.ContainerID != status.ContainerID) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "observed Pod identity changed")
	}
	if dispatch.State == pv.DispatchCreated {
		if err := s.store.MarkKubernetesValidationDispatchObserved(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, dispatch.JobUID, string(pod.UID), status.ContainerID); err != nil {
			return ctrl.Result{}, err
		}
		dispatch.PodUID, dispatch.ContainerID, dispatch.State = string(pod.UID), status.ContainerID, pv.DispatchObserved
	}
	return s.recordSidePodEvidence(ctx, submission, task, dispatch, pod, status)
}

func (s *Service) recordSidePodEvidence(
	ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task,
	dispatch *pv.KubernetesDispatch, pod *corev1.Pod, status corev1.ContainerStatus,
) (ctrl.Result, error) {
	report, err := s.readPodReport(ctx, pod.Namespace, pod.Name)
	if err != nil {
		if ctx.Err() != nil || IsTransientError(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "terminal Pod report unavailable")
	}
	if report.Version != pv.PodProtocolVersion || report.TaskUID != string(task.UID) || report.PodUID != string(pod.UID) ||
		len(report.CheckEvidence) != len(submission.Manifest.Checks) {
		return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "terminal Pod report identity mismatch")
	}
	for index, check := range submission.Manifest.Checks {
		ev := report.CheckEvidence[index]
		if ev.Observation.RunID != submission.RunID || ev.Observation.CheckID != check.ID ||
			ev.Observation.Side != dispatch.Side || ev.Observation.ImageID != submission.Manifest.Environment.ImageID {
			return ctrl.Result{}, s.store.MarkKubernetesValidationDispatchFailed(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, "terminal Pod check observation mismatch")
		}
		ev.Observation.JobUID = dispatch.JobUID
		ev.Observation.PodUID = string(pod.UID)
		ev.Observation.ContainerID = status.ContainerID
		if err := s.store.RecordPatchVerificationEvidence(ctx, *submission.Binding, ev); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := s.store.MarkKubernetesValidationDispatchRecorded(ctx, dispatch.RunID, dispatch.Side, pv.SideDispatchCheckID, dispatch.JobUID, string(pod.UID)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: s.config.ReconcileInterval}, nil
}

func containerTerminatedZeroWithDigest(status corev1.ContainerStatus, expectedName, expectedDigest string) bool {
	return (expectedName == "" || status.Name == expectedName) &&
		status.ContainerID != "" && status.RestartCount == 0 &&
		status.State.Terminated != nil && status.State.Terminated.ExitCode == 0 &&
		expectedDigest != "" && imageDigest(status.ImageID) == expectedDigest
}

func runtimeIdentityMatches(submission *pv.KubernetesSubmission, status corev1.ContainerStatus, pod *corev1.Pod) bool {
	helperID := imageDigest(submission.Manifest.Environment.Dependencies[helperImageIDKey])
	mainID := imageDigest(submission.Manifest.Environment.ImageID)
	if !containerTerminatedZeroWithDigest(status, "", mainID) {
		return false
	}
	if pv.IsFullCheckoutManifest(submission.Manifest) {
		generalID := imageDigest(submission.Manifest.Environment.Dependencies["orka.remediation.general-image-id"])
		return len(pod.Status.InitContainerStatuses) == 2 &&
			containerTerminatedZeroWithDigest(pod.Status.InitContainerStatuses[0], checkoutContainerName, generalID) &&
			containerTerminatedZeroWithDigest(pod.Status.InitContainerStatuses[1], installRunnerContainerName, helperID)
	}
	return len(pod.Status.InitContainerStatuses) == 1 &&
		containerTerminatedZeroWithDigest(pod.Status.InitContainerStatuses[0], installRunnerContainerName, helperID)
}

func jobExecutionMatches(expected, actual *batchv1.Job) bool {
	return ptr.Deref(actual.Spec.BackoffLimit, int32(-1)) == 0 &&
		ptr.Deref(actual.Spec.ActiveDeadlineSeconds, int64(-1)) == ptr.Deref(expected.Spec.ActiveDeadlineSeconds, int64(-2)) &&
		!ptr.Deref(actual.Spec.Suspend, false) && ptr.Deref(actual.Spec.Parallelism, int32(1)) == 1 &&
		(expected.Spec.PodReplacementPolicy == nil || reflect.DeepEqual(expected.Spec.PodReplacementPolicy, actual.Spec.PodReplacementPolicy)) &&
		reflect.DeepEqual(expected.Spec.PodFailurePolicy, actual.Spec.PodFailurePolicy) &&
		labelsMatch(expected.Spec.Template.Labels, actual.Spec.Template.Labels) &&
		actual.Spec.BackoffLimitPerIndex == nil && actual.Spec.MaxFailedIndexes == nil && actual.Spec.ManagedBy == nil &&
		ptr.Deref(actual.Spec.CompletionMode, batchv1.NonIndexedCompletion) == batchv1.NonIndexedCompletion &&
		ptr.Deref(actual.Spec.Completions, int32(1)) == 1 && podExecutionMatches(expected.Spec.Template.Spec, actual.Spec.Template.Spec)
}

func labelsMatch(expected, actual map[string]string) bool {
	for key, value := range expected {
		if observed, found := actual[key]; !found || observed != value {
			return false
		}
	}
	return true
}

func podExecutionMatches(expected, actual corev1.PodSpec) bool {
	if actual.HostNetwork || actual.HostPID || actual.HostIPC || ptr.Deref(actual.ShareProcessNamespace, false) ||
		ptr.Deref(actual.EnableServiceLinks, true) ||
		ptr.Deref(actual.AutomountServiceAccountToken, true) || len(actual.EphemeralContainers) != 0 ||
		actual.RuntimeClassName != nil || actual.RestartPolicy != corev1.RestartPolicyNever ||
		!reflect.DeepEqual(expected.SecurityContext, actual.SecurityContext) ||
		!reflect.DeepEqual(expected.NodeSelector, actual.NodeSelector) ||
		len(expected.Containers) != len(actual.Containers) || len(expected.InitContainers) != len(actual.InitContainers) ||
		len(expected.Volumes) != len(actual.Volumes) {
		return false
	}

	for index := range expected.Volumes {
		if !reflect.DeepEqual(expected.Volumes[index], actual.Volumes[index]) {
			return false
		}
	}
	containers := append(append([]corev1.Container{}, actual.InitContainers...), actual.Containers...)
	for index, container := range append(append([]corev1.Container{}, expected.InitContainers...), expected.Containers...) {
		observed := containers[index]
		observed.TerminationMessagePath, observed.TerminationMessagePolicy = "", ""
		container.TerminationMessagePath, container.TerminationMessagePolicy = "", ""
		if !reflect.DeepEqual(container, observed) {
			return false
		}
	}
	return true
}

func JobExecutionMatches(expected, actual *batchv1.Job) bool {
	return jobExecutionMatches(expected, actual)
}

func PodExecutionMatches(expected, actual corev1.PodSpec) bool {
	return podExecutionMatches(expected, actual)
}

func (s *Service) cleanupSubmission(ctx context.Context, submission *pv.KubernetesSubmission, reason string) (bool, error) {
	allGone := true
	var record *pv.Record
	if submission.RunID != "" {
		var err error
		record, err = s.store.GetPatchVerificationRun(ctx, submission.RunID)
		if err != nil && !errors.Is(err, pv.ErrIntegrity) {
			return false, err
		}
	}
	for _, side := range pv.ActionSides(submission.Manifest.Action) {
		name, uid := submission.OriginalTaskName, submission.OriginalTaskUID
		if side == pv.Patched {
			name, uid = submission.PatchedTaskName, submission.PatchedTaskUID
		}
		task := &corev1alpha1.Task{}
		err := s.reader.Get(ctx, client.ObjectKey{Namespace: submission.Namespace, Name: name}, task)
		present := !apierrors.IsNotFound(err)
		if apierrors.IsNotFound(err) {
			if uid == "" {
				continue
			}
			task = &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: submission.Namespace, UID: types.UID(uid)}}
			err = nil
		}
		if err != nil {
			return false, err
		}
		if uid == "" && task.UID != "" {
			expected := s.validationTask(submission, side, name)
			if reflect.DeepEqual(task.Spec, expected.Spec) && reflect.DeepEqual(task.OwnerReferences, expected.OwnerReferences) &&
				validationAnnotationsMatch(task, expected) {
				if err := s.store.RecordKubernetesValidationTaskUID(ctx, submission.Namespace, submission.RequestID, side, string(task.UID)); err != nil {
					return false, err
				}
				uid = string(task.UID)
			}
		}
		if uid == "" || string(task.UID) != uid {
			if submission.Manifest.Environment.Dependencies[pv.PreparationUIDKey] != "" {
				return false, pv.ErrBinding
			}
			continue
		}
		gone, err := s.cleanupTaskObjects(ctx, submission, task)
		if err != nil {
			return false, err
		}
		if !gone {
			allGone = false
			continue
		}
		if !present {
			continue
		}
		phase := validationCleanupPhase(submission, record)
		if task.Status.Phase != phase {
			base := task.DeepCopy()
			task.Status.Phase = phase
			task.Status.Message = reason
			if record != nil {
				task.Status.Message = string(record.Assessment.Conclusion) + ": " + record.Assessment.Reason
			}
			task.Status.CompletionTime = &metav1.Time{Time: time.Now().UTC()}
			if err := s.client.Status().Patch(ctx, task, client.MergeFrom(base)); err != nil {
				return false, err
			}
		}
		if controllerutil.ContainsFinalizer(task, validationFinalizer) {
			base := task.DeepCopy()
			controllerutil.RemoveFinalizer(task, validationFinalizer)
			if err := s.client.Patch(ctx, task, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return false, err
			}
		}
	}
	return allGone, nil
}

func validationCleanupPhase(submission *pv.KubernetesSubmission, record *pv.Record) corev1alpha1.TaskPhase {
	if submission.State == pv.SubmissionCancelling || (record != nil && record.State == pv.RunCancelled) {
		return corev1alpha1.TaskPhaseCancelled
	}
	if record != nil && record.State == pv.RunFinalized {
		return corev1alpha1.TaskPhaseSucceeded
	}
	return corev1alpha1.TaskPhaseFailed
}

func dispatchCheckIDs(manifest pv.Manifest) []string {
	if pv.IsFullCheckoutManifest(manifest) {
		return []string{pv.SideDispatchCheckID}
	}
	ids := make([]string, 0, len(manifest.Checks))
	for _, check := range manifest.Checks {
		ids = append(ids, check.ID)
	}
	return ids
}

func (s *Service) cleanupTaskObjects(ctx context.Context, submission *pv.KubernetesSubmission, task *corev1alpha1.Task) (bool, error) {
	if submission.RunID == "" {
		return true, nil
	}
	side := pv.Original
	if task.Name == submission.PatchedTaskName {
		side = pv.Patched
	}
	checkIDs := dispatchCheckIDs(submission.Manifest)
	gone := true
	jobUIDs := make(map[string]bool)
	jobNames := make([]string, 0, len(checkIDs))
	for _, checkID := range checkIDs {
		dispatch, err := s.store.GetKubernetesValidationDispatch(ctx, submission.RunID, side, checkID)
		if errors.Is(err, pv.ErrRunNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if dispatch.JobUID != "" {
			jobUIDs[dispatch.JobUID] = true
		}
		jobNames = append(jobNames, dispatch.JobName)
		job := &batchv1.Job{}
		if err := s.reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: dispatch.JobName}, job); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		if !metav1.IsControlledBy(job, task) {
			return false, fmt.Errorf("validation cleanup refused an unowned Job")
		}
		if dispatch.JobUID != "" && string(job.UID) != dispatch.JobUID {
			return false, fmt.Errorf("validation cleanup refused a replaced Job")
		}
		jobUIDs[string(job.UID)] = true
		gone = false
		if job.DeletionTimestamp.IsZero() {
			if err := s.client.Delete(ctx, job, client.Preconditions{UID: new(job.UID)}, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
	}
	if !gone {
		return false, nil
	}
	hasPods, err := HasJobPods(ctx, s.reader, task.Namespace, jobUIDs, jobNames...)
	if err != nil {
		return false, err
	}
	if hasPods {
		return false, nil
	}
	for _, checkID := range checkIDs {
		jobName := validationJobName(submission.RunID, side, checkID)
		objects := []client.Object{
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: jobName + "-input", Namespace: task.Namespace}},
			validationNetworkPolicy(task, jobName),
		}
		if checkID == pv.SideDispatchCheckID {
			objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: jobName + "-gate", Namespace: task.Namespace}})
		}
		for _, object := range objects {
			if err := s.reader.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, err
			}
			if !metav1.IsControlledBy(object, task) {
				return false, fmt.Errorf("validation cleanup refused an unowned resource")
			}
			if err := s.client.Delete(ctx, object, client.Preconditions{UID: new(object.GetUID())}); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
	}
	return true, nil
}
func validationContainerStatus(pod *corev1.Pod) (corev1.ContainerStatus, bool) {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == validationContainerName && status.State.Terminated != nil {
			return status, true
		}
	}
	return corev1.ContainerStatus{}, false
}

func (s *Service) readPodReport(ctx context.Context, namespace, pod string) (pv.PodReport, error) {
	stream, err := s.kubeClient.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{Container: validationContainerName}).Stream(ctx)
	if err != nil {
		return pv.PodReport{}, err
	}
	content, err := io.ReadAll(io.LimitReader(stream, pv.MaxPodReportBytes+1))
	closeErr := stream.Close()
	if err != nil || closeErr != nil {
		return pv.PodReport{}, errors.Join(err, closeErr)
	}
	if len(content) > pv.MaxPodReportBytes {
		return pv.PodReport{}, pv.ErrLimit
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	var report pv.PodReport
	if err := decoder.Decode(&report); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return report, io.ErrUnexpectedEOF
		}
		return report, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) || strings.TrimSpace(string(content)) == "" {
		return report, pv.ErrEvidence
	}
	return report, nil
}
