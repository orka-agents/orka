package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/operatoraccess"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	defaultWorkspaceCredentialKey     = "token"
	workspaceCredentialKeyPassword    = "password"
	maxBrokeredCredentialBytes        = 32 << 10
	apiErrorCredentialMaterialInvalid = "credential_material_invalid"
)

func (s *Server) issuePublisherCredential(c fiber.Ctx) error {
	expectedBearer, err := readSecretAtEnvPath(envWorkspacePublisherControllerTokenFile, 16)
	if err != nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{apiFieldError: "credential_broker_unavailable"})
	}
	bearer := strings.TrimSpace(strings.TrimPrefix(string(c.Request().Header.Peek("Authorization")), "Bearer "))
	if !constantAPIStringEqual(bearer, string(expectedBearer)) {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	var request publisherservice.CredentialMaterialRequest
	decoder := json.NewDecoder(strings.NewReader(string(c.Body())))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) == nil || request.Validate() != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{apiFieldError: apiErrorInvalidRequest})
	}
	if request.ParentOperation == publisherservice.OperationBranchRebase {
		return s.issueBranchRebaseCredential(c, request)
	}
	task, reference, frozenResourceVersion, credentialRole, err := s.authorizePublisherCredentialRequest(c.Context(), request)
	if err != nil {
		return brokerAuthorizationFailure(c, err)
	}
	if err := s.authorizePublisherParentEffect(c.Context(), request.ParentOperation, request.Metadata); err != nil {
		return brokerAuthorizationFailure(c, err)
	}
	binding, err := s.frozenPromptCredentialBinding(c.Context(), task, credentialRole, request.ParentOperation)
	if err != nil {
		return brokerAuthorizationFailure(c, err)
	}
	if binding.SecretName != reference.Name ||
		!workspacecredential.KeyMatchesReference(binding.SecretKey, reference.Key, credentialRole != string(publisherservice.CredentialRoleCommitSign)) ||
		binding.ResourceVersion != frozenResourceVersion {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	secretReader := client.Reader(s.client)
	if s.config.APIReader != nil {
		secretReader = s.config.APIReader
	}
	secret := &corev1.Secret{}
	if err := secretReader.Get(c.Context(), client.ObjectKey{Namespace: task.Namespace, Name: reference.Name}, secret); err != nil {
		return brokerCredentialReadFailure(c, err)
	}
	if secret.ResourceVersion == "" {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{apiFieldError: workspacecredential.CodeBrokerUnavailable})
	}
	if code := workspacecredential.Verify(
		frozenPromptCredential(binding), secret, s.config.WorkspaceCredentialFingerprintKey,
		credentialRole != string(publisherservice.CredentialRoleCommitSign),
	); code != "" {
		return c.Status(fiber.StatusGone).JSON(fiber.Map{apiFieldError: code})
	}
	value := bytes.TrimSpace(secret.Data[binding.SecretKey])
	if request.Reference.Kind == publisherservice.CredentialSSHSigningKey {
		if len(value) == 0 || len(value) > maxBrokeredCredentialBytes || bytes.ContainsAny(value, "\x00") {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
		}
	} else if len(value) == 0 || len(value) > maxBrokeredCredentialBytes || bytes.ContainsAny(value, "\r\n\x00") {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
	}
	material, err := formatPublisherCredential(request.Reference.Kind, value)
	if err != nil {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
	}
	return c.JSON(publisherservice.CredentialMaterialResponse{Material: material, ResourceVersion: secret.ResourceVersion})
}

func (s *Server) issueBranchRebaseCredential(c fiber.Ctx, request publisherservice.CredentialMaterialRequest) error {
	if err := s.authorizePublisherParentEffect(c.Context(), request.ParentOperation, request.Metadata); err != nil {
		return brokerAuthorizationFailure(c, err)
	}
	monitorName := strings.TrimPrefix(request.Metadata.PublicationID, "rm-rebase-")
	if monitorName == "" || monitorName == request.Metadata.PublicationID {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	reader := s.authorizationReader()
	monitor := &corev1alpha1.RepositoryMonitor{}
	if err := reader.Get(c.Context(), client.ObjectKey{Namespace: request.Metadata.Namespace, Name: monitorName}, monitor); err != nil {
		return brokerAuthorizationFailure(c, brokerLookupFailure(err, "branch rebase monitor was not found"))
	}
	if !monitor.Spec.Repair.Enabled || !strings.EqualFold(strings.TrimSpace(monitor.Spec.Repair.UpdateBranchStrategy), "rebase") {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	var expectedSecretName string
	var candidateKeys []string
	switch {
	case request.Reference.Kind == publisherservice.CredentialSSHSigningKey && request.Reference.Role == publisherservice.CredentialRoleCommitSign:
		if monitor.Spec.Commit.SigningCredentialRef == nil {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
		}
		expectedSecretName = strings.TrimSpace(monitor.Spec.Commit.SigningCredentialRef.Name)
		candidateKeys = []string{"signingKey", "key", "id_ed25519"}
	case request.Reference.Kind == publisherservice.CredentialHTTPExtraHeader && request.Reference.Role == publisherservice.CredentialRoleTargetWrite:
		if monitor.Spec.PublicationCredentialRef == nil {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
		}
		expectedSecretName = strings.TrimSpace(monitor.Spec.PublicationCredentialRef.Name)
		candidateKeys = []string{defaultWorkspaceCredentialKey, workspaceCredentialKeyPassword, "GITHUB_TOKEN"}
	default:
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	if expectedSecretName == "" || request.Reference.Name != expectedSecretName {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
	}
	secret := &corev1.Secret{}
	if err := reader.Get(c.Context(), client.ObjectKey{Namespace: monitor.Namespace, Name: expectedSecretName}, secret); err != nil {
		return brokerCredentialReadFailure(c, err)
	}
	if secret.ResourceVersion == "" {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{apiFieldError: workspacecredential.CodeBrokerUnavailable})
	}
	var value []byte
	for _, k := range candidateKeys {
		if trimmed := bytes.TrimSpace(secret.Data[k]); len(trimmed) > 0 {
			value = trimmed
			break
		}
	}
	if request.Reference.Kind == publisherservice.CredentialSSHSigningKey {
		if len(value) == 0 || len(value) > maxBrokeredCredentialBytes || bytes.ContainsAny(value, "\x00") {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
		}
	} else if len(value) == 0 || len(value) > maxBrokeredCredentialBytes || bytes.ContainsAny(value, "\r\n\x00") {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
	}
	material, err := formatPublisherCredential(request.Reference.Kind, value)
	if err != nil {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorCredentialMaterialInvalid})
	}
	return c.JSON(publisherservice.CredentialMaterialResponse{Material: material, ResourceVersion: secret.ResourceVersion})
}

func brokerAuthorizationFailure(c fiber.Ctx, err error) error {
	if errors.Is(err, errPublisherArtifactAuthorizationUnavailable) {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{apiFieldError: workspacecredential.CodeBrokerUnavailable})
	}
	return c.Status(fiber.StatusForbidden).JSON(fiber.Map{apiFieldError: apiErrorAuthorizationFailed})
}

func brokerLookupFailure(err error, refusal string) error {
	if apierrors.IsNotFound(err) || errors.Is(err, errPublisherAuthorizationObjectNotFound) || errors.Is(err, controller.ErrACPTaskIdentityChanged) {
		return errors.New(refusal)
	}
	return fmt.Errorf("%w: %s: %w", errPublisherArtifactAuthorizationUnavailable, refusal, err)
}

func brokerCredentialReadFailure(c fiber.Ctx, err error) error {
	if apierrors.IsNotFound(err) {
		return c.Status(fiber.StatusGone).JSON(fiber.Map{apiFieldError: workspacecredential.CodeSecretMissing})
	}
	return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{apiFieldError: workspacecredential.CodeBrokerUnavailable})
}

func frozenPromptCredential(binding *corev1alpha1.PromptCredentialBinding) workspacecredential.Frozen {
	return workspacecredential.Frozen{
		Scheme: binding.Scheme, Namespace: binding.Namespace, SecretUID: binding.SecretUID,
		SecretKey: binding.SecretKey, ResourceVersion: binding.ResourceVersion,
		Fingerprint: binding.MaterialFingerprint, Authority: binding.Authority,
	}
}

func (s *Server) authorizePublisherCredentialRequest(
	ctx context.Context,
	request publisherservice.CredentialMaterialRequest,
) (*corev1alpha1.Task, *corev1alpha1.WorkspaceCredentialReference, string, string, error) {
	if request.ParentOperation == publisherservice.OperationWorkspaceResolve || request.ParentOperation == publisherservice.OperationWorkspacePrepare {
		return s.authorizeWorkspaceReadCredential(ctx, request)
	}
	task, reference, frozenResourceVersion, credentialRole, err := s.authorizePublicationCredential(ctx, request)
	return task, reference, frozenResourceVersion, credentialRole, err
}

func (s *Server) authorizeWorkspaceReadCredential(
	ctx context.Context,
	request publisherservice.CredentialMaterialRequest,
) (*corev1alpha1.Task, *corev1alpha1.WorkspaceCredentialReference, string, string, error) {
	task, err := s.findTaskByUID(ctx, request.Metadata.Namespace, request.Metadata.TaskID)
	if err != nil {
		return nil, nil, "", "", brokerLookupFailure(err, "workspace read credential is unavailable")
	}
	if task.Status.Execution == nil || task.Spec.Workspace == nil {
		return nil, nil, "", "", fmt.Errorf("workspace read credential is unavailable")
	}
	execution := task.Status.Execution
	operationPrefix := "workspace-resolve-"
	if request.ParentOperation == publisherservice.OperationWorkspacePrepare {
		operationPrefix = "workspace-prepare-"
	}
	if !taskStateAllowsWorkspacePreparation(execution.State) ||
		request.Metadata.PublicationID != "" ||
		request.Metadata.OperationID != operationPrefix+execution.PromptID || request.Reference.Kind != publisherservice.CredentialHTTPExtraHeader {
		return nil, nil, "", "", fmt.Errorf("workspace read credential request is not bound to the planned task")
	}
	workspace := task.Spec.Workspace
	var reference *corev1alpha1.WorkspaceCredentialReference
	var frozenResourceVersion string
	switch request.Reference.Role {
	case "", publisherservice.CredentialRoleSourceRead:
		reference = workspace.ReadCredentialRef
		frozenResourceVersion = execution.ReadCredentialResourceVersion
	case publisherservice.CredentialRoleTargetRead:
		reference = workspace.PublicationReadCredentialRef
		frozenResourceVersion = execution.PublicationReadCredentialResourceVersion
	case publisherservice.CredentialRoleTargetWrite, publisherservice.CredentialRoleForge,
		publisherservice.CredentialRoleCommitSign:
		fallthrough
	default:
		return nil, nil, "", "", fmt.Errorf("workspace read credential role is invalid")
	}
	if reference == nil || request.Reference.Name != reference.Name || frozenResourceVersion == "" {
		return nil, nil, "", "", fmt.Errorf("workspace read credential request is not bound to the planned task")
	}
	role := request.Reference.Role
	if role == "" {
		role = publisherservice.CredentialRoleSourceRead
	}
	return task, reference, frozenResourceVersion, string(role), nil
}

func (s *Server) authorizePublicationCredential(
	ctx context.Context,
	request publisherservice.CredentialMaterialRequest,
) (*corev1alpha1.Task, *corev1alpha1.WorkspaceCredentialReference, string, string, error) {
	task, publication, err := s.taskAndPublicationForCredential(ctx, request)
	if err != nil {
		return nil, nil, "", "", err
	}
	if task.Status.Execution == nil || task.Spec.Workspace == nil {
		return nil, nil, "", "", fmt.Errorf("publication credential is unavailable")
	}
	execution := task.Status.Execution
	if execution.State != corev1alpha1.TaskExecutionStateSucceeded {
		return nil, nil, "", "", fmt.Errorf("publication credential request is not bound to the settled task")
	}
	if request.ParentOperation == publisherservice.OperationPublicationPublish || request.ParentOperation == publisherservice.OperationPullRequestComment {
		tainted := operatoraccess.Tainted(task.Annotations)
		if !tainted {
			if tainted, err = controller.ACPTaskOperatorTainted(ctx, s.authorizationReader(), task); err != nil {
				return nil, nil, "", "", brokerLookupFailure(err, "publication credential is unavailable")
			}
		}
		if tainted {
			return nil, nil, "", "", fmt.Errorf("publication credential is unavailable for an operator-tainted task")
		}
	}
	kind, expectedState, expectedCredentialKind := publicationCredentialOperation(request.ParentOperation)
	credentialRole := request.Reference.Role
	if credentialRole == "" {
		credentialRole = publisherservice.CredentialRole(promptCredentialRoleForOperation(request.ParentOperation))
	}
	if request.ParentOperation == publisherservice.OperationPublicationPrepare {
		if request.Reference.Kind == publisherservice.CredentialSSHSigningKey {
			if credentialRole != publisherservice.CredentialRoleCommitSign {
				return nil, nil, "", "", fmt.Errorf("publication credential role is invalid for the requested operation")
			}
			expectedCredentialKind = publisherservice.CredentialSSHSigningKey
		} else if credentialRole != publisherservice.CredentialRoleSourceRead && credentialRole != publisherservice.CredentialRoleTargetRead {
			return nil, nil, "", "", fmt.Errorf("publication credential role is invalid for the requested operation")
		}
	} else if credentialRole != publisherservice.CredentialRole(promptCredentialRoleForOperation(request.ParentOperation)) {
		return nil, nil, "", "", fmt.Errorf("publication credential role is invalid for the requested operation")
	}
	if request.ParentOperation == publisherservice.OperationPublicationPreflight {
		kind, _ = preflightOperationKinds(request.Metadata.OperationID)
	}
	reference, frozenVersion := publicationCredentialBinding(task, request.ParentOperation, credentialRole)
	if kind == "" || reference == nil || frozenVersion == "" || request.Reference.Kind != expectedCredentialKind ||
		request.Reference.Name != reference.Name || request.Metadata.OperationID != controller.ACPPublicationOperationID(kind, task) {
		return nil, nil, "", "", fmt.Errorf("publication credential operation identity is invalid")
	}
	if publication != nil && string(publication.Status.State) != string(expectedState) {
		return nil, nil, "", "", fmt.Errorf("publication credential state is invalid")
	}
	return task, reference, frozenVersion, string(credentialRole), nil
}

func publicationCredentialBinding(
	task *corev1alpha1.Task,
	operation publisherservice.Operation,
	role publisherservice.CredentialRole,
) (*corev1alpha1.WorkspaceCredentialReference, string) {
	if task == nil || task.Status.Execution == nil || task.Spec.Workspace == nil {
		return nil, ""
	}
	workspace := task.Spec.Workspace
	execution := task.Status.Execution
	switch operation {
	case publisherservice.OperationPublicationPreflight, publisherservice.OperationPublicationVerify:
		return workspace.PublicationReadCredentialRef, execution.PublicationReadCredentialResourceVersion
	case publisherservice.OperationPublicationPrepare:
		if role == publisherservice.CredentialRoleCommitSign {
			return workspace.CommitSigningCredentialRef, execution.CommitSigningCredentialResourceVersion
		}
		if role == publisherservice.CredentialRoleTargetRead {
			return workspace.PublicationReadCredentialRef, execution.PublicationReadCredentialResourceVersion
		}
		return workspace.ReadCredentialRef, execution.ReadCredentialResourceVersion
	case publisherservice.OperationPublicationPublish:
		return workspace.PublicationWriteCredential(), execution.PublicationCredentialResourceVersion
	case publisherservice.OperationPullRequestReconcile, publisherservice.OperationPullRequestComment:
		return workspace.ForgeCredentialRef, execution.ForgeCredentialResourceVersion
	case publisherservice.OperationWorkspaceResolve, publisherservice.OperationWorkspacePrepare,
		publisherservice.OperationPublicationReclaim, publisherservice.OperationBranchRebase, publisherservice.OperationPullRequestCommentReceipt:
	}
	return nil, ""
}

func (s *Server) taskAndPublicationForCredential(
	ctx context.Context,
	request publisherservice.CredentialMaterialRequest,
) (*corev1alpha1.Task, *corev1alpha1.Publication, error) {
	if request.ParentOperation == publisherservice.OperationPullRequestComment {
		task, err := s.findTaskByUID(ctx, request.Metadata.Namespace, request.Metadata.TaskID)
		if err != nil {
			return nil, nil, brokerLookupFailure(err, "comment credential is unavailable")
		}
		if !commentCredentialAllowed(task, request.Reference.Role) {
			return nil, nil, fmt.Errorf("comment credential is unavailable")
		}
		return task, nil, nil
	}
	if request.ParentOperation == publisherservice.OperationPublicationPreflight {
		var tasks corev1alpha1.TaskList
		if err := s.authorizationReader().List(ctx, &tasks, client.InNamespace(request.Metadata.Namespace)); err != nil {
			return nil, nil, brokerLookupFailure(err, "publication Task not found")
		}
		for i := range tasks.Items {
			candidate := &tasks.Items[i]
			if candidate.Status.Execution != nil && controller.ACPPublicationIDForTask(candidate) == request.Metadata.PublicationID {
				return candidate.DeepCopy(), nil, nil
			}
		}
		return nil, nil, fmt.Errorf("publication Task not found")
	}
	publication, err := s.findPublicationByID(ctx, request.Metadata.Namespace, request.Metadata.PublicationID)
	if err != nil {
		return nil, nil, brokerLookupFailure(err, "publication not found")
	}
	task, err := s.findTaskByUID(ctx, request.Metadata.Namespace, publication.Spec.TaskUID)
	if err != nil {
		return nil, nil, brokerLookupFailure(err, "publication Task not found")
	}
	return task, publication, nil
}

func commentCredentialAllowed(task *corev1alpha1.Task, role publisherservice.CredentialRole) bool {
	if role != publisherservice.CredentialRoleForge || task == nil || !task.DeletionTimestamp.IsZero() || task.Spec.Type != corev1alpha1.TaskTypeAgent {
		return false
	}
	if _, cancelled := task.Annotations[labels.AnnotationCancelRequested]; cancelled || task.Status.Phase.IsTerminal() {
		return false
	}
	workspace, delivery := task.Spec.Workspace, task.Status.Delivery
	if workspace == nil || workspace.Intent != corev1alpha1.WorkspaceIntentWrite || workspace.Publication == nil ||
		workspace.Publication.Comment == nil || workspace.Publication.Comment.Source != corev1alpha1.TaskPublicationCommentSourceTaskResult ||
		delivery == nil || delivery.Comment != nil || delivery.Reason == corev1alpha1.TaskDeliveryReasonCancellationRequestedAfterPublish ||
		string(delivery.State) != string(delivery.Outcome) {
		return false
	}
	return delivery.State == corev1alpha1.TaskDeliveryStateVerifiedExact || delivery.State == corev1alpha1.TaskDeliveryStateDeliveredSuperseded ||
		delivery.State == corev1alpha1.TaskDeliveryStateNoChange
}

func publicationCredentialOperation(operation publisherservice.Operation) (string, store.PublicationState, publisherservice.CredentialKind) {
	switch operation {
	case publisherservice.OperationPublicationPreflight:
		return "preflight", "", publisherservice.CredentialHTTPExtraHeader
	case publisherservice.OperationPublicationPrepare:
		return "prepare", store.PublicationPreparing, publisherservice.CredentialHTTPExtraHeader
	case publisherservice.OperationPublicationPublish:
		return "publish", store.PublicationPublishing, publisherservice.CredentialHTTPExtraHeader
	case publisherservice.OperationPublicationVerify:
		return "verify", store.PublicationVerifying, publisherservice.CredentialHTTPExtraHeader
	case publisherservice.OperationPullRequestComment:
		return controller.ACPCommentOperation, "", publisherservice.CredentialForgeToken
	case publisherservice.OperationPullRequestReconcile:
		return "pr-reconcile", store.PublicationVerifying, publisherservice.CredentialForgeToken
	case publisherservice.OperationWorkspaceResolve, publisherservice.OperationWorkspacePrepare,
		publisherservice.OperationPublicationReclaim, publisherservice.OperationBranchRebase, publisherservice.OperationPullRequestCommentReceipt:
	}
	return "", "", ""
}

func preflightOperationKinds(operationID string) (string, string) {
	if strings.HasPrefix(operationID, controller.ACPClaimRefreshOperationKind+"-") {
		return controller.ACPClaimRefreshOperationKind, controller.ACPClaimRefreshEffectKind
	}
	return "preflight", "publisher.preflight"
}

func promptCredentialRoleForOperation(operation publisherservice.Operation) string {
	switch operation {
	case publisherservice.OperationWorkspaceResolve, publisherservice.OperationWorkspacePrepare, publisherservice.OperationPublicationPrepare:
		return string(store.PromptCredentialSourceRead)
	case publisherservice.OperationPublicationPreflight, publisherservice.OperationPublicationVerify:
		return string(store.PromptCredentialTargetRead)
	case publisherservice.OperationPublicationPublish:
		return string(store.PromptCredentialTargetWrite)
	case publisherservice.OperationPullRequestReconcile, publisherservice.OperationPullRequestComment:
		return string(store.PromptCredentialForge)
	case publisherservice.OperationPublicationReclaim, publisherservice.OperationBranchRebase, publisherservice.OperationPullRequestCommentReceipt:
	}
	return ""
}

func (s *Server) frozenPromptCredentialBinding(
	ctx context.Context,
	task *corev1alpha1.Task,
	role string,
	operation publisherservice.Operation,
) (*corev1alpha1.PromptCredentialBinding, error) {
	if task == nil || task.Status.Execution == nil || role == "" {
		return nil, fmt.Errorf("prompt credential binding identity is incomplete")
	}
	var attempts corev1alpha1.PromptAttemptList
	if err := s.authorizationReader().List(ctx, &attempts, client.InNamespace(task.Namespace)); err != nil {
		return nil, brokerLookupFailure(err, "prompt credential binding was not found")
	}
	var match *corev1alpha1.PromptCredentialBinding
	for i := range attempts.Items {
		attempt := &attempts.Items[i]
		if attempt.Spec.TaskUID != string(task.UID) || attempt.Spec.Attempt != int64(task.Status.Execution.Attempt) ||
			attempt.Spec.PromptID != task.Status.Execution.PromptID {
			continue
		}
		if operation == publisherservice.OperationPullRequestComment && (task.Status.Delivery == nil ||
			attempt.Status.ExecutionState != "Succeeded" || string(attempt.Status.DeliveryState) != string(task.Status.Delivery.State)) {
			return nil, fmt.Errorf("comment delivery does not match the prompt attempt")
		}
		for j := range attempt.Spec.CredentialBindings {
			binding := &attempt.Spec.CredentialBindings[j]
			if binding.Role != role {
				continue
			}
			if match != nil {
				return nil, fmt.Errorf("prompt credential role is ambiguous")
			}
			copy := *binding
			match = &copy
		}
	}
	if match == nil {
		return nil, fmt.Errorf("prompt credential binding was not found")
	}
	return match, nil
}

func formatPublisherCredential(kind publisherservice.CredentialKind, value []byte) (string, error) {
	if kind == publisherservice.CredentialSSHSigningKey {
		if len(bytes.TrimSpace(value)) == 0 {
			return "", fmt.Errorf("credential is empty")
		}
		return base64.StdEncoding.EncodeToString(value), nil
	}
	trimmed := strings.TrimSpace(string(value))
	if trimmed == "" {
		return "", fmt.Errorf("credential is empty")
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "authorization:") {
		parts := strings.Fields(strings.TrimSpace(trimmed[len("Authorization:"):]))
		if len(parts) != 2 || parts[1] == "" {
			return "", fmt.Errorf("authorization credential is invalid")
		}
		if kind == publisherservice.CredentialForgeToken {
			if !strings.EqualFold(parts[0], "bearer") {
				return "", fmt.Errorf("forge authorization credential must use Bearer")
			}
			return parts[1], nil
		}
		switch {
		case strings.EqualFold(parts[0], "bearer"):
			return "Authorization: Bearer " + parts[1], nil
		case strings.EqualFold(parts[0], "basic"):
			decoded, err := base64.StdEncoding.DecodeString(parts[1])
			if err != nil || !bytes.Contains(decoded, []byte(":")) {
				return "", fmt.Errorf("basic authorization credential is invalid")
			}
			return "Authorization: Basic " + parts[1], nil
		default:
			return "", fmt.Errorf("authorization credential scheme is unsupported")
		}
	}
	if kind == publisherservice.CredentialForgeToken {
		return trimmed, nil
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + trimmed))
	return "Authorization: Basic " + encoded, nil
}
