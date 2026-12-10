package patchverification

import (
	"fmt"
)

const (
	KubernetesPolicyVersion = "kubernetes-v4-cgroup-pids"
	ValidationTaskPrefix    = "patchverification.orka.ai/"
	ValidationRequestKey    = ValidationTaskPrefix + "request"
	ValidationSideKey       = ValidationTaskPrefix + "side"
	ValidationManifestKey   = ValidationTaskPrefix + "manifest"
	ValidationBackendKey    = ValidationTaskPrefix + "backend"
	KubernetesBackend       = "kubernetes"
	PodProtocolVersion      = 2
	MaxPodInputBytes        = 512 << 10
	MaxPodReportBytes       = 4 << 20
)

type PodInput struct {
	Version      int      `json:"version"`
	Manifest     Manifest `json:"manifest"`
	Binding      Binding  `json:"binding"`
	Side         string   `json:"side"`
	CheckID      string   `json:"checkID"`
	Archive      []byte   `json:"archive"`
	FullCheckout bool     `json:"fullCheckout,omitempty"`
	CanaryHost   string   `json:"canaryHost,omitempty"`
	CanaryPort   int      `json:"canaryPort,omitempty"`
}

type PodReport struct {
	Version       int                 `json:"version"`
	TaskUID       string              `json:"taskUID"`
	PodUID        string              `json:"podUID"`
	Evidence      ExecutionEvidence   `json:"evidence"`
	CheckEvidence []ExecutionEvidence `json:"checkEvidence,omitempty"`
}

type SideCheckoutInput struct {
	Version             int                        `json:"version"`
	TaskUID             string                     `json:"taskUID"`
	Side                string                     `json:"side"`
	Repository          string                     `json:"repository"`
	OriginalCommit      string                     `json:"originalCommit"`
	OriginalTree        string                     `json:"originalTree"`
	ExpectedTree        string                     `json:"expectedTree"`
	ExpectedMetadata    ApplicationArchiveMetadata `json:"expectedMetadata"`
	ExpectedDeltaDigest string                     `json:"expectedDeltaDigest,omitempty"`
}

func ValidateSideCheckoutInput(input SideCheckoutInput) error {
	if input.Version != PodProtocolVersion || !identifierPattern.MatchString(input.TaskUID) ||
		(input.Side != Original && input.Side != Patched) ||
		!publicRepositoryPattern.MatchString(input.Repository) ||
		!sourceValidCommit(input.OriginalCommit) || !sourceValidCommit(input.OriginalTree) ||
		!sourceValidCommit(input.ExpectedTree) ||
		len(input.OriginalCommit) != len(input.OriginalTree) ||
		len(input.OriginalTree) != len(input.ExpectedTree) ||
		!validFullCheckoutArchiveMetadata(input.ExpectedMetadata) {
		return fmt.Errorf("invalid side checkout input")
	}
	if input.Side == Original {
		if input.ExpectedTree != input.OriginalTree || input.ExpectedDeltaDigest != "" {
			return fmt.Errorf("original side checkout cannot apply a delta")
		}
		return nil
	}
	if !sha256Pattern.MatchString(input.ExpectedDeltaDigest) {
		return fmt.Errorf("patched side checkout requires an exact workspace delta digest")
	}
	return nil
}

func ContainsCredentialMaterial(content []byte) bool {
	return sourceCredentials.Match(content)
}

func KubernetesSeccompProfile(platform, profile string) ([]byte, error) {
	return workerSeccomp(platform, profile)
}

func ValidatePodSideInput(input PodInput) ([]Check, SourceIdentity, ApplicationArchiveMetadata, error) {
	if !input.FullCheckout || input.Version != PodProtocolVersion || input.CheckID != SideDispatchCheckID ||
		len(input.Archive) != 0 || !IsFullCheckoutManifest(input.Manifest) ||
		ValidateManifest(input.Manifest) != nil || ValidateRunBinding(input.Manifest, input.Binding) != nil {
		return nil, SourceIdentity{}, ApplicationArchiveMetadata{}, fmt.Errorf("invalid full-checkout pod protocol or binding")
	}
	if input.Manifest.Environment.Dependencies["orka.kubernetes.policy"] != KubernetesPolicyVersion {
		return nil, SourceIdentity{}, ApplicationArchiveMetadata{}, fmt.Errorf("unsupported kubernetes validation policy")
	}
	if input.Side == Original {
		return input.Manifest.Checks, input.Manifest.Sources.Original, input.Manifest.ApplicationSourceMetadata.Original, nil
	}
	if input.Side == Patched && input.Manifest.Action != ValidateReport && input.Manifest.ApplicationSourceMetadata.Patched != nil {
		return input.Manifest.Checks, input.Manifest.Sources.Patched, *input.Manifest.ApplicationSourceMetadata.Patched, nil
	}
	return nil, SourceIdentity{}, ApplicationArchiveMetadata{}, fmt.Errorf("invalid validation source side")
}

func ValidatePodInput(input PodInput) (Check, error) {
	if input.FullCheckout {
		return Check{}, fmt.Errorf("full-checkout pod input requires side validation")
	}
	if input.Version != PodProtocolVersion || ValidateManifest(input.Manifest) != nil ||
		ValidateRunBinding(input.Manifest, input.Binding) != nil {
		return Check{}, fmt.Errorf("invalid validation pod protocol or binding")
	}
	if input.Manifest.Environment.Dependencies["orka.kubernetes.policy"] != KubernetesPolicyVersion {
		return Check{}, fmt.Errorf("unsupported kubernetes validation policy")
	}
	source := input.Manifest.Sources.Original
	if input.Side == Patched && input.Manifest.Action != ValidateReport {
		source = input.Manifest.Sources.Patched
	} else if input.Side != Original {
		return Check{}, fmt.Errorf("invalid validation source side")
	}
	if len(input.Archive) > MaxProvenanceBytes || Digest(input.Archive) != source.ArchiveDigest {
		return Check{}, fmt.Errorf("validation source archive does not match its frozen identity")
	}
	for _, check := range input.Manifest.Checks {
		if check.ID == input.CheckID {
			return check, nil
		}
	}
	return Check{}, fmt.Errorf("validation pod does not name a frozen check")
}
