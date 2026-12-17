package controller

import (
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

type acpWorkspaceCredentialBlockedError struct {
	role                    store.PromptCredentialRole
	label                   string
	expectedResourceVersion string
	code                    string
}

func (e *acpWorkspaceCredentialBlockedError) Error() string {
	if e == nil {
		return "frozen workspace credential changed or became unavailable after queue"
	}
	if e.code == "" {
		return fmt.Sprintf("frozen %s changed or became unavailable after queue", e.label)
	}
	return fmt.Sprintf("frozen %s changed or became unavailable after queue: %s", e.label, e.code)
}

func acpCredentialBlockedTaskMessage(blocked *acpWorkspaceCredentialBlockedError) string {
	if blocked == nil || blocked.code == "" {
		return acpCredentialBlockedMessage
	}
	return acpCredentialBlockedMessage + ": " + blocked.code
}

func asACPWorkspaceCredentialBlockedError(err error) (*acpWorkspaceCredentialBlockedError, bool) {
	var blocked *acpWorkspaceCredentialBlockedError
	if !errors.As(err, &blocked) {
		return nil, false
	}
	return blocked, true
}

func classifyACPWorkspaceCredentialFreezeError(
	err error,
	role store.PromptCredentialRole,
	label, expectedResourceVersion string,
) error {
	var validationErr *acpWorkspaceCredentialValidationError
	if frozenWorkspaceCredentialUnavailable(err) || expectedResourceVersion != "" && errors.As(err, &validationErr) {
		return &acpWorkspaceCredentialBlockedError{
			role: role, label: label, expectedResourceVersion: expectedResourceVersion,
			code: workspacecredential.CodeSecretMissing,
		}
	}
	return err
}

func frozenWorkspaceCredentialUnavailable(err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "credential Secret key ") ||
		(strings.HasPrefix(message, "secret key ") && strings.HasSuffix(message, " is missing or invalid")) ||
		strings.Contains(message, "credential Secret resourceVersion is unavailable")
}

func promptAttemptFreezesCredential(
	attempt *store.PromptAttempt,
	blocked *acpWorkspaceCredentialBlockedError,
) bool {
	if attempt == nil || blocked == nil {
		return false
	}
	for _, binding := range attempt.CredentialBindings {
		if binding.Role != blocked.role {
			continue
		}
		return blocked.expectedResourceVersion != "" && binding.ResourceVersion == blocked.expectedResourceVersion
	}
	return blocked.expectedResourceVersion == ""
}
