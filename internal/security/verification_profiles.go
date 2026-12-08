package security

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	distributionref "github.com/distribution/reference"
)

const (
	VerificationProfileGoV1        = "go-v1"
	VerificationProfileGoEnvtestV1 = "go-envtest-v1"
	VerificationProfileRustV1      = "rust-v1"

	VerificationProfileCatalogEnvVar = "ORKA_VERIFICATION_PROFILE_CATALOG"
	maxVerificationProfileNameLength = 128
	defaultVerificationPlatform      = "linux/amd64"
	verificationCapabilityOffline    = "offline"
	verificationLanguageRust         = "rust"
)

var verificationProfileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

type VerificationProfile struct {
	Name                string   `json:"name"`
	Language            string   `json:"language"`
	Harness             string   `json:"harness"`
	Backend             string   `json:"backend"`
	Image               string   `json:"image"`
	Command             string   `json:"command"`
	Platform            string   `json:"platform,omitempty"`
	SupportsCGO         bool     `json:"supportsCgo,omitempty"`
	RequiresOfflineDeps bool     `json:"requiresOfflineDeps,omitempty"`
	Capabilities        []string `json:"capabilities,omitempty"`
}

type VerificationProfileCatalog struct {
	profiles map[string]VerificationProfile
}

type VerificationProfileDetection struct {
	Profile         string   `json:"profile,omitempty"`
	MatchedRoots    []string `json:"matchedRoots,omitempty"`
	MatchedManifest []string `json:"matchedManifests,omitempty"`
	Ambiguous       bool     `json:"ambiguous,omitempty"`
	Reason          string   `json:"reason,omitempty"`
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

func (c *VerificationProfileCatalog) Names() []string {
	if c == nil || len(c.profiles) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.profiles))
	for name := range c.profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (c *VerificationProfileCatalog) CapabilitiesSummary(name string) string {
	profile, ok := c.Lookup(name)
	if !ok {
		return ""
	}
	parts := []string{
		fmt.Sprintf("profile=%s", profile.Name),
		fmt.Sprintf("language=%s", profile.Language),
		fmt.Sprintf("harness=%s", profile.Harness),
		fmt.Sprintf("backend=%s", profile.Backend),
	}
	if profile.SupportsCGO {
		parts = append(parts, "cgo=true")
	}
	if profile.RequiresOfflineDeps {
		parts = append(parts, "offline_deps=required")
	}
	if len(profile.Capabilities) > 0 {
		parts = append(parts, "capabilities="+strings.Join(profile.Capabilities, ","))
	}
	return strings.Join(parts, " ")
}

func BuiltinVerificationProfileTemplate(name, image string) (VerificationProfile, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case VerificationProfileGoV1:
		return normalizeVerificationProfile(VerificationProfile{
			Name:                VerificationProfileGoV1,
			Language:            "go",
			Harness:             PoCHarnessGoTest,
			Backend:             VerificationBackendConfinedK8sJob,
			Image:               image,
			Command:             "go test -json -mod=vendor ./...",
			Platform:            defaultVerificationPlatform,
			SupportsCGO:         true,
			RequiresOfflineDeps: true,
			Capabilities:        []string{verificationCapabilityOffline, "go-test-json", "cgo", "race"},
		})
	case VerificationProfileGoEnvtestV1:
		return normalizeVerificationProfile(VerificationProfile{
			Name:                VerificationProfileGoEnvtestV1,
			Language:            "go",
			Harness:             PoCHarnessGoTest,
			Backend:             VerificationBackendEnvtestK8sJob,
			Image:               image,
			Command:             "go test -json -mod=vendor ./...",
			Platform:            defaultVerificationPlatform,
			SupportsCGO:         true,
			RequiresOfflineDeps: true,
			Capabilities:        []string{verificationCapabilityOffline, "go-test-json", "cgo", "race", "envtest", "k8s-apiserver", "etcd"},
		})
	case VerificationProfileRustV1:
		return normalizeVerificationProfile(VerificationProfile{
			Name:                VerificationProfileRustV1,
			Language:            verificationLanguageRust,
			Harness:             PoCHarnessCargoTest,
			Backend:             VerificationBackendConfinedK8sJob,
			Image:               image,
			Command:             "cargo test --offline",
			Platform:            defaultVerificationPlatform,
			SupportsCGO:         true,
			RequiresOfflineDeps: true,
			Capabilities:        []string{verificationCapabilityOffline, "cargo-test", "c-toolchain"},
		})
	default:
		return VerificationProfile{}, fmt.Errorf("unsupported built-in verification profile %q", name)
	}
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
	if inferred := inferVerificationHarnessesFromCommand(entry.Command); len(inferred) > 1 || (len(inferred) == 1 && inferred[0] != entry.Harness) {
		return VerificationProfile{}, fmt.Errorf("verification profile %q harness %q does not match detected command harness %q", entry.Name, entry.Harness, strings.Join(inferred, ","))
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

func DetectVerificationProfileInSubPath(repoRoot, subPath string) (VerificationProfileDetection, error) {
	targetRoot := filepath.Clean(repoRoot)
	if trimmedSub := strings.Trim(strings.TrimSpace(subPath), "/"); trimmedSub != "" {
		if !SafeRepoPath(trimmedSub) {
			return VerificationProfileDetection{}, fmt.Errorf("invalid subPath %q", subPath)
		}
		targetRoot = filepath.Join(targetRoot, filepath.FromSlash(trimmedSub))
	}
	info, err := os.Stat(targetRoot)
	if err != nil {
		return VerificationProfileDetection{}, err
	}
	if !info.IsDir() {
		return VerificationProfileDetection{}, fmt.Errorf("target path %q is not a directory", targetRoot)
	}

	var matchedRoots []string
	var matchedManifests []string
	matchedProfiles := map[string]struct{}{}

	walkErr := filepath.WalkDir(targetRoot, func(current string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if current == targetRoot {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules" || name == "target" {
				return filepath.SkipDir
			}
			return nil
		}
		profile, ok := verificationProfileForManifestFile(d.Name())
		if !ok {
			return nil
		}
		rel, relErr := filepath.Rel(targetRoot, current)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		rootDir := path.Dir(relSlash)
		matchedRoots = append(matchedRoots, rootDir)
		matchedManifests = append(matchedManifests, relSlash)
		matchedProfiles[profile] = struct{}{}
		return nil
	})
	if walkErr != nil {
		return VerificationProfileDetection{}, walkErr
	}

	slices.Sort(matchedManifests)
	matchedRoots = uniqueSortedStrings(matchedRoots)

	if len(matchedProfiles) == 0 {
		return VerificationProfileDetection{
			Reason: "no supported project manifest detected within target subPath",
		}, nil
	}
	if len(matchedProfiles) > 1 || len(matchedRoots) > 1 {
		return VerificationProfileDetection{
			MatchedRoots:    matchedRoots,
			MatchedManifest: matchedManifests,
			Ambiguous:       true,
			Reason:          fmt.Sprintf("ambiguous project roots/manifests detected (%s); specify spec.patchVerification.profile explicitly", strings.Join(matchedManifests, ", ")),
		}, nil
	}
	for profile := range matchedProfiles {
		return VerificationProfileDetection{
			Profile:         profile,
			MatchedRoots:    matchedRoots,
			MatchedManifest: matchedManifests,
		}, nil
	}
	return VerificationProfileDetection{}, nil
}

func verificationProfileForManifestFile(filename string) (string, bool) {
	switch filename {
	case "go.mod":
		return VerificationProfileGoV1, true
	case "Cargo.toml":
		return VerificationProfileRustV1, true
	default:
		return "", false
	}
}

func uniqueSortedStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	copied := slices.Clone(values)
	slices.Sort(copied)
	return slices.Compact(copied)
}
