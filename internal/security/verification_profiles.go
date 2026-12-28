package security

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	distributionref "github.com/distribution/reference"
)

const (
	VerificationProfileCatalogEnvVar = "ORKA_VERIFICATION_PROFILE_CATALOG"
	maxVerificationProfileNameLength = 128
	defaultVerificationPlatform      = "linux/amd64"
)

var verificationProfileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

type VerificationProfile struct {
	Name     string `json:"name"`
	Language string `json:"language"`
	Harness  string `json:"harness"`
	Backend  string `json:"backend"`
	Image    string `json:"image"`
	Command  string `json:"command"`
	Platform string `json:"platform,omitempty"`
}

type VerificationProfileCatalog struct {
	profiles map[string]VerificationProfile
}

func NewVerificationProfileCatalog(entries []VerificationProfile) (*VerificationProfileCatalog, error) {
	profiles := make(map[string]VerificationProfile, len(entries))
	for _, entry := range entries {
		normalized, err := normalizeVerificationProfile(entry)
		if err != nil {
			return nil, err
		}
		if _, dup := profiles[normalized.Name]; dup {
			return nil, fmt.Errorf("duplicate verification profile %q", normalized.Name)
		}
		profiles[normalized.Name] = normalized
	}
	return &VerificationProfileCatalog{profiles: profiles}, nil
}

func DefaultVerificationProfileCatalogFromEnv() (*VerificationProfileCatalog, error) {
	raw := strings.TrimSpace(os.Getenv(VerificationProfileCatalogEnvVar))
	if raw == "" {
		return &VerificationProfileCatalog{profiles: map[string]VerificationProfile{}}, nil
	}
	return ParseVerificationProfileCatalogJSON([]byte(raw))
}

func ParseVerificationProfileCatalogJSON(data []byte) (*VerificationProfileCatalog, error) {
	var entries []VerificationProfile
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parse verification profile catalog: %w", err)
	}
	return NewVerificationProfileCatalog(entries)
}

func (c *VerificationProfileCatalog) Lookup(name string) (VerificationProfile, bool) {
	if c == nil || len(c.profiles) == 0 {
		return VerificationProfile{}, false
	}
	p, ok := c.profiles[strings.ToLower(strings.TrimSpace(name))]
	return p, ok
}

func normalizeVerificationProfile(entry VerificationProfile) (VerificationProfile, error) {
	entry.Name = strings.ToLower(strings.TrimSpace(entry.Name))
	entry.Language = strings.ToLower(strings.TrimSpace(entry.Language))
	entry.Harness = strings.ToLower(strings.TrimSpace(entry.Harness))
	entry.Backend = strings.ToLower(strings.TrimSpace(entry.Backend))
	entry.Image = strings.TrimSpace(entry.Image)
	entry.Command = strings.TrimSpace(entry.Command)
	entry.Platform = strings.TrimSpace(entry.Platform)
	if entry.Name == "" {
		return VerificationProfile{}, fmt.Errorf("verification profile name is required")
	}
	if len(entry.Name) > maxVerificationProfileNameLength || !verificationProfileNamePattern.MatchString(entry.Name) {
		return VerificationProfile{}, fmt.Errorf("verification profile name %q must be 1-%d chars matching %s", entry.Name, maxVerificationProfileNameLength, verificationProfileNamePattern.String())
	}
	if entry.Language == "" {
		return VerificationProfile{}, fmt.Errorf("verification profile %q language is required", entry.Name)
	}
	if entry.Harness == "" {
		return VerificationProfile{}, fmt.Errorf("verification profile %q harness is required", entry.Name)
	}
	if !ValidPoCHarness(entry.Harness) {
		return VerificationProfile{}, fmt.Errorf("verification profile %q harness %q is not supported", entry.Name, entry.Harness)
	}
	if entry.Backend == "" {
		entry.Backend = VerificationBackendConfinedK8sJob
	}
	if !isSupportedVerificationBackend(entry.Backend) {
		return VerificationProfile{}, fmt.Errorf("verification profile %q backend %q is not supported", entry.Name, entry.Backend)
	}
	if !isDigestPinnedOCIImage(entry.Image) {
		return VerificationProfile{}, fmt.Errorf("verification profile %q image must be a digest-pinned OCI reference", entry.Name)
	}
	if entry.Command == "" {
		return VerificationProfile{}, fmt.Errorf("verification profile %q command is required", entry.Name)
	}
	direct := directTestHarness(entry.Command)
	if direct == "" {
		direct = PoCHarnessShell
	}
	if entry.Harness != direct {
		return VerificationProfile{}, fmt.Errorf("verification profile %q harness %q does not match its command, which needs harness %q; use %q for scripts, several steps and wrappers such as make", entry.Name, entry.Harness, direct, PoCHarnessShell)
	}
	if entry.Platform == "" {
		entry.Platform = defaultVerificationPlatform
	}
	if _, _, err := ParseVerificationPlatform(entry.Platform); err != nil {
		return VerificationProfile{}, fmt.Errorf("verification profile %q platform %q is invalid: %w", entry.Name, entry.Platform, err)
	}
	return entry, nil
}

func isSupportedVerificationBackend(backend string) bool {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case VerificationBackendConfinedK8sJob, VerificationBackendEnvtestK8sJob:
		return true
	default:
		return false
	}
}

func ParseVerificationPlatform(platform string) (osName, arch string, err error) {
	trimmed := strings.TrimSpace(platform)
	if trimmed == "" {
		return "", "", nil
	}
	osName, arch, ok := strings.Cut(trimmed, "/")
	osName = strings.ToLower(strings.TrimSpace(osName))
	arch = strings.ToLower(strings.TrimSpace(arch))
	if !ok || osName == "" || arch == "" || strings.Contains(arch, "/") {
		return "", "", fmt.Errorf("expected os/arch format")
	}
	if osName != "linux" {
		return "", "", fmt.Errorf("unsupported verification platform OS %q", osName)
	}
	switch arch {
	case "amd64", "arm64":
		return osName, arch, nil
	default:
		return "", "", fmt.Errorf("unsupported verification platform architecture %q", arch)
	}
}

func isDigestPinnedOCIImage(image string) bool {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" || len(trimmed) > 2048 || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	prefix, digest, ok := strings.Cut(trimmed, "@sha256:")
	if !ok || strings.TrimSpace(prefix) == "" || len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	named, err := distributionref.ParseNormalizedNamed(trimmed)
	if err != nil {
		return false
	}
	_, isCanonical := named.(distributionref.Canonical)
	return isCanonical
}
