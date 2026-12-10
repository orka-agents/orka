package contract

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	pv "github.com/orka-agents/orka/internal/patchverification"
)

var toolProfileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func ValidToolProfileName(name string) bool {
	return toolProfileNamePattern.MatchString(name)
}

type ToolProfileBackend interface {
	SupportsToolProfile(string) bool
}

type Mode string

const (
	Generate Mode = "generate"
	Validate Mode = "validate"
	Verify   Mode = "verify"
)

type Request struct {
	RequestID             string          `json:"requestID"`
	Mode                  Mode            `json:"mode"`
	Report                json.RawMessage `json:"report"`
	Repository            string          `json:"repository"`
	Ref                   string          `json:"ref"`
	Patch                 string          `json:"patch,omitempty"`
	Checks                *Checks         `json:"checks,omitempty"`
	ToolProfile           string          `json:"toolProfile,omitempty"`
	RequiredEvidenceScope EvidenceScope   `json:"requiredEvidenceScope,omitempty"`
}

type Status struct {
	ID            string        `json:"id"`
	Namespace     string        `json:"namespace"`
	TaskName      string        `json:"taskName,omitempty"`
	TaskUID       string        `json:"taskUID,omitempty"`
	Phase         string        `json:"phase"`
	Stage         string        `json:"stage"`
	Outcome       string        `json:"outcome,omitempty"`
	Reason        string        `json:"reason,omitempty"`
	PatchReady    bool          `json:"patchReady"`
	EvidenceScope EvidenceScope `json:"evidenceScope,omitempty"`
}

type Source struct {
	Repository   string   `json:"repository"`
	Commit       string   `json:"commit"`
	Tree         string   `json:"tree"`
	Paths        []string `json:"paths,omitempty"`
	FullCheckout bool     `json:"fullCheckout,omitempty"`
}

type Checks struct {
	Scope               []string                    `json:"scope"`
	Gaps                []string                    `json:"gaps,omitempty"`
	Requirements        []pv.EnvironmentRequirement `json:"requirements,omitempty"`
	BuildCommand        []string                    `json:"buildCommand,omitempty"`
	BuildTimeoutSeconds int                         `json:"buildTimeoutSeconds,omitempty"`
	Files               []pv.FrozenFile             `json:"files"`
	Checks              []pv.Check                  `json:"checks"`
	Services            []pv.Service                `json:"services,omitempty"`
}

type ExecutionRequest struct {
	ID                string                         `json:"id"`
	Namespace         string                         `json:"namespace"`
	ParentTaskName    string                         `json:"parentTaskName"`
	ParentTaskUID     string                         `json:"parentTaskUID"`
	Action            pv.Action                      `json:"action"`
	Problem           string                         `json:"problem"`
	Source            Source                         `json:"source"`
	Checks            Checks                         `json:"checks"`
	Patch             string                         `json:"patch,omitempty"`
	DeclaredChanges   []pv.DeclaredChange            `json:"declaredChanges,omitempty"`
	EarlierValidation *pv.EarlierValidationReference `json:"earlierValidation,omitempty"`
	ToolProfile       string                         `json:"toolProfile,omitempty"`
	EvidenceScope     EvidenceScope                  `json:"evidenceScope,omitempty"`
	Deadline          *time.Time                     `json:"deadline,omitempty"`
}

type ExecutionReceipt struct {
	Namespace   string `json:"namespace"`
	TaskName    string `json:"taskName"`
	TaskUID     string `json:"taskUID"`
	InputDigest string `json:"inputDigest"`
}

type ExecutionRecovery struct {
	Receipt *ExecutionReceipt
	Settled bool
}

type ExecutionBackend interface {
	ConfigurationDigest() string
	RequestDigest(ExecutionRequest) (string, error)
	Start(context.Context, ExecutionRequest, func(ExecutionReceipt) error) (*pv.Record, error)
	Recover(context.Context, ExecutionRequest) (ExecutionRecovery, error)
	Resume(context.Context, ExecutionRequest, ExecutionReceipt) (*pv.Record, error)
	Cancel(context.Context, ExecutionReceipt) error
}

type Service interface {
	Submit(context.Context, string, string, Request) (*Status, error)
	Get(context.Context, string, string) (*Status, error)
	Cancel(context.Context, string, string) (*Status, error)
	Patch(context.Context, string, string) ([]byte, error)
}
