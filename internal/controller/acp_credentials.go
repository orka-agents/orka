package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	defaultACPWorkspaceCredentialKey = "token"
	maxACPWorkspaceCredentialBytes   = 32 << 10
)

func (d *ACPDispatcher) freezeWorkspaceCredentialVersions(ctx context.Context, task *corev1alpha1.Task, attemptID string) error {
	if task == nil || task.Status.Execution == nil || task.Spec.Workspace == nil {
		return nil
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return fmt.Errorf("load frozen workspace credential bindings: %w", err)
	}
	workspace := task.Spec.Workspace
	execution := task.Status.Execution
	credentials := []struct {
		role      store.PromptCredentialRole
		label     string
		reference *corev1alpha1.WorkspaceCredentialReference
		expected  string
	}{
		{store.PromptCredentialSourceRead, "read workspace credential", workspace.ReadCredentialRef, execution.ReadCredentialResourceVersion},
		{store.PromptCredentialTargetRead, "publication read credential", workspace.PublicationReadCredentialRef, execution.PublicationReadCredentialResourceVersion},
		{store.PromptCredentialTargetWrite, "publication write credential", workspace.PublicationCredentialRef, execution.PublicationCredentialResourceVersion},
		{store.PromptCredentialForge, "forge credential", workspace.ForgeCredentialRef, execution.ForgeCredentialResourceVersion},
		{store.PromptCredentialCommitSign, "commit signing credential", workspace.CommitSigningCredentialRef, execution.CommitSigningCredentialResourceVersion},
	}
	for _, credential := range credentials {
		if binding := promptAttemptCredentialBinding(attempt, credential.role); binding != nil && binding.Scheme != "" {
			if err := d.verifyFrozenWorkspaceCredential(ctx, task, credential.reference, *binding, credential.label); err != nil {
				return err
			}
			continue
		}
		current, err := d.workspaceCredentialResourceVersion(ctx, task, credential.reference)
		if err != nil {
			err = classifyACPWorkspaceCredentialFreezeError(err, credential.role, credential.label, credential.expected)
			return fmt.Errorf("freeze %s: %w", credential.label, err)
		}
		if current != credential.expected {
			return &acpWorkspaceCredentialBlockedError{
				role: credential.role, label: credential.label, expectedResourceVersion: credential.expected,
				code: workspacecredential.CodeAuthorityUnverified,
			}
		}
	}
	return nil
}

func promptAttemptCredentialBinding(attempt *store.PromptAttempt, role store.PromptCredentialRole) *store.PromptCredentialBinding {
	if attempt == nil {
		return nil
	}
	for i := range attempt.CredentialBindings {
		if attempt.CredentialBindings[i].Role == role {
			return &attempt.CredentialBindings[i]
		}
	}
	return nil
}

func (d *ACPDispatcher) verifyFrozenWorkspaceCredential(
	ctx context.Context,
	task *corev1alpha1.Task,
	reference *corev1alpha1.WorkspaceCredentialReference,
	binding store.PromptCredentialBinding,
	label string,
) error {
	blocked := func(code string) error {
		return &acpWorkspaceCredentialBlockedError{
			role: binding.Role, label: label, expectedResourceVersion: binding.ResourceVersion, code: code,
		}
	}
	if reference == nil || strings.TrimSpace(reference.Name) != binding.SecretName ||
		effectiveACPWorkspaceCredentialKey(reference) != binding.SecretKey || binding.Namespace != task.Namespace {
		return blocked(workspacecredential.CodeSecretReplaced)
	}
	secret := &corev1.Secret{}
	if err := uncachedReader(d.APIReader, d.Client).Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: binding.SecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return blocked(workspacecredential.CodeSecretMissing)
		}
		return fmt.Errorf("read frozen %s: %w", label, err)
	}
	if !validACPWorkspaceCredentialValue(secret.Data, binding.SecretKey) {
		return blocked(workspacecredential.CodeSecretMissing)
	}
	code := workspacecredential.Verify(
		frozenWorkspaceCredential(binding), secret, d.WorkspaceCredentialFingerprintKey,
		binding.Role != store.PromptCredentialCommitSign,
	)
	if code != "" {
		return blocked(code)
	}
	return nil
}

func frozenWorkspaceCredential(binding store.PromptCredentialBinding) workspacecredential.Frozen {
	return workspacecredential.Frozen{
		Scheme: string(binding.Scheme), Namespace: binding.Namespace, SecretUID: binding.SecretUID,
		SecretKey: binding.SecretKey, ResourceVersion: binding.ResourceVersion,
		Fingerprint: binding.MaterialFingerprint, Authority: binding.Authority,
	}
}

func effectiveACPWorkspaceCredentialKey(reference *corev1alpha1.WorkspaceCredentialReference) string {
	if reference == nil || strings.TrimSpace(reference.Key) == "" {
		return defaultACPWorkspaceCredentialKey
	}
	return strings.TrimSpace(reference.Key)
}

func validACPWorkspaceCredentialValue(data map[string][]byte, key string) bool {
	value, ok := data[key]
	return ok && len(bytes.TrimSpace(value)) > 0 && len(value) <= maxACPWorkspaceCredentialBytes && !bytes.ContainsAny(value, "\x00")
}

func (d *ACPDispatcher) workspaceCredentialResourceVersion(
	ctx context.Context,
	task *corev1alpha1.Task,
	reference *corev1alpha1.WorkspaceCredentialReference,
) (string, error) {
	if reference == nil || strings.TrimSpace(reference.Name) == "" {
		return "", nil
	}
	reader := client.Reader(d.Client)
	if d.APIReader != nil {
		reader = d.APIReader
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: strings.TrimSpace(reference.Name)}, secret); err != nil {
		return "", err
	}
	key := effectiveACPWorkspaceCredentialKey(reference)
	if !validACPWorkspaceCredentialValue(secret.Data, key) {
		return "", fmt.Errorf("secret key %q is missing or invalid", key)
	}
	if strings.TrimSpace(secret.ResourceVersion) == "" {
		return "", fmt.Errorf("secret resourceVersion is unavailable")
	}
	return secret.ResourceVersion, nil
}

type acpCredentialVersions struct {
	SourceRead  string
	TargetRead  string
	TargetWrite string
	Forge       string
	CommitSign  string
}

func resolvePromptCredentialBindings(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
	fingerprintKey []byte,
) ([]store.PromptCredentialBinding, acpCredentialVersions, error) {
	if reader == nil || task == nil || task.Spec.Workspace == nil {
		return nil, acpCredentialVersions{}, nil
	}
	type requestedBinding struct {
		role      store.PromptCredentialRole
		reference *corev1alpha1.WorkspaceCredentialReference
		set       func(*acpCredentialVersions, string)
	}
	workspace := task.Spec.Workspace
	requests := []requestedBinding{
		{store.PromptCredentialSourceRead, workspace.ReadCredentialRef, func(v *acpCredentialVersions, value string) { v.SourceRead = value }},
		{store.PromptCredentialTargetRead, workspace.PublicationReadCredentialRef, func(v *acpCredentialVersions, value string) { v.TargetRead = value }},
		{store.PromptCredentialTargetWrite, workspace.PublicationCredentialRef, func(v *acpCredentialVersions, value string) { v.TargetWrite = value }},
		{store.PromptCredentialForge, workspace.ForgeCredentialRef, func(v *acpCredentialVersions, value string) { v.Forge = value }},
		{store.PromptCredentialCommitSign, workspace.CommitSigningCredentialRef, func(v *acpCredentialVersions, value string) { v.CommitSign = value }},
	}
	bindings := make([]store.PromptCredentialBinding, 0, len(requests))
	versions := acpCredentialVersions{}
	for _, requested := range requests {
		if requested.reference == nil || strings.TrimSpace(requested.reference.Name) == "" {
			continue
		}
		secret := &corev1.Secret{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: strings.TrimSpace(requested.reference.Name)}, secret); err != nil {
			return nil, acpCredentialVersions{}, err
		}
		key := effectiveACPWorkspaceCredentialKey(requested.reference)
		if !validACPWorkspaceCredentialValue(secret.Data, key) {
			return nil, acpCredentialVersions{}, fmt.Errorf("secret key %q is missing or invalid", key)
		}
		frozen := workspacecredential.Freeze(fingerprintKey, secret, task.Namespace, key)
		binding := store.PromptCredentialBinding{
			Role: requested.role, Namespace: task.Namespace, SecretName: secret.Name, SecretKey: key,
			SecretUID: string(secret.UID), ResourceVersion: secret.ResourceVersion,
			Scheme:              store.PromptCredentialBindingSchemeV1,
			MaterialFingerprint: frozen.Fingerprint, Authority: frozen.Authority,
		}
		if err := binding.Validate(); err != nil {
			return nil, acpCredentialVersions{}, err
		}
		bindings = append(bindings, binding)
		requested.set(&versions, secret.ResourceVersion)
	}
	return bindings, versions, nil
}

func persistedPromptCredentialBindings(
	ctx context.Context,
	attempts store.PromptAttemptStore,
	attemptID string,
	resolved []store.PromptCredentialBinding,
	versions acpCredentialVersions,
) ([]store.PromptCredentialBinding, acpCredentialVersions, error) {
	existing, err := attempts.GetPromptAttempt(ctx, attemptID)
	if errors.Is(err, store.ErrNotFound) {
		return resolved, versions, nil
	}
	if err != nil {
		return nil, acpCredentialVersions{}, fmt.Errorf("read persisted ACP prompt attempt credential bindings: %w", err)
	}
	if !samePromptCredentialIdentities(existing.CredentialBindings, resolved) {
		return resolved, versions, nil
	}
	persisted := acpCredentialVersions{}
	for _, binding := range existing.CredentialBindings {
		switch binding.Role {
		case store.PromptCredentialSourceRead:
			persisted.SourceRead = binding.ResourceVersion
		case store.PromptCredentialTargetRead:
			persisted.TargetRead = binding.ResourceVersion
		case store.PromptCredentialTargetWrite:
			persisted.TargetWrite = binding.ResourceVersion
		case store.PromptCredentialForge:
			persisted.Forge = binding.ResourceVersion
		case store.PromptCredentialCommitSign:
			persisted.CommitSign = binding.ResourceVersion
		}
	}
	return existing.CredentialBindings, persisted, nil
}

func samePromptCredentialIdentities(persisted, resolved []store.PromptCredentialBinding) bool {
	if len(persisted) == 0 || len(persisted) != len(resolved) {
		return false
	}
	for _, binding := range persisted {
		match := promptAttemptCredentialBinding(&store.PromptAttempt{CredentialBindings: resolved}, binding.Role)
		if match == nil || match.Namespace != binding.Namespace || match.SecretName != binding.SecretName ||
			match.SecretKey != binding.SecretKey || match.SecretUID != binding.SecretUID {
			return false
		}
	}
	return true
}
