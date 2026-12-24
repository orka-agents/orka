package security

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const (
	StageDependencyResolve  = "dependency-resolve"
	DependencyBundleVersion = "v2"

	DependencyEcosystemGoMod     = "gomod"
	DependencyEcosystemCargoHome = "cargohome"

	DependencyBundleMountPath = "/opt/orka-deps"

	schemeHTTP            = "http"
	schemeHTTPS           = "https"
	dependencyEnvOffValue = "off"
)

const (
	DependencyBundleRetentionDays = 14

	dependencyRetryFunction = "retry() { attempt=1; until \"$@\"; do if [ \"$attempt\" -ge 3 ]; then return 1; fi; sleep \"$((attempt * 10))\"; attempt=\"$((attempt + 1))\"; done; }"
)

var dependencyBundlePruneFunction = strings.Join([]string{
	"remove_tree() { chmod -R u+w \"$1\" 2>/dev/null || true; rm -rf \"$1\" || true; }",
	"prune_bundle() {",
	"  retired=\"$1.tmp.retired-$$\"",
	"  touch -c \"$1\" 2>/dev/null || true",
	"  mv -T \"$1\" \"$retired\" 2>/dev/null || return 0",
	fmt.Sprintf("  if [ -z \"$(find \"$retired/.orka-bundle-ready\" -mtime +%d 2>/dev/null)\" ]; then mv -T \"$retired\" \"$1\" 2>/dev/null || true; return 0; fi", DependencyBundleRetentionDays-1),
	"  remove_tree \"$retired\"",
	"}",
	"prune_bundles() {",
	"  bundles=\"$(dirname \"$BUNDLE_DIR\")\"",
	fmt.Sprintf("  find \"$bundles\" -mindepth 2 -maxdepth 2 -name .orka-bundle-ready -mtime +%d 2>/dev/null | while IFS= read -r ready; do prune_bundle \"$(dirname \"$ready\")\"; done", DependencyBundleRetentionDays-1),
	"  find \"$bundles\" -mindepth 1 -maxdepth 1 -type d -name '*.tmp.*' -mtime +0 2>/dev/null | while IFS= read -r stale; do remove_tree \"$stale\"; done",
	"}",
}, "\n")

var validDependencyBundleClaimRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

type DependencyResolutionPolicy struct {
	Ecosystem       string `json:"ecosystem"`
	MirrorURL       string `json:"mirrorURL"`
	ResolverImage   string `json:"resolverImage"`
	BundleClaimName string `json:"bundleClaimName"`
}

type DependencyBundleEnvVar struct {
	Name  string
	Value string
}

func isAllowedMirrorScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case schemeHTTP, schemeHTTPS:
		return true
	default:
		return false
	}
}

func NormalizeDependencyEcosystem(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func ValidateDependencyResolutionPolicy(policy DependencyResolutionPolicy) error {
	eco := NormalizeDependencyEcosystem(policy.Ecosystem)
	switch eco {
	case DependencyEcosystemGoMod, DependencyEcosystemCargoHome:
	default:
		return fmt.Errorf("unsupported dependency resolution ecosystem %q (allowed: gomod, cargohome)", policy.Ecosystem)
	}
	mirror := strings.TrimSpace(policy.MirrorURL)
	if strings.ContainsAny(mirror, "'\"\\\r\n,|") {
		return fmt.Errorf("dependency resolution mirrorURL contains unsupported characters")
	}
	parseTarget := mirror
	if eco == DependencyEcosystemCargoHome && strings.HasPrefix(mirror, "sparse+") {
		parseTarget = strings.TrimPrefix(mirror, "sparse+")
	}
	parsed, err := url.Parse(parseTarget)
	if err != nil || !isAllowedMirrorScheme(parsed.Scheme) || strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("dependency resolution mirrorURL must be a valid http(s) URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("dependency resolution mirrorURL must not embed credentials")
	}
	if !isDigestPinnedOCIImage(policy.ResolverImage) {
		return fmt.Errorf("dependency resolution resolverImage must be a digest-pinned OCI reference")
	}
	claim := strings.TrimSpace(policy.BundleClaimName)
	if claim == "" || len(claim) > 253 || !validDependencyBundleClaimRe.MatchString(claim) {
		return fmt.Errorf("dependency resolution bundleClaimName must be a valid PersistentVolumeClaim name")
	}
	return nil
}

func ComputeDependencyBundleKey(namespace, scanName, commitSHA, subPath, ecosystem, mirrorURL, resolverImage string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		DependencyBundleVersion,
		strings.TrimSpace(resolverImage),
		strings.TrimSpace(namespace),
		strings.TrimSpace(scanName),
		strings.TrimSpace(commitSHA),
		strings.Trim(strings.TrimSpace(subPath), "/"),
		NormalizeDependencyEcosystem(ecosystem),
		strings.TrimSpace(mirrorURL),
	}, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func DependencyBundleSubDir(digest string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(digest), "sha256:")
	if len(trimmed) > 64 {
		trimmed = trimmed[:64]
	}
	return "bundles/" + trimmed
}

func BuildHookFreeDependencyResolverScript(ecosystem, mirrorURL, bundleSubDir string) (string, error) {
	eco := NormalizeDependencyEcosystem(ecosystem)
	mirror := strings.TrimSpace(mirrorURL)
	if strings.ContainsAny(mirror, "'\"\\\r\n,|") {
		return "", fmt.Errorf("mirrorURL contains unsupported characters")
	}
	subDir := strings.Trim(strings.TrimSpace(bundleSubDir), "/")
	if subDir == "" || strings.Contains(subDir, "..") || strings.ContainsAny(subDir, "'\r\n") {
		return "", fmt.Errorf("invalid dependency bundle subdirectory %q", bundleSubDir)
	}
	bundleRoot := DependencyBundleMountPath + "/" + subDir
	switch eco {
	case DependencyEcosystemGoMod:
		return strings.Join([]string{
			"set -eu",
			"test -f go.mod",
			"test -f go.sum",
			fmt.Sprintf("BUNDLE_DIR='%s'", bundleRoot),
			dependencyBundlePruneFunction,
			dependencyRetryFunction,
			"if [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then touch -c \"$BUNDLE_DIR/.orka-bundle-ready\" 2>/dev/null || true; prune_bundles; if [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then exit 0; fi; fi",
			"mkdir -p \"$(dirname \"$BUNDLE_DIR\")\"",
			"prune_bundles",
			"LOCAL_TMP=\"$(mktemp -d /tmp/orka-deps-stage.XXXXXX)\"",
			"TMP_DIR=\"$(mktemp -d \"${BUNDLE_DIR}.tmp.XXXXXX\")\"",
			"trap 'chmod -R u+w \"$LOCAL_TMP\" \"$TMP_DIR\" 2>/dev/null || true; rm -rf \"$LOCAL_TMP\" \"$TMP_DIR\"' EXIT",
			"mkdir -p \"$LOCAL_TMP/mod\"",
			"MOD_SUM_BEFORE=\"$(sha256sum go.mod go.sum)\"",
			fmt.Sprintf("export GOPROXY='%s'", mirror),
			"export GONOPROXY=none",
			"export GOSUMDB=off",
			"export GOTOOLCHAIN=local",
			"export GOWORK=off",
			"export GOMODCACHE=\"$LOCAL_TMP/mod\"",
			"retry go mod download",
			"go mod verify",
			"MOD_SUM_AFTER=\"$(sha256sum go.mod go.sum)\"",
			"if [ \"$MOD_SUM_BEFORE\" != \"$MOD_SUM_AFTER\" ]; then echo 'go.mod or go.sum changed during dependency resolution' >&2; exit 1; fi",
			"umask 022",
			"chmod -R a+rX \"$LOCAL_TMP/mod/cache/download\" 2>/dev/null || true",
			"chmod a+rX \"$TMP_DIR\" 2>/dev/null || true",
			"mkdir -p \"$TMP_DIR/mod/cache/download\"",
			"if [ -d \"$LOCAL_TMP/mod/cache/download\" ]; then cp -RP \"$LOCAL_TMP/mod/cache/download/.\" \"$TMP_DIR/mod/cache/download/\"; fi",
			"touch \"$TMP_DIR/.orka-bundle-ready\"",
			"chmod a+r \"$TMP_DIR/.orka-bundle-ready\" 2>/dev/null || true",
			"if mv -T \"$TMP_DIR\" \"$BUNDLE_DIR\" 2>/dev/null; then trap 'chmod -R u+w \"$LOCAL_TMP\" 2>/dev/null || true; rm -rf \"$LOCAL_TMP\"' EXIT; elif [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then :; else echo 'failed to publish dependency bundle' >&2; exit 1; fi",
		}, "\n"), nil
	case DependencyEcosystemCargoHome:
		return strings.Join([]string{
			"set -eu",
			"test -f Cargo.toml",
			"test -f Cargo.lock",
			fmt.Sprintf("BUNDLE_DIR='%s'", bundleRoot),
			dependencyBundlePruneFunction,
			dependencyRetryFunction,
			"if [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then touch -c \"$BUNDLE_DIR/.orka-bundle-ready\" 2>/dev/null || true; prune_bundles; if [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then exit 0; fi; fi",
			"mkdir -p \"$(dirname \"$BUNDLE_DIR\")\"",
			"prune_bundles",
			"LOCAL_TMP=\"$(mktemp -d /tmp/orka-deps-stage.XXXXXX)\"",
			"TMP_DIR=\"$(mktemp -d \"${BUNDLE_DIR}.tmp.XXXXXX\")\"",
			"trap 'chmod -R u+w \"$LOCAL_TMP\" \"$TMP_DIR\" 2>/dev/null || true; rm -rf \"$LOCAL_TMP\" \"$TMP_DIR\"' EXIT",
			"mkdir -p \"$LOCAL_TMP/cargo\"",
			"export CARGO_HOME=\"$LOCAL_TMP/cargo\"",
			"export CARGO_NET_OFFLINE=false",
			fmt.Sprintf("MIRROR_URL='%s'", mirror),
			"printf '[source.crates-io]\\nreplace-with = \"orka-mirror\"\\n[source.orka-mirror]\\nregistry = \"%s\"\\n' \"$MIRROR_URL\" > \"$LOCAL_TMP/cargo/config.toml\"",
			"retry cargo fetch --locked",
			"cargo vendor --locked --respect-source-config \"$LOCAL_TMP/vendor\" >/dev/null",
			"mkdir -p \"$LOCAL_TMP/publish\" \"$LOCAL_TMP/vendor\"",
			fmt.Sprintf("printf '[source.crates-io]\\nreplace-with = \"orka-vendored\"\\n[source.orka-vendored]\\ndirectory = \"%s/cargo/vendor\"\\n' > \"$LOCAL_TMP/publish/config.toml\"", DependencyBundleMountPath),
			"umask 022",
			"chmod -R a+rX \"$LOCAL_TMP/vendor\" \"$LOCAL_TMP/publish\" 2>/dev/null || true",
			"chmod a+rX \"$TMP_DIR\" 2>/dev/null || true",
			"mkdir -p \"$TMP_DIR/cargo\"",
			"cp -RP \"$LOCAL_TMP/vendor\" \"$TMP_DIR/cargo/vendor\"",
			"cp \"$LOCAL_TMP/publish/config.toml\" \"$TMP_DIR/cargo/config.toml\"",
			"touch \"$TMP_DIR/.orka-bundle-ready\"",
			"chmod a+r \"$TMP_DIR/.orka-bundle-ready\" 2>/dev/null || true",
			"if mv -T \"$TMP_DIR\" \"$BUNDLE_DIR\" 2>/dev/null; then trap 'chmod -R u+w \"$LOCAL_TMP\" 2>/dev/null || true; rm -rf \"$LOCAL_TMP\"' EXIT; elif [ -f \"$BUNDLE_DIR/.orka-bundle-ready\" ]; then :; else echo 'failed to publish dependency bundle' >&2; exit 1; fi",
		}, "\n"), nil
	default:
		return "", fmt.Errorf("unsupported dependency ecosystem %q", ecosystem)
	}
}

func OfflineDependencyBundleEnv(ecosystem string) []DependencyBundleEnvVar {
	switch NormalizeDependencyEcosystem(ecosystem) {
	case DependencyEcosystemGoMod:
		return []DependencyBundleEnvVar{
			{Name: "GOMODCACHE", Value: "/tmp/orka-gomodcache"},
			{Name: "GOPROXY", Value: "file://" + DependencyBundleMountPath + "/mod/cache/download"},
			{Name: "GONOPROXY", Value: "none"},
			{Name: "GOSUMDB", Value: dependencyEnvOffValue},
			{Name: "GOTOOLCHAIN", Value: "local"},
			{Name: "GOWORK", Value: dependencyEnvOffValue},
		}
	case DependencyEcosystemCargoHome:
		return []DependencyBundleEnvVar{
			{Name: "CARGO_HOME", Value: DependencyBundleMountPath + "/cargo"},
			{Name: "CARGO_NET_OFFLINE", Value: "true"},
			{Name: "CARGO_TARGET_DIR", Value: "/tmp/orka-cargo-target"},
		}
	default:
		return nil
	}
}
