package controller

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	defaultACPWorkspaceCredentialKey = "token"
	maxACPWorkspaceCredentialBytes   = 32 << 10
)

type acpWorkspaceCredentialValidationError struct{ err error }

func (e *acpWorkspaceCredentialValidationError) Error() string { return e.err.Error() }

func (e *acpWorkspaceCredentialValidationError) Unwrap() error { return e.err }

func workspaceCredentialValidationError(err error) error {
	return &acpWorkspaceCredentialValidationError{err: err}
}

func (d *ACPDispatcher) freezeWorkspaceCredentialVersions(ctx context.Context, task *corev1alpha1.Task) error {
	if task == nil || task.Status.Execution == nil || task.Spec.Workspace == nil {
		return nil
	}
	workspace := task.Spec.Workspace
	execution := task.Status.Execution
	readVersion, err := d.workspaceCredentialResourceVersion(ctx, task, workspace.ReadCredentialRef)
	if err != nil {
		err = classifyACPWorkspaceCredentialFreezeError(
			err, store.PromptCredentialSourceRead, "read workspace credential", execution.ReadCredentialResourceVersion,
		)
		return fmt.Errorf("freeze read workspace credential: %w", err)
	}
	publicationReadVersion, err := d.workspaceCredentialResourceVersion(ctx, task, workspace.PublicationReadCredentialRef)
	if err != nil {
		err = classifyACPWorkspaceCredentialFreezeError(
			err, store.PromptCredentialTargetRead, "publication read credential", execution.PublicationReadCredentialResourceVersion,
		)
		return fmt.Errorf("freeze publication read credential: %w", err)
	}
	publicationVersion, err := d.workspaceCredentialResourceVersion(ctx, task, workspace.PublicationCredentialRef)
	if err != nil {
		err = classifyACPWorkspaceCredentialFreezeError(
			err, store.PromptCredentialTargetWrite, "publication write credential", execution.PublicationCredentialResourceVersion,
		)
		return fmt.Errorf("freeze publication write credential: %w", err)
	}
	forgeVersion, err := d.workspaceCredentialResourceVersion(ctx, task, workspace.ForgeCredentialRef)
	if err != nil {
		err = classifyACPWorkspaceCredentialFreezeError(
			err, store.PromptCredentialForge, "forge credential", execution.ForgeCredentialResourceVersion,
		)
		return fmt.Errorf("freeze forge credential: %w", err)
	}
	commitSigningVersion, err := d.workspaceCredentialResourceVersion(ctx, task, workspace.CommitSigningCredentialRef)
	if err != nil {
		err = classifyACPWorkspaceCredentialFreezeError(
			err, store.PromptCredentialCommitSign, "commit signing credential", execution.CommitSigningCredentialResourceVersion,
		)
		return fmt.Errorf("freeze commit signing credential: %w", err)
	}
	type frozenCredentialVersion struct {
		role     store.PromptCredentialRole
		expected string
		current  string
	}
	for label, version := range map[string]frozenCredentialVersion{
		"read credential":              {store.PromptCredentialSourceRead, execution.ReadCredentialResourceVersion, readVersion},
		"publication read credential":  {store.PromptCredentialTargetRead, execution.PublicationReadCredentialResourceVersion, publicationReadVersion},
		"publication write credential": {store.PromptCredentialTargetWrite, execution.PublicationCredentialResourceVersion, publicationVersion},
		"forge credential":             {store.PromptCredentialForge, execution.ForgeCredentialResourceVersion, forgeVersion},
		"commit signing credential":    {store.PromptCredentialCommitSign, execution.CommitSigningCredentialResourceVersion, commitSigningVersion},
	} {
		if version.expected != version.current {
			return &acpWorkspaceCredentialBlockedError{
				role: version.role, label: label, expectedResourceVersion: version.expected,
			}
		}
	}
	if execution.ReadCredentialResourceVersion == readVersion &&
		execution.PublicationReadCredentialResourceVersion == publicationReadVersion &&
		execution.PublicationCredentialResourceVersion == publicationVersion &&
		execution.ForgeCredentialResourceVersion == forgeVersion &&
		execution.CommitSigningCredentialResourceVersion == commitSigningVersion {
		return nil
	}
	return d.patchExecution(ctx, task, func(status *corev1alpha1.TaskExecutionStatus) {
		if status.ReadCredentialResourceVersion == "" {
			status.ReadCredentialResourceVersion = readVersion
		}
		if status.PublicationReadCredentialResourceVersion == "" {
			status.PublicationReadCredentialResourceVersion = publicationReadVersion
		}
		if status.PublicationCredentialResourceVersion == "" {
			status.PublicationCredentialResourceVersion = publicationVersion
		}
		if status.ForgeCredentialResourceVersion == "" {
			status.ForgeCredentialResourceVersion = forgeVersion
		}
		if status.CommitSigningCredentialResourceVersion == "" {
			status.CommitSigningCredentialResourceVersion = commitSigningVersion
		}
	})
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
	key := strings.TrimSpace(reference.Key)
	if key == "" {
		key = defaultACPWorkspaceCredentialKey
	}
	if err := validateWorkspaceCredentialSecretType(reference, secret, key); err != nil {
		return "", err
	}
	value, ok := secret.Data[key]
	if !ok || len(bytes.TrimSpace(value)) == 0 || len(value) > maxACPWorkspaceCredentialBytes || bytes.ContainsAny(value, "\x00") {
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
) ([]store.PromptCredentialBinding, acpCredentialVersions, error) {
	if reader == nil || task == nil || task.Spec.Workspace == nil {
		return nil, acpCredentialVersions{}, nil
	}
	type requestedBinding struct {
		role       store.PromptCredentialRole
		reference  *corev1alpha1.WorkspaceCredentialReference
		defaultKey string
		set        func(*acpCredentialVersions, string)
	}
	workspace := task.Spec.Workspace
	requests := []requestedBinding{
		{store.PromptCredentialSourceRead, workspace.ReadCredentialRef, defaultACPWorkspaceCredentialKey, func(v *acpCredentialVersions, value string) { v.SourceRead = value }},
		{store.PromptCredentialTargetRead, workspace.PublicationReadCredentialRef, defaultACPWorkspaceCredentialKey, func(v *acpCredentialVersions, value string) { v.TargetRead = value }},
		{store.PromptCredentialTargetWrite, workspace.PublicationCredentialRef, defaultACPWorkspaceCredentialKey, func(v *acpCredentialVersions, value string) { v.TargetWrite = value }},
		{store.PromptCredentialForge, workspace.ForgeCredentialRef, defaultACPWorkspaceCredentialKey, func(v *acpCredentialVersions, value string) { v.Forge = value }},
		{store.PromptCredentialCommitSign, workspace.CommitSigningCredentialRef, defaultACPWorkspaceCredentialKey, func(v *acpCredentialVersions, value string) { v.CommitSign = value }},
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
		key := strings.TrimSpace(requested.reference.Key)
		if key == "" {
			key = requested.defaultKey
		}
		if err := validateWorkspaceCredentialSecretType(requested.reference, secret, key); err != nil {
			return nil, acpCredentialVersions{}, err
		}
		value, ok := secret.Data[key]
		if !ok || len(bytes.TrimSpace(value)) == 0 || len(value) > maxACPWorkspaceCredentialBytes || bytes.ContainsAny(value, "\x00") {
			return nil, acpCredentialVersions{}, fmt.Errorf("secret key %q is missing or invalid", key)
		}
		binding := store.PromptCredentialBinding{
			Role: requested.role, Namespace: task.Namespace, SecretName: secret.Name, SecretKey: key,
			SecretUID: string(secret.UID), ResourceVersion: secret.ResourceVersion,
		}
		if err := binding.Validate(); err != nil {
			return nil, acpCredentialVersions{}, err
		}
		bindings = append(bindings, binding)
		requested.set(&versions, secret.ResourceVersion)
	}
	return bindings, versions, nil
}

func validateWorkspaceCredentialSecretType(reference *corev1alpha1.WorkspaceCredentialReference, secret *corev1.Secret, key string) error {
	isAppSecret := secret != nil && secret.Type == corev1.SecretType(corev1alpha1.GitHubAppSecretType)
	if reference != nil && reference.Type == corev1alpha1.WorkspaceCredentialGitHubApp {
		if !isAppSecret {
			return workspaceCredentialValidationError(fmt.Errorf("secret %q must have type %q for GitHubApp credentials", secret.Name, corev1alpha1.GitHubAppSecretType))
		}
		appID := strings.TrimSpace(string(secret.Data[corev1alpha1.GitHubAppIDSecretKey]))
		if !isCanonicalGitHubAppID(appID) {
			return workspaceCredentialValidationError(fmt.Errorf("secret %q is missing a valid App ID or Client ID %q entry", secret.Name, corev1alpha1.GitHubAppIDSecretKey))
		}
		if err := validateGitHubAppRSAPrivateKey(secret.Data[key]); err != nil {
			return workspaceCredentialValidationError(fmt.Errorf("secret %q key %q is not a valid GitHub App RSA private key: %w", secret.Name, key, err))
		}
		return nil
	}
	if isAppSecret {
		return workspaceCredentialValidationError(fmt.Errorf("secret %q of type %q requires credential type GitHubApp", secret.Name, corev1alpha1.GitHubAppSecretType))
	}
	return nil
}

func isCanonicalGitHubAppID(id string) bool {
	if len(id) == 0 {
		return false
	}
	numeric := true
	for i := range len(id) {
		if id[i] < '0' || id[i] > '9' {
			numeric = false
			break
		}
	}
	if numeric {
		return len(id) <= 20 && id[0] != '0'
	}
	if len(id) < 4 || len(id) > 64 || !strings.HasPrefix(id, "Iv") {
		return false
	}
	for i := 2; i < len(id); i++ {
		character := id[i]
		if (character < '0' || character > '9') && (character < 'A' || character > 'Z') &&
			(character < 'a' || character > 'z') && character != '.' {
			return false
		}
	}
	return true
}

func validateGitHubAppRSAPrivateKey(data []byte) error {
	if len(data) == 0 || len(data) > maxACPWorkspaceCredentialBytes {
		return fmt.Errorf("private key is empty or exceeds maximum size")
	}
	block, _ := pem.Decode(bytes.TrimSpace(data))
	if block == nil {
		return fmt.Errorf("private key is not PEM")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		_, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		return err
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return err
		}
		if _, ok := key.(*rsa.PrivateKey); !ok {
			return fmt.Errorf("private key is not RSA")
		}
		return nil
	default:
		return fmt.Errorf("private key PEM type is unsupported")
	}
}
