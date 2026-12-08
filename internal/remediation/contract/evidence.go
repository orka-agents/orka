package contract

import "encoding/json"

type EvidenceScope string

const (
	SourceHarness      EvidenceScope = "source-harness"
	ApplicationRuntime EvidenceScope = "application-runtime"

	EvidenceScopeKey = "orka.remediation.evidence-scope"
)

func (scope EvidenceScope) Valid() bool {
	return scope == SourceHarness || scope == ApplicationRuntime
}

func (scope *EvidenceScope) UnmarshalJSON(content []byte) error {
	var value *string
	if json.Unmarshal(content, &value) != nil || value == nil || !EvidenceScope(*value).Valid() {
		return ErrInvalid
	}
	*scope = EvidenceScope(*value)
	return nil
}

func RequireEvidenceScope(required, supported EvidenceScope) error {
	if required == "" {
		required = SourceHarness
	}
	if !required.Valid() {
		return ErrInvalid
	}
	if !supported.Valid() || required != supported {
		return ErrEvidenceScopeUnsupported
	}
	return nil
}

type EvidenceScopedBackend interface {
	ExecutionBackend
	EvidenceScope() EvidenceScope
}
