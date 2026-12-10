package storageconfig

import (
	"errors"
	"fmt"
	"time"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type SourceKind string

const (
	SourceFlags SourceKind = "Flags"
	SourceFile  SourceKind = "File"
)

const EmbeddedSQLiteBackend = "sqlite"

var Contracts = []string{storagev1.StateContract, storagev1.ArtifactsContract}

type Config struct {
	Source                SourceKind
	Path                  string
	Digest                string
	Bindings              map[string]Binding
	AllowPartialWire      bool
	AdapterConnectTimeout time.Duration
}

type Binding struct {
	Contract string `json:"contract"`
	Backend  string `json:"backend"`
	Source   Source `json:"source"`
}

type Source struct {
	EmbeddedSQLite *EmbeddedSQLiteSource `json:"embeddedSQLite,omitempty"`
	Adapter        *AdapterSource        `json:"adapter,omitempty"`
}

type EmbeddedSQLiteSource struct {
	Path string `json:"path"`
}

type AdapterSource struct {
	ServiceRef *ServiceRef `json:"serviceRef,omitempty"`
	URL        string      `json:"url,omitempty"`
	TLS        *TLSConfig  `json:"tls,omitempty"`
	ClientAuth *ClientAuth `json:"clientAuth,omitempty"`
}

type ServiceRef struct {
	Name string `json:"name"`
	Port int32  `json:"port"`
}

type TLSConfig struct {
	ServerName  string        `json:"serverName,omitempty"`
	CASecretRef *SecretKeyRef `json:"caSecretRef,omitempty"`
}

type ClientAuth struct {
	BearerTokenSecretRef *SecretKeyRef            `json:"bearerTokenSecretRef,omitempty"`
	ServiceAccountToken  *ServiceAccountTokenAuth `json:"serviceAccountToken,omitempty"`
}

type ServiceAccountTokenAuth struct {
	Audience          string `json:"audience"`
	ExpirationSeconds int64  `json:"expirationSeconds"`
	TokenPath         string `json:"tokenPath"`
}

const (
	DefaultServiceAccountTokenExpirationSeconds int64 = 3600
	MinServiceAccountTokenExpirationSeconds     int64 = 600
	MaxServiceAccountTokenExpirationSeconds     int64 = 1 << 32
	MaxServiceAccountTokenAudienceLength              = 253
	MaxServiceAccountTokenPathLength                  = 1024
)

func DefaultServiceAccountTokenAudience(adapter string) string {
	return "orka.ai/storage/" + adapter
}

type SecretKeyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type Reason string

const (
	ReasonInvalidConfiguration    Reason = "InvalidConfiguration"
	ReasonSecretNotFound          Reason = "SecretNotFound"
	ReasonSecretKeyMissing        Reason = "SecretKeyMissing"
	ReasonInvalidSecret           Reason = "InvalidSecret"
	ReasonSecretUnavailable       Reason = "SecretUnavailable"
	ReasonSplitBindingUnsupported Reason = "SplitBindingUnsupported"
	ReasonAdapterUnavailable      Reason = "AdapterUnavailable"
	ReasonAdapterTLSFailed        Reason = "AdapterTLSFailed"
	ReasonAdapterAuthRefused      Reason = "AdapterAuthRefused"
	ReasonAdapterIncompatible     Reason = "AdapterIncompatible"
	ReasonAdapterContractMissing  Reason = "AdapterContractMissing"
	ReasonAdapterWireIncomplete   Reason = "AdapterWireIncomplete"
)

type Error struct {
	Reason   Reason
	Contract string
	Backend  string
	Err      error
}

func (e *Error) Error() string {
	switch {
	case e.Contract != "" && e.Backend != "":
		return fmt.Sprintf("%s: %s backend %q: %v", e.Reason, e.Contract, e.Backend, e.Err)
	case e.Backend != "":
		return fmt.Sprintf("%s: backend %q: %v", e.Reason, e.Backend, e.Err)
	default:
		return fmt.Sprintf("%s: %v", e.Reason, e.Err)
	}
}

func (e *Error) Unwrap() error { return e.Err }

func ReasonOf(err error) (Reason, bool) {
	if configErr, ok := errors.AsType[*Error](err); ok {
		return configErr.Reason, true
	}
	return "", false
}

func invalidf(format string, args ...any) error {
	return &Error{Reason: ReasonInvalidConfiguration, Err: fmt.Errorf(format, args...)}
}

type Plan struct {
	SQLitePath string
	Adapter    *AdapterPlan
}

type AdapterPlan struct {
	Name   string
	Source *AdapterSource
}

func (c *Config) Plan() (Plan, error) {
	var first Binding
	for index, contract := range Contracts {
		binding, ok := c.Bindings[contract]
		if !ok {
			return Plan{}, invalidf("contract %s is not bound", contract)
		}
		if (binding.Source.Adapter == nil) == (binding.Source.EmbeddedSQLite == nil) {
			return Plan{}, invalidf("contract %s must have exactly one source", contract)
		}
		if index == 0 {
			first = binding
			continue
		}
		if binding.Backend != first.Backend {
			return Plan{}, &Error{
				Reason:   ReasonSplitBindingUnsupported,
				Contract: contract,
				Backend:  binding.Backend,
				Err: fmt.Errorf("%s is bound to %q, but %s is bound to %q; bind both contracts to the same backend",
					contract, binding.Backend, first.Contract, first.Backend),
			}
		}
		if binding.Source.EmbeddedSQLite != nil && binding.Source.EmbeddedSQLite.Path != first.Source.EmbeddedSQLite.Path {
			return Plan{}, invalidf("contracts are bound to different SQLite paths")
		}
	}
	if first.Source.Adapter != nil {
		return Plan{Adapter: &AdapterPlan{Name: first.Backend, Source: cloneAdapter(first.Source.Adapter)}}, nil
	}
	return Plan{SQLitePath: first.Source.EmbeddedSQLite.Path}, nil
}
